package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"buf.build/go/protovalidate"

	"core/shared/apicontract"
	"core/shared/client"
	"core/shared/config"
	"core/shared/protoapi"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	workflowpb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/workflowcontract"
	"core/shared/worktreecontract"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

var (
	taskStartSessionPollTimeout = 7 * time.Second
)

func taskCreateSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" task create", stderr, taskCreateUsage)
	title := fs.String("title", "", "task title")
	body := fs.String("body", "", "task body")
	bodyFile := fs.String("body-file", "", "read the task body from this file")
	workflowRef := fs.String("workflow", "", "workflow selector `<uuid>`; defaults to the project's default workflow")
	projectRef := fs.String("project", ".", "Project key, UUID, or attached workspace path")
	sourceURL := fs.String("source-url", "", "URL of the issue or document that originated the task")
	sourceWorkspace := fs.String("source-workspace", "", "workspace ID or path used as the task's source checkout")
	var labelSelectors repeatedStringFlag
	fs.Var(&labelSelectors, "label", "existing Project label name or canonical UUIDv4; repeat for multiple labels")
	jsonOut := fs.Bool("json", false, "write the created task detail as JSON")
	if ok, exitCode := parseCommandFlags(fs, args); !ok {
		return exitCode
	}
	if len(fs.Args()) != 0 {
		fmt.Fprintln(stderr, "task create does not accept positional arguments")
		return 2
	}
	taskBody, err := readTaskBodyFlag(*body, *bodyFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	var selectedWorkflow *runtimeids.WorkflowID
	if flagExplicit(fs, "workflow") {
		selector, parseErr := parseWorkflowSelector(*workflowRef)
		if parseErr != nil {
			fmt.Fprintln(stderr, parseErr)
			return 2
		}
		selectedWorkflow = &selector
	}
	return runWorkflowCommandSession(stderr, func(cfg config.Connection, remote *client.Remote) int {
		projectID, err := resolveWorkflowProjectID(context.Background(), cfg, remote, *projectRef)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		var workflowID *string
		if selectedWorkflow != nil {
			workflowID = proto.String(selectedWorkflow.String())
		}
		labelIDs := []string(nil)
		if len(labelSelectors) > 0 {
			_, snapshot, err := loadWorkflowProjectLabelCatalog(context.Background(), remote, projectID)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			labelIDs, err = resolveWorkflowProjectLabelSelectors(snapshot, labelSelectors)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
		}
		var sourceWorkspaceID *string
		if strings.TrimSpace(*sourceWorkspace) != "" {
			value, err := resolveWorkflowSourceWorkspaceID(context.Background(), cfg, remote, projectID, *sourceWorkspace)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			sourceWorkspaceID = &value
		}
		var importedURL *string
		if *sourceURL != "" {
			importedURL = sourceURL
		}
		ctx, cancel := context.WithTimeout(context.Background(), workflowCommandTimeout)
		defer cancel()
		resp, err := remote.CreateWorkflowTask(ctx, &taskpb.CreateRequest{
			ProjectId:         projectID,
			WorkflowId:        workflowID,
			Title:             *title,
			Body:              &taskBody,
			SourceUrl:         importedURL,
			SourceWorkspaceId: sourceWorkspaceID,
			LabelIds:          labelIDs,
		})
		if err != nil {
			var selectedWorkflowID *runtimeids.WorkflowID
			if selectedWorkflow != nil {
				selectedWorkflowID = selectedWorkflow
			}
			var createErr *client.TaskCreateError
			projectKey := *projectRef
			if errors.As(err, &createErr) && (createErr.Failure.GetCreateSelection() != nil || createErr.Failure.GetCreateConflict() != nil) {
				projectKey = projectKeyForGuidance(context.Background(), remote, projectID, stderr)
			}
			writeTaskCreateError(stderr, err, taskCreateCommandContext{
				ProjectRef:         projectKey,
				ResolvedProjectID:  projectID,
				SelectedWorkflowID: selectedWorkflowID,
				Title:              *title,
				Body:               *body,
				BodyFile:           *bodyFile,
				SourceURL:          *sourceURL,
				SourceWorkspace:    *sourceWorkspace,
				LabelSelectors:     append([]string(nil), labelSelectors...),
				JSON:               *jsonOut,
			})
			return 1
		}
		if resp.Task.ProjectId != projectID {
			fmt.Fprintln(stderr, "Task creation returned a Task for a different Project.")
			return 1
		}
		task, err := getWorkflowTaskByID(context.Background(), remote, resp.Task.Id)
		if err != nil {
			fmt.Fprintf(stderr, "created task %s but failed to load task detail for output: %v\n", resp.Task.Id, err)
			return 1
		}
		if task.Summary.Id != resp.Task.Id {
			fmt.Fprintf(stderr, "created task detail ID %q does not match create response task %q\n", task.Summary.Id, resp.Task.Id)
			return 1
		}
		if task.Summary.ProjectId != projectID {
			fmt.Fprintf(stderr, "Created Task detail returned Project %q instead of the selected Project.\n", task.Project.GetProjectKey())
			return 1
		}
		if *jsonOut {
			output := taskShowOutputFromDetail(task)
			return writeCommandJSON(stdout, stderr, output)
		}
		labelNames, err := taskLabelNamesForHumanOutput(context.Background(), remote, task.Summary.ProjectId, task.LabelIds)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if err := writeTaskDetailWithLabelNames(stdout, task, labelNames); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	})
}

func writeTaskCreateError(stderr io.Writer, err error, commandContext taskCreateCommandContext) {
	var createErr *client.TaskCreateError
	if !errors.As(err, &createErr) {
		fmt.Fprintln(stderr, err)
		return
	}
	if conflict := createErr.Failure.GetCreateConflict(); conflict != nil {
		switch conflict.Reason {
		case taskpb.CreateConflictReason_CREATE_CONFLICT_REASON_SERIALIZATION:
			retryCommand := taskCreateRetryCommandArgs(commandContext, commandContext.SelectedWorkflowID)
			fmt.Fprintln(stderr, "Task creation conflicted with a concurrent update. This failure is retryable; no task was created.")
			fmt.Fprintf(stderr, "  %s\n", commandString(retryCommand))
		default:
			fmt.Fprintln(stderr, err)
		}
		return
	}
	selectionErr := createErr.Failure.GetCreateSelection()
	if selectionErr == nil {
		fmt.Fprintln(stderr, err)
		return
	}
	recovery, projectionErr := taskCreateRecoveryForSelectionError(selectionErr, commandContext)
	if projectionErr != nil {
		fmt.Fprintln(stderr, projectionErr)
		return
	}
	writeTaskWorkflowSelectionRecovery(stderr, recovery)
}

func taskEditSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" task edit", stderr, taskEditUsage)
	title := fs.String("title", "", "replace the task title")
	body := fs.String("body", "", "replace the task body; pass an empty value to clear")
	bodyFile := fs.String("body-file", "", "replace the task body with this file; an empty file clears it")
	sourceWorkspace := fs.String("source-workspace", "", "replace the source workspace with this workspace ID or path")
	prURL := fs.String("pr-url", "", "replace the pull request or merge request URL; pass an empty value to clear")
	projectRef := fs.String("project", ".", "Project key, UUID, or attached workspace path used to resolve a Task Short ID")
	jsonOut := fs.Bool("json", false, "write the updated task as JSON")
	positionals, flagArgs := takeLeadingPositionals(args, 1)
	if ok, exitCode := parseCommandFlags(fs, flagArgs); !ok {
		return exitCode
	}
	positionals = append(positionals, fs.Args()...)
	if len(positionals) != 1 {
		fmt.Fprintln(stderr, "task edit requires <short-id-or-task-id>")
		return 2
	}
	titleProvided := flagExplicit(fs, "title")
	bodyProvided := flagExplicit(fs, "body")
	bodyFileProvided := flagExplicit(fs, "body-file")
	workspaceProvided := flagExplicit(fs, "source-workspace")
	prURLProvided := flagExplicit(fs, "pr-url")
	if !titleProvided && !bodyProvided && !bodyFileProvided && !workspaceProvided && !prURLProvided {
		fmt.Fprintln(stderr, "task edit requires at least one of --title, --body, --body-file, --source-workspace, or --pr-url")
		return 2
	}
	if bodyProvided && bodyFileProvided {
		fmt.Fprintln(stderr, "--body cannot be combined with --body-file")
		return 2
	}
	return runWorkflowCommandSession(stderr, func(cfg config.Connection, remote *client.Remote) int {
		task, err := resolveWorkflowTask(context.Background(), cfg, remote, remote, *projectRef, positionals[0])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		// Send title only when provided; omitting it leaves the persisted title unchanged.
		req := &taskpb.UpdateRequest{TaskId: task.Summary.Id}
		if prURLProvided {
			if *prURL == "" {
				req.PrUrlChange = &taskpb.UpdateRequest_ClearPrUrl{ClearPrUrl: &emptypb.Empty{}}
			} else {
				req.PrUrlChange = &taskpb.UpdateRequest_PrUrl{PrUrl: *prURL}
			}
		}
		if titleProvided {
			req.Title = title
		}
		if bodyProvided || bodyFileProvided {
			newBody, err := readTaskEditBody(*body, *bodyFile, bodyFileProvided)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 2
			}
			req.Body = &newBody
		}
		if workspaceProvided {
			workspaceID, err := resolveWorkflowSourceWorkspaceID(context.Background(), cfg, remote, task.Summary.ProjectId, *sourceWorkspace)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			req.SourceWorkspaceId = &workspaceID
		}
		ctx, cancel := context.WithTimeout(context.Background(), workflowCommandTimeout)
		defer cancel()
		resp, err := remote.UpdateWorkflowTask(ctx, req)
		if err != nil {
			if !writeTaskPRURLValidationError(stderr, req, err) {
				fmt.Fprintln(stderr, err)
			}
			return 1
		}
		if *jsonOut {
			return writeCommandJSON(stdout, stderr, struct {
				Task taskSummaryJSON `json:"task"`
			}{Task: taskSummaryOutput(resp.Task)})
		}
		fmt.Fprintf(stdout, "Edited task %s.\n", taskSummaryDisplayID(resp.Task))
		return 0
	})
}

func writeTaskPRURLValidationError(stderr io.Writer, req *taskpb.UpdateRequest, err error) bool {
	var validationErr *protovalidate.ValidationError
	if !errors.As(err, &validationErr) || len(validationErr.Violations) == 0 {
		return false
	}
	field := req.ProtoReflect().Descriptor().Fields().ByName("pr_url")
	hasPRURLViolation := false
	for _, violation := range validationErr.Violations {
		hasPRURLViolation = hasPRURLViolation || violation.FieldDescriptor == field
	}
	if !hasPRURLViolation {
		return false
	}
	for _, violation := range validationErr.Violations {
		if violation.FieldDescriptor == field {
			fmt.Fprintf(stderr, "--pr-url: %s\n", violation.Proto.GetMessage())
		} else {
			fmt.Fprintln(stderr, violation)
		}
	}
	return true
}

// readTaskEditBody reads the replacement body for task edit. Unlike task create,
// an empty value is allowed (it clears the body) since the caller opted into a
// body change by passing the flag.
func readTaskEditBody(body string, bodyFile string, bodyFileProvided bool) (string, error) {
	if bodyFileProvided {
		content, err := os.ReadFile(bodyFile)
		if err != nil {
			return "", fmt.Errorf("read --body-file: %w", err)
		}
		return string(content), nil
	}
	return body, nil
}

func taskStartSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" task start", stderr, taskStartUsage)
	projectRef := fs.String("project", ".", "Project key, UUID, or attached workspace path used to resolve a Task Short ID")
	executionTargetRaw, branchNameRaw := addInitialBranchExecutionFlags(fs)
	ignoreDependencies := fs.Bool("ignore-dependencies", false, "proceed despite current unsatisfied Task Dependencies")
	jsonOut := fs.Bool("json", false, "write the typed start outcome as JSON")
	positionals, flagArgs := takeLeadingPositionals(args, 1)
	if ok, exitCode := parseCommandFlags(fs, flagArgs); !ok {
		return exitCode
	}
	positionals = append(positionals, fs.Args()...)
	if len(positionals) != 1 {
		fmt.Fprintln(stderr, "task start requires <short-id-or-task-id>")
		return 2
	}
	invokingSessionID, err := workflowTaskInvokingSessionID()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	executionTarget, branchName, ok := parseInitialBranchExecutionOptions(fs, *executionTargetRaw, *branchNameRaw, stderr)
	if !ok {
		return 2
	}
	return runWorkflowCommandSession(stderr, func(cfg config.Connection, remote *client.Remote) int {
		task, err := resolveWorkflowTask(context.Background(), cfg, remote, remote, *projectRef, positionals[0])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		taskID := task.Summary.Id
		var recoveryProject *string
		if flagExplicit(fs, "project") {
			recoveryProject = &task.Project.ProjectKey
		}
		resp, terminal, err := runWorkflowMutationWithSetupProgress(context.Background(), remote, stderr, func(ctx context.Context, setupOperationID worktreecontract.SetupOperationID) (*taskpb.StartSuccess, error) {
			return remote.StartWorkflowTask(ctx, &taskpb.StartRequest{
				SetupOperationId:           setupOperationID.String(),
				TaskId:                     taskID,
				InvokingSessionId:          invokingSessionID,
				ExecutionTarget:            executionTarget,
				BranchName:                 branchName,
				ProceedDespiteDependencies: *ignoreDependencies,
			})
		}, func(response *taskpb.StartSuccess) bool {
			return response.GetApplied() != nil
		})
		if err != nil {
			if *jsonOut && resp.GetApplied() != nil {
				if output, outputErr := taskStartOutput(resp); outputErr == nil {
					_ = writeCommandJSON(stdout, stderr, output)
				} else {
					fmt.Fprintln(stderr, outputErr)
				}
			}
			if writeTaskSetupObservationError(taskSetupObservedActionStart, stderr, positionals[0], recoveryProject, err) {
				return 1
			}
			if writeTaskSetupFailure(stderr, taskSetupObservedActionStart, positionals[0], recoveryProject, executionTarget, err) {
				return 1
			}
			var conflict *serverapi.WorkflowTaskStartConflictError
			if errors.As(err, &conflict) && conflict.Reason == serverapi.WorkflowTaskStartConflictAlreadyStarted {
				renderTaskSetupGuidance(stderr, taskAlreadyStartedGuidance(positionals[0], recoveryProject))
				return 1
			}
			if !writeWorkflowTaskTargetOrBranchError(stderr, positionals[0], err) &&
				!writeWorkflowTaskMutationSelfTargetError(stderr, err) {
				fmt.Fprintln(stderr, err)
			}
			return 1
		}
		output, err := taskStartOutput(resp)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if confirmation := resp.GetDependencyConfirmationRequired(); confirmation != nil {
			if *jsonOut {
				_ = writeCommandJSON(stdout, stderr, output)
			} else {
				count := int(confirmation.UnsatisfiedDependencyCount)
				writeTaskDependencyConfirmationRequired(stderr, positionals[0], &count)
			}
			return 1
		}
		if selection := resp.GetSelectionRequired(); selection != nil {
			if *jsonOut {
				_ = writeCommandJSON(stdout, stderr, output)
			} else {
				writeWorkflowExecutionTargetSelectionRequired(stderr, selection)
			}
			return 1
		}
		if !finishObservedTaskSetup(taskSetupObservedActionStart, stderr, positionals[0], recoveryProject, terminal) {
			if *jsonOut {
				_ = writeCommandJSON(stdout, stderr, output)
			}
			return 1
		}
		if *jsonOut {
			return writeCommandJSON(stdout, stderr, output)
		}
		detail, err := getWorkflowTaskByID(context.Background(), remote, taskID)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if err := writeTaskStartResult(stdout, detail); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	})
}

func writeWorkflowExecutionTargetSelectionRequired(stderr io.Writer, requirement *taskpb.SelectionRequired) {
	writeWorkflowExecutionTargetSelectionRequiredForCommand(stderr, requirement, nil, nil, nil)
}

func writeWorkflowExecutionTargetSelectionRequiredForCommand(
	stderr io.Writer,
	requirement *taskpb.SelectionRequired,
	baseArgs []string,
	branchName *string,
	recoveryErr error,
) {
	switch {
	case requirement.GetPolicyRequiresSelection() != nil:
		fmt.Fprintln(stderr, "Execution target selection is required: workflow policy requires selection.")
	case requirement.GetConfiguredTargetUnavailable() != nil:
		configured := requirement.GetConfiguredTargetUnavailable()
		mode := protoapi.WorkflowExecutionTargetMode.FromProto(configured.Mode)
		cause := protoapi.WorkflowUnavailableTargetCause.FromProto(configured.Cause)
		fmt.Fprintf(stderr, "Execution target selection is required: configured target %s is unavailable (%s).\n", workflowConfiguredExecutionTargetSelector(taskConfiguredTargetJSON{Mode: mode, RequestedRef: configured.RequestedRef}), cause)
	case requirement.GetOriginalTargetUnavailable() != nil:
		cause := serverapi.WorkflowLockedTargetCause(requirement.GetOriginalTargetUnavailable().Cause)
		fmt.Fprintf(stderr, "The original execution target cannot be reused (%s). Choose a replacement to continue.\n", cause)
	}
	if recoveryErr != nil {
		fmt.Fprintf(stderr, "Could not build the move retry command: %v\n", recoveryErr)
		return
	}
	fmt.Fprintln(stderr, "Rerun with one of:")
	var choices []taskSetupAction
	var err error
	if requirement.GetOriginalTargetUnavailable() != nil {
		choices, err = taskFreshTargetChoiceActions(baseArgs)
	} else {
		choices, err = taskTargetChoiceActions(baseArgs, branchName)
	}
	if err != nil {
		fmt.Fprintf(stderr, "Could not build the move retry command: %v\n", err)
		return
	}
	for _, choice := range choices {
		fmt.Fprintf(stderr, "  %s\n", commandString(choice.Args))
	}
	if requirement.GetOriginalTargetUnavailable() != nil {
		fmt.Fprintln(stderr, "Managed replacements default to the Task Short ID when --branch-name is omitted. Existing branches are retained; choose another name if it collides.")
	}
}

func workflowConfiguredExecutionTargetSelector(target taskConfiguredTargetJSON) string {
	if target.Mode == string(workflowcontract.ExecutionTargetModeCustomRef) {
		if target.RequestedRef != nil {
			return "ref:" + *target.RequestedRef
		}
		return "ref:<revision>"
	}
	return workflowExecutionTargetPolicySelector(workflowExecutionTargetPolicyJSON{Mode: workflowcontract.ExecutionTargetMode(target.Mode)})
}

func writeWorkflowExecutionTargetError(stderr io.Writer, taskSelector string, err error) bool {
	var resolutionErr *serverapi.WorkflowExecutionTargetResolutionError
	if errors.As(err, &resolutionErr) {
		switch target := resolutionErr.Target.(type) {
		case serverapi.WorkflowExecutionTargetResolutionCustomRef:
			fmt.Fprintf(stderr, "Execution target revision %q failed: %s.\n", target.RequestedRef, resolutionErr.Code)
			return true
		case serverapi.WorkflowExecutionTargetResolutionDefaultBranch:
			fmt.Fprintf(
				stderr,
				"Task %q could not start with execution target %q: %s\n",
				taskSelector,
				"default-branch",
				workflowDefaultBranchResolutionFailureMessage(resolutionErr.Code),
			)
			fmt.Fprintf(stderr, "Resolution code: %s\n", resolutionErr.Code)
			if resolutionErr.Diagnostic != nil {
				fmt.Fprintf(stderr, "Git diagnostic: %s\n", *resolutionErr.Diagnostic)
			}
			fmt.Fprintf(stderr, "Retry Task Start for %s with one of these execution targets:\n", taskSelector)
			for _, selector := range []string{"none", "head", "default-branch", "ref:<revision>"} {
				command := []string{
					config.Command, "task", "start", taskSelector, "--execution-target", selector,
				}
				fmt.Fprintf(stderr, "  %s\n", commandString(command))
			}
			return true
		default:
			return false
		}
	}
	var lockedErr *serverapi.WorkflowLockedExecutionTargetError
	if errors.As(err, &lockedErr) {
		fmt.Fprintf(stderr, "Locked execution target is unavailable: %s.\n", lockedErr.Cause)
		return true
	}
	return false
}

func workflowDefaultBranchResolutionFailureMessage(
	code workflowcontract.ExecutionTargetUnavailableCause,
) string {
	switch code {
	case workflowcontract.ExecutionTargetUnavailableCauseDefaultBranchMissing:
		return "No local repository default branch could be identified."
	case workflowcontract.ExecutionTargetUnavailableCauseDefaultBranchAmbiguous:
		return "Local repository default-branch metadata is ambiguous."
	case workflowcontract.ExecutionTargetUnavailableCauseInvalidRevision:
		return "The discovered repository default-branch reference could not be resolved."
	case workflowcontract.ExecutionTargetUnavailableCauseNonCommit:
		return "The discovered repository default-branch reference does not resolve to a commit."
	case workflowcontract.ExecutionTargetUnavailableCauseGitFailure:
		return "Git failed while resolving the repository default branch."
	default:
		return "The repository default branch could not be resolved."
	}
}

func taskDeleteSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" task delete", stderr, taskDeleteUsage)
	projectRef := fs.String("project", ".", "Project key, UUID, or attached workspace path used to resolve a Task Short ID")
	positionals, flagArgs := takeLeadingPositionals(args, 1)
	if ok, exitCode := parseCommandFlags(fs, flagArgs); !ok {
		return exitCode
	}
	positionals = append(positionals, fs.Args()...)
	if len(positionals) != 1 {
		fmt.Fprintln(stderr, "task delete requires <short-id-or-task-id>")
		return 2
	}
	if denyAgentHumanOnlyTaskAction(stderr) {
		return 1
	}
	return runWorkflowCommandSession(stderr, func(cfg config.Connection, remote *client.Remote) int {
		taskID, err := resolveWorkflowTaskID(context.Background(), cfg, remote, remote, *projectRef, positionals[0])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		// Load the task detail before deletion so we can report a stable display id;
		// the task no longer exists once the delete RPC succeeds.
		displayID := taskID
		if detail, err := getWorkflowTaskByID(context.Background(), remote, taskID); err == nil {
			displayID = taskDisplayID(detail)
		}
		ctx, cancel := context.WithTimeout(context.Background(), workflowCommandTimeout)
		defer cancel()
		response, err := remote.DeleteWorkflowTask(ctx, &taskpb.DeleteRequest{TaskId: taskID})
		if err != nil {
			if errors.Is(err, worktreecontract.ErrWorktreeBlocked) {
				fmt.Fprintln(stderr, "Task deletion is blocked by its worktree. Finish or move the other work using it, then retry.")
			} else {
				fmt.Fprintln(stderr, err)
			}
			return 1
		}
		return writeTaskDeleteSuccess(stdout, stderr, displayID, response)
	})
}

func writeTaskDeleteSuccess(stdout io.Writer, stderr io.Writer, displayID string, response *taskpb.DeleteSuccess) int {
	fmt.Fprintf(stdout, "Deleted task %s.\n", displayID)
	cleanup := response.GetBranchCleanup()
	if cleanup.GetKind() == worktreepb.BranchCleanupOutcomeKind_WORKTREE_BRANCH_CLEANUP_OUTCOME_RETAINED {
		fmt.Fprintf(stderr, "Warning: task %s was deleted, but branch %s was retained: %s\n", displayID, cleanup.GetBranchName(), cleanup.GetDiagnostic())
	}
	return 0
}

func taskResumeSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" task resume", stderr, taskResumeUsage)
	projectRef := fs.String("project", ".", "Project key, UUID, or attached workspace path used to resolve a Task Short ID")
	executionTargetRaw, branchNameRaw := addInitialBranchExecutionFlags(fs)
	positionals, flagArgs := takeLeadingPositionals(args, 1)
	if ok, exitCode := parseCommandFlags(fs, flagArgs); !ok {
		return exitCode
	}
	positionals = append(positionals, fs.Args()...)
	if len(positionals) != 1 {
		fmt.Fprintln(stderr, "task resume requires <short-id-or-task-id>")
		return 2
	}
	invokingSessionID, err := workflowTaskInvokingSessionID()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	executionTarget, branchName, ok := parseInitialBranchExecutionOptions(fs, *executionTargetRaw, *branchNameRaw, stderr)
	if !ok {
		return 2
	}
	return runWorkflowCommandSession(stderr, func(cfg config.Connection, remote *client.Remote) int {
		task, err := resolveWorkflowTask(context.Background(), cfg, remote, remote, *projectRef, positionals[0])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		taskID := task.Summary.Id
		var recoveryProject *string
		if flagExplicit(fs, "project") {
			recoveryProject = &task.Project.ProjectKey
		}
		resp, terminal, err := runWorkflowMutationWithSetupProgress(context.Background(), remote, stderr, func(ctx context.Context, setupOperationID worktreecontract.SetupOperationID) (*taskpb.ResumeSuccess, error) {
			return remote.ResumeWorkflowTask(ctx, &taskpb.ResumeRequest{
				TaskId:            taskID,
				InvokingSessionId: invokingSessionID,
				SetupOperationId:  setupOperationID.String(),
				ExecutionTarget:   executionTarget,
				BranchName:        branchName,
			})
		}, func(response *taskpb.ResumeSuccess) bool {
			return response.GetApplied() != nil
		})
		if err != nil {
			if writeTaskSetupObservationError(taskSetupObservedActionResume, stderr, positionals[0], recoveryProject, err) {
				return 1
			}
			if writeTaskSetupFailure(stderr, taskSetupObservedActionResume, positionals[0], recoveryProject, executionTarget, err) {
				return 1
			}
			if writeWorkflowTaskTargetOrBranchError(stderr, positionals[0], err) ||
				writeWorkflowTaskContextSelectionError(stderr, err) ||
				writeWorkflowTaskMutationSelfTargetError(stderr, err) {
				return 1
			}
			fmt.Fprintln(stderr, err)
			return 1
		}
		if selection := resp.GetSelectionRequired(); selection != nil {
			writeWorkflowExecutionTargetSelectionRequired(stderr, selection)
			return 1
		}
		if resp.GetNoOp() != nil {
			fmt.Fprintf(stdout, "Task %s is already resumed.\n", positionals[0])
			return 0
		}
		if !finishObservedTaskSetup(taskSetupObservedActionResume, stderr, positionals[0], recoveryProject, terminal) {
			return 1
		}
		detail, err := getWorkflowTaskByID(context.Background(), remote, taskID)
		if err != nil {
			fmt.Fprintf(stderr, "resumed task %s but failed to load task detail for output: %v\n", taskID, err)
			return 1
		}
		if err := writeTaskResumeResult(stdout, detail, resp.GetApplied()); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	})
}

func taskInterruptSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" task interrupt", stderr, taskInterruptUsage)
	projectRef := fs.String("project", ".", "Project key, UUID, or attached workspace path used to resolve a Task Short ID")
	sessionID := fs.String("session", "", "live Agent session ID to interrupt; otherwise interrupts the whole task")
	reason := fs.String("reason", "", "operator-visible reason for the interruption")
	positionals, flagArgs := takeLeadingPositionals(args, 1)
	if ok, exitCode := parseCommandFlags(fs, flagArgs); !ok {
		return exitCode
	}
	positionals = append(positionals, fs.Args()...)
	if len(positionals) != 1 {
		fmt.Fprintln(stderr, "task interrupt requires <short-id-or-task-id>")
		return 2
	}
	if flagExplicit(fs, "session") && strings.TrimSpace(*sessionID) == "" {
		fmt.Fprintln(stderr, "--session requires a non-blank session ID")
		return 2
	}
	var selectedSession *sharedpb.SessionSelector
	if flagExplicit(fs, "session") {
		selector, err := runtimeids.ParseSessionSelector(*sessionID)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		selectedSession = protoapi.SessionSelectorToProto(selector)
	}
	invokingSessionID, err := workflowTaskInvokingSessionID()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return runWorkflowCommandSession(stderr, func(cfg config.Connection, remote *client.Remote) int {
		taskID, err := resolveWorkflowTaskID(context.Background(), cfg, remote, remote, *projectRef, positionals[0])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		ctx, cancel := context.WithTimeout(context.Background(), workflowCommandTimeout)
		defer cancel()
		var interruptionReason *string
		if *reason != "" {
			interruptionReason = reason
		}
		if _, err := remote.InterruptWorkflowTask(ctx, &taskpb.InterruptRequest{
			TaskId:            taskID,
			InvokingSessionId: invokingSessionID,
			SessionId:         selectedSession,
			Reason:            interruptionReason,
		}); err != nil {
			if writeWorkflowTaskMutationSelfTargetError(stderr, err) {
				return 1
			}
			fmt.Fprintln(stderr, err)
			return 1
		}
		detail, err := getWorkflowTaskByID(context.Background(), remote, taskID)
		if err != nil {
			fmt.Fprintf(stderr, "interrupted task %s but failed to load task detail for output: %v\n", taskID, err)
			return 1
		}
		writeTaskLifecycleResult(stdout, "Interrupted", detail)
		return 0
	})
}

func taskApproveSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" task approve", stderr, taskApproveUsage)
	positionals, flagArgs := takeLeadingPositionals(args, 1)
	if ok, exitCode := parseCommandFlags(fs, flagArgs); !ok {
		return exitCode
	}
	positionals = append(positionals, fs.Args()...)
	if len(positionals) != 1 {
		fmt.Fprintln(stderr, "task approve requires <approval-id>")
		return 2
	}
	invokingSessionID, err := workflowTaskInvokingSessionID()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return runWorkflowCommandSession(stderr, func(_ config.Connection, remote *client.Remote) int {
		ctx, cancel := context.WithTimeout(context.Background(), workflowCommandTimeout)
		defer cancel()
		resp, err := remote.ApproveWorkflowTask(ctx, &taskpb.ApproveRequest{
			ApprovalId:        positionals[0],
			InvokingSessionId: invokingSessionID,
		})
		if err != nil {
			if !writeWorkflowTaskContextSelectionError(stderr, err) && !writeWorkflowTaskMutationSelfTargetError(stderr, err) {
				fmt.Fprintln(stderr, err)
			}
			return 1
		}
		applied := resp.GetApplied()
		detail, err := getWorkflowTaskByID(context.Background(), remote, applied.TaskId)
		if err != nil {
			fmt.Fprintf(stderr, "approved workflow change %s but failed to load task detail for output: %v\n", positionals[0], err)
			return 1
		}
		writeTaskLifecycleResult(stdout, "Approved", detail)
		return 0
	})
}

func taskMoveSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" task move", stderr, taskMoveUsage)
	projectRef := fs.String("project", ".", "Project key, UUID, or attached workspace path used to resolve a Task Short ID")
	commentary := fs.String("commentary", "", "note recorded with the workflow transition")
	executionTargetRaw, branchNameRaw := addInitialBranchExecutionFlags(fs)
	ignoreDependencies := fs.Bool("ignore-dependencies", false, "proceed despite current unsatisfied Task Dependencies")
	transition := fs.String("transition", "", "workflow Transition key")
	valuesJSON := fs.String("values-json", "", "nested JSON values keyed by Node key and output name")
	valuesFile := fs.String("values-file", "", "read nested Node/output values from a JSON file")
	jsonOut := fs.Bool("json", false, "write the typed move outcome as JSON")
	positionals, flagArgs := takeLeadingPositionals(args, 2)
	if ok, exitCode := parseCommandFlags(fs, flagArgs); !ok {
		return exitCode
	}
	positionals = append(positionals, fs.Args()...)
	if len(positionals) != 2 {
		fmt.Fprintln(stderr, "task move requires <short-id-or-task-id> <target-node-key>")
		return 2
	}
	invokingSessionID, err := workflowTaskInvokingSessionID()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	executionTarget, branchName, ok := parseInitialBranchExecutionOptions(fs, *executionTargetRaw, *branchNameRaw, stderr)
	if !ok {
		return 2
	}
	values, err := readManualMoveValues(
		*valuesJSON,
		*valuesFile,
		flagExplicit(fs, "values-json"),
		flagExplicit(fs, "values-file"),
	)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	return runWorkflowCommandSession(stderr, func(cfg config.Connection, remote *client.Remote) int {
		task, err := resolveWorkflowTask(context.Background(), cfg, remote, remote, *projectRef, positionals[0])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		taskID := task.Summary.Id
		workflowID, err := runtimeids.ParseWorkflowID(task.Workflow.WorkflowId)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		targetNodeID := positionals[1]
		var targetNodeKey *string
		if _, err := runtimeids.ParseCanonicalUUIDv4(targetNodeID, "target node ID"); err != nil {
			definition, err := resolveWorkflowDefinition(context.Background(), remote, workflowID)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			found := false
			for _, node := range definition.Nodes {
				if node.Key == positionals[1] {
					targetNodeID = node.Id
					targetNodeKey = proto.String(node.Key)
					found = true
					break
				}
			}
			if !found {
				fmt.Fprintf(
					stderr,
					"Node key %q was not found in Task Workflow %q (%s).\n  Inspect it with: %s workflow inspect %s\n",
					positionals[1],
					task.Workflow.DisplayName,
					workflowID,
					config.Command,
					workflowID,
				)
				return 1
			}
		}
		destinationKeyForRetry := func() (string, error) {
			if targetNodeKey != nil {
				return *targetNodeKey, nil
			}
			return taskMoveDestinationKey(
				context.Background(),
				remote,
				task,
				targetNodeID,
			)
		}
		preview, err := remote.PreviewWorkflowTaskMove(context.Background(), &taskpb.MovePreviewRequest{
			TaskId: taskID, TargetNodeId: targetNodeID,
		})
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if blocked := preview.GetBlocked(); blocked != nil {
			fmt.Fprintf(stderr, "task move blocked: %s\n", manualMoveBlockerMessage(blocked.Reason))
			return 1
		}
		if noOp := preview.GetNoOp(); noOp != nil {
			if rejectInitialBranchForMoveNoOp(stderr, branchName) {
				return 2
			}
			if flagExplicit(fs, "transition") || len(values) != 0 {
				fmt.Fprintln(stderr, "task move no-op does not accept --transition or --values-json/--values-file")
				return 2
			}
			if *jsonOut {
				output, err := taskMoveOutput(&taskpb.MoveSuccess{Outcome: &taskpb.MoveSuccess_NoOp{
					NoOp: &taskpb.MoveNoOp{CurrentNodes: noOp.CurrentNodes},
				}})
				if err != nil {
					fmt.Fprintln(stderr, err)
					return 1
				}
				return writeCommandJSON(stdout, stderr, output)
			}
			detail, detailErr := getWorkflowTaskByID(context.Background(), remote, taskID)
			if detailErr != nil {
				fmt.Fprintf(stderr, "task %s is already at its current node but failed to load task detail: %v\n", taskID, detailErr)
				return 1
			}
			writeTaskLifecycleResult(stdout, "No-op move", detail)
			return 0
		}
		if preview.GetDirect() != nil {
			if flagExplicit(fs, "transition") || len(values) != 0 {
				fmt.Fprintln(stderr, "direct task move does not accept --transition or --values-json/--values-file")
				return 2
			}
		}
		var transitionKey *string
		if preview.GetTransition() != nil {
			transitionKey, err = selectTaskMoveTransition(preview, *transition, flagExplicit(fs, "transition"))
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 2
			}
		}
		var recoveryProject, recoveryCommentary *string
		if flagExplicit(fs, "project") {
			recoveryProject = &task.Project.ProjectKey
		}
		if flagExplicit(fs, "commentary") {
			recoveryCommentary = commentary
		}
		humanRecoveryArgs := func() ([]string, error) {
			targetNodeKey, err := destinationKeyForRetry()
			if err != nil {
				return nil, err
			}
			return taskMoveRecoveryArgs(
				positionals[0],
				targetNodeKey,
				recoveryProject,
				recoveryCommentary,
				transitionKey,
				values,
				*ignoreDependencies,
				false,
			)
		}
		var requestedValues []*taskpb.NodeOutputValues
		for nodeKey, outputs := range values {
			node := &taskpb.NodeOutputValues{NodeKey: nodeKey}
			for name, value := range outputs {
				node.Outputs = append(node.Outputs, &taskpb.NamedValue{Name: name, Value: value})
			}
			requestedValues = append(requestedValues, node)
		}
		resp, err := remote.MoveWorkflowTask(context.Background(), &taskpb.MoveRequest{
			TaskId:                     taskID,
			InvokingSessionId:          invokingSessionID,
			TargetNodeId:               targetNodeID,
			TransitionKey:              transitionKey,
			Values:                     requestedValues,
			Commentary:                 commentary,
			ExecutionTarget:            executionTarget,
			BranchName:                 branchName,
			ProceedDespiteDependencies: *ignoreDependencies,
		})
		if err != nil {
			var setupErr *worktreecontract.SetupRetainedError
			if errors.As(err, &setupErr) {
				if *jsonOut {
					output := taskSetupRetainedOutput(setupErr.Details)
					_ = writeCommandJSON(stdout, stderr, output)
					return 1
				}
				recoveryArgs, err := humanRecoveryArgs()
				guidance, projectionErr := projectRetainedSetupGuidance(
					recoveryArgs,
					executionTarget,
					branchName,
					setupErr,
					err,
				)
				if projectionErr != nil {
					fmt.Fprintln(stderr, projectionErr)
				} else {
					renderTaskSetupGuidance(stderr, guidance)
				}
				return 1
			}
			if !writeWorkflowTaskTargetOrBranchError(stderr, positionals[0], err) &&
				!writeWorkflowTaskMutationSelfTargetError(stderr, err) {
				fmt.Fprintln(stderr, err)
			}
			return 1
		}
		return writeTaskMoveOutcome(
			stdout,
			stderr,
			remote,
			taskID,
			positionals[0],
			resp,
			*jsonOut,
			humanRecoveryArgs,
			executionTarget,
			branchName,
		)
	})
}

func taskMoveDestinationKey(
	ctx context.Context,
	remote apicontract.WorkflowService,
	task *taskpb.TaskDetail,
	targetNodeID string,
) (string, error) {
	workflowID, err := runtimeids.ParseWorkflowID(task.Workflow.WorkflowId)
	if err != nil {
		return "", err
	}
	definition, err := resolveWorkflowDefinition(ctx, remote, workflowID)
	if err != nil {
		return "", err
	}
	for _, node := range definition.Nodes {
		if node.Id == targetNodeID {
			return node.Key, nil
		}
	}
	return "", fmt.Errorf(
		"destination Node was not present in Task Workflow %q (%s)",
		task.Workflow.DisplayName,
		workflowID,
	)
}

func writeTaskMoveOutcome(
	stdout io.Writer,
	stderr io.Writer,
	remote *client.Remote,
	taskID string,
	taskRef string,
	resp *taskpb.MoveSuccess,
	jsonOut bool,
	recoveryArgsForHuman func() ([]string, error),
	executionTarget *taskpb.ExecutionTargetSelection,
	branchName *string,
) int {
	output, err := taskMoveOutput(resp)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if selection := resp.GetSelectionRequired(); selection != nil {
		if jsonOut {
			_ = writeCommandJSON(stdout, stderr, output)
		} else {
			recoveryArgs, recoveryErr := recoveryArgsForHuman()
			writeWorkflowExecutionTargetSelectionRequiredForCommand(
				stderr,
				selection,
				recoveryArgs,
				branchName,
				recoveryErr,
			)
		}
		return 1
	}
	if confirmation := resp.GetDependencyConfirmationRequired(); confirmation != nil {
		if jsonOut {
			_ = writeCommandJSON(stdout, stderr, output)
		} else {
			count := int(confirmation.UnsatisfiedDependencyCount)
			recoveryArgs, recoveryErr := recoveryArgsForHuman()
			if recoveryErr == nil {
				recoveryArgs, recoveryErr = taskMoveRecoveryArgsWithExecutionOptions(
					recoveryArgs,
					executionTarget,
					branchName,
					taskMoveRecoverySameRequest,
				)
			}
			recoveryCommand := ""
			if recoveryErr == nil {
				recoveryCommand = commandString(recoveryArgs)
			}
			writeTaskDependencyConfirmationRequiredForCommand(
				stderr,
				taskRef,
				&count,
				recoveryCommand,
				recoveryErr,
			)
		}
		return 1
	}
	if noOp := resp.GetNoOp(); noOp != nil {
		renderRetainedWorktreeGuidance(stderr, noOp.RetainedPreviousWorktree)
		if jsonOut {
			return writeCommandJSON(stdout, stderr, output)
		}
		detail, err := getWorkflowTaskByID(context.Background(), remote, taskID)
		if err != nil {
			fmt.Fprintf(stderr, "task %s move became a no-op but failed to load task detail: %v\n", taskID, err)
			return 1
		}
		writeTaskLifecycleResult(stdout, "No-op move", detail)
		return 0
	}
	applied := resp.GetApplied()
	renderRetainedWorktreeGuidance(stderr, applied.RetainedPreviousWorktree)
	if jsonOut {
		return writeCommandJSON(stdout, stderr, output)
	}
	detail, err := getWorkflowTaskByID(context.Background(), remote, taskID)
	if err != nil {
		fmt.Fprintf(stderr, "moved task %s but failed to load task detail for output: %v\n", taskID, err)
		return 1
	}
	writeTaskLifecycleResult(stdout, "Moved", detail)
	return 0
}

func selectTaskMoveTransition(
	preview *taskpb.MovePreviewSuccess,
	raw string,
	explicit bool,
) (*string, error) {
	transition := preview.GetTransition()
	if transition == nil {
		return nil, errors.New("task move transition selection requires a transition preview")
	}
	key := strings.TrimSpace(raw)
	if key == "" {
		if explicit {
			return nil, errors.New("task move --transition cannot be blank")
		}
		if len(transition.Choices) != 1 {
			return nil, errors.New("task move requires --transition when multiple incoming Transitions are usable")
		}
		key = transition.Choices[0].TransitionKey
	}
	for _, choice := range transition.Choices {
		if choice.TransitionKey == key {
			authoredKey := choice.TransitionKey
			return &authoredKey, nil
		}
	}
	return nil, fmt.Errorf("task move Transition %q is not a usable incoming Transition", key)
}

func manualMoveBlockerMessage(reason taskpb.MovePreviewBlocker) string {
	switch reason {
	case taskpb.MovePreviewBlocker_MOVE_PREVIEW_BLOCKER_INVALID_WORKFLOW:
		return "the workflow is invalid; fix the workflow definition and try again"
	case taskpb.MovePreviewBlocker_MOVE_PREVIEW_BLOCKER_NO_SOURCE_POSITION:
		return "the task has no current workflow position; start the task before moving it"
	case taskpb.MovePreviewBlocker_MOVE_PREVIEW_BLOCKER_UNSUPPORTED_DESTINATION:
		return "the destination cannot be entered by Manual Move; choose an executable or terminal node"
	case taskpb.MovePreviewBlocker_MOVE_PREVIEW_BLOCKER_LIFECYCLE_CONFLICT:
		return "the task is changing state; wait for the current operation to finish and try again"
	case taskpb.MovePreviewBlocker_MOVE_PREVIEW_BLOCKER_CONTEXT_SESSION_UNAVAILABLE:
		return "the selected transition needs a retained context session that is unavailable"
	case taskpb.MovePreviewBlocker_MOVE_PREVIEW_BLOCKER_NO_USABLE_TRANSITION:
		return "the destination has no usable incoming transition from the task's current position"
	case taskpb.MovePreviewBlocker_MOVE_PREVIEW_BLOCKER_PARALLEL_BRANCH_REQUIRES_FAN_OUT:
		return "the destination is inside a parallel branch; move to the Fan-Out transition or choose another destination"
	default:
		return "the server could not explain why this move is blocked; try again"
	}
}

func readManualMoveValues(inline, file string, inlineProvided, fileProvided bool) (map[string]map[string]string, error) {
	if inlineProvided && fileProvided {
		return nil, errors.New("--values-json and --values-file cannot be combined")
	}
	raw := inline
	if fileProvided {
		if strings.TrimSpace(file) == "" {
			return nil, errors.New("--values-file requires a path")
		}
		content, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("read --values-file: %w", err)
		}
		raw = string(content)
	}
	if strings.TrimSpace(raw) == "" {
		if inlineProvided || fileProvided {
			return nil, errors.New("parse manual move values: expected a JSON object")
		}
		return nil, nil
	}
	var values map[string]map[string]string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil, fmt.Errorf("parse manual move values: %w", err)
	}
	if values == nil {
		return nil, errors.New("parse manual move values: expected a JSON object")
	}
	return values, nil
}

func writeTaskDependencyConfirmationRequired(stderr io.Writer, taskRef string, count *int) {
	writeTaskDependencyConfirmationRequiredForCommand(stderr, taskRef, count, "", nil)
}

func writeTaskDependencyConfirmationRequiredForCommand(
	stderr io.Writer,
	taskRef string,
	count *int,
	command string,
	recoveryErr error,
) {
	if count == nil {
		panic("dependency confirmation outcome requires an unsatisfied dependency count")
	}
	fmt.Fprintf(stderr, "Task %s has %d unsatisfied dependencies.\n", taskRef, *count)
	fmt.Fprintf(stderr, "Review them with `%s task show %s`.\n", config.Command, taskRef)
	if recoveryErr != nil {
		fmt.Fprintf(stderr, "Could not build the move retry command: %v\n", recoveryErr)
		return
	}
	if command = strings.TrimSpace(command); command != "" {
		fmt.Fprintf(stderr, "Rerun with `%s --ignore-dependencies` to proceed.\n", command)
		return
	}
	fmt.Fprintln(stderr, "Rerun with `--ignore-dependencies` to proceed.")
}

type worktreeSetupProgressSubscriber interface {
	SubscribeWorktreeSetup(context.Context, *worktreepb.SetupSubscribeRequest) (apicontract.WorktreeSetupSubscription, error)
}

const workflowTaskSetupObservationTimeout = 2 * time.Minute

type worktreeSetupObservation struct {
	cancel context.CancelCauseFunc
	done   <-chan worktreeSetupObservationResult
}

type worktreeSetupObservationResult struct {
	terminal *worktreepb.SetupEvent
	err      error
}

type worktreeSetupObservationError struct{ cause error }

func (e *worktreeSetupObservationError) Error() string { return e.cause.Error() }
func (e *worktreeSetupObservationError) Unwrap() error { return e.cause }

type taskSetupActionKind string

const (
	taskSetupActionRetry         taskSetupActionKind = "retry"
	taskSetupActionChooseNone    taskSetupActionKind = "choose_none"
	taskSetupActionChooseHead    taskSetupActionKind = "choose_head"
	taskSetupActionChooseDefault taskSetupActionKind = "choose_default"
	taskSetupActionChooseRef     taskSetupActionKind = "choose_ref"
	taskSetupActionInspect       taskSetupActionKind = "inspect"
	taskSetupActionListWorktrees taskSetupActionKind = "list_worktrees"
	taskSetupActionMove          taskSetupActionKind = "move"
)

type taskSetupAction struct {
	Kind taskSetupActionKind
	Args []string
}

type taskSetupOutcomeKind string

type taskSetupObservedActionKind string

const (
	taskSetupOutcomeCompleted, taskSetupOutcomeObservedSetupFailure, taskSetupOutcomeObservationFailure taskSetupOutcomeKind        = "completed", "observed_setup_failure", "observation_failure"
	taskSetupOutcomeAlreadyStartedConflict, taskSetupOutcomeMoveSetupFailure                            taskSetupOutcomeKind        = "already_started_conflict", "move_setup_failure"
	taskSetupOutcomeMoveReplacementSetupFailure                                                         taskSetupOutcomeKind        = "move_replacement_setup_failure"
	taskSetupOutcomeReplacementSetupFailure                                                             taskSetupOutcomeKind        = "replacement_setup_failure"
	taskSetupObservedActionStart, taskSetupObservedActionResume                                         taskSetupObservedActionKind = "start", "resume"
)

type taskSetupGuidance struct {
	Outcome              taskSetupOutcomeKind
	Diagnostic           *string
	ScriptPath           *string
	RetainedRoot         *string
	RetainedPreviousRoot *string
	RecoveryUnavailable  *string
	Actions              []taskSetupAction
}

func projectTaskSetupGuidance(action taskSetupObservedActionKind, taskRef string, projectRef *string, terminal *worktreepb.SetupEvent, observationErr error) (taskSetupGuidance, error) {
	if action != taskSetupObservedActionStart && action != taskSetupObservedActionResume {
		return taskSetupGuidance{}, fmt.Errorf("invalid observed Task setup action %q", action)
	}
	base := []string{config.Command, "task", string(action), taskRef}
	inspect := []string{config.Command, "task", "show", taskRef}
	if projectRef != nil {
		base = append(base, "--project", *projectRef)
		inspect = append(inspect, "--project", *projectRef)
	}
	inspection := []taskSetupAction{{Kind: taskSetupActionInspect, Args: inspect}, {Kind: taskSetupActionListWorktrees, Args: []string{config.Command, "worktree", "list"}}}
	if observationErr != nil {
		diagnostic, err := taskSetupDiagnostic(observationErr.Error())
		return taskSetupGuidance{Outcome: taskSetupOutcomeObservationFailure, Diagnostic: diagnostic, Actions: inspection}, err
	}
	if terminal == nil {
		return taskSetupGuidance{}, errors.New("Worktree Setup observation ended without a terminal result")
	}
	var retained *worktreepb.RetainedPreviousWorktree
	switch {
	case terminal.GetCompleted() != nil:
		retained = terminal.GetCompleted().GetRetainedPreviousWorktree()
	case terminal.GetNotRequired() != nil:
		retained = terminal.GetNotRequired().GetRetainedPreviousWorktree()
	case terminal.GetFailed() != nil:
		failed := terminal.GetFailed()
		result := taskSetupGuidance{Outcome: taskSetupOutcomeObservedSetupFailure, Diagnostic: proto.String(failed.Diagnostic), ScriptPath: failed.ScriptPath,
			RetainedRoot: setupRoot(failed.RetainedWorktree), RetainedPreviousRoot: setupRoot(failed.RetainedPreviousWorktree.GetWorktree())}
		if failed.RetryReadiness != worktreepb.SetupRetryReadiness_WORKTREE_SETUP_RETRY_READY {
			result.Actions = inspection
			return result, nil
		}
		if failed.ExecutionTarget == nil {
			return taskSetupGuidance{}, errors.New("retry-ready Task setup failure requires execution target")
		}
		if failed.RecoveryDisposition == worktreepb.SetupRecoveryDisposition_SETUP_RECOVERY_DISPOSITION_FRESH_REPLACEMENT {
			result.Outcome = taskSetupOutcomeReplacementSetupFailure
			actions, err := taskFreshTargetChoiceActions(base)
			result.Actions = actions
			return result, err
		}
		target := &taskpb.ExecutionTargetSelection{
			Mode:      failed.ExecutionTarget.Mode,
			CustomRef: failed.ExecutionTarget.CustomRef,
		}
		actions, err := taskTargetActions(base, target, nil)
		result.Actions = actions
		return result, err
	default:
		return taskSetupGuidance{}, errors.New("Worktree Setup observation returned a non-terminal phase")
	}
	result := taskSetupGuidance{Outcome: taskSetupOutcomeCompleted}
	if retained != nil {
		result.RetainedPreviousRoot = setupRoot(retained.GetWorktree())
		result.Actions = []taskSetupAction{{Kind: taskSetupActionListWorktrees, Args: []string{config.Command, "worktree", "list"}}}
	}
	return result, nil
}

func setupRoot(worktree *worktreepb.RegisteredFacts) *string {
	if worktree == nil {
		return nil
	}
	return &worktree.Git.CanonicalRoot
}

func taskTargetActions(
	base []string,
	current *taskpb.ExecutionTargetSelection,
	branchName *string,
) ([]taskSetupAction, error) {
	retryArgs, err := taskMoveRecoveryArgsWithExecutionOptions(
		base,
		current,
		branchName,
		taskMoveRecoverySameRequest,
	)
	if err != nil {
		return nil, err
	}
	choices, err := taskTargetChoiceActions(base, branchName)
	if err != nil {
		return nil, err
	}
	actions := []taskSetupAction{{Kind: taskSetupActionRetry, Args: retryArgs}}
	return append(actions, choices...), nil
}

func taskTargetChoiceActions(base []string, branchName *string) ([]taskSetupAction, error) {
	choices := []struct {
		kind   taskSetupActionKind
		target taskpb.ExecutionTargetSelection
	}{
		{
			kind: taskSetupActionChooseNone,
			target: taskpb.ExecutionTargetSelection{
				Mode: workflowpb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_NONE,
			},
		},
		{
			kind: taskSetupActionChooseHead,
			target: taskpb.ExecutionTargetSelection{
				Mode: workflowpb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_HEAD,
			},
		},
		{
			kind: taskSetupActionChooseDefault,
			target: taskpb.ExecutionTargetSelection{
				Mode: workflowpb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_DEFAULT_BRANCH,
			},
		},
		{
			kind: taskSetupActionChooseRef,
			target: taskpb.ExecutionTargetSelection{
				Mode:      workflowpb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_CUSTOM_REF,
				CustomRef: proto.String("<revision>"),
			},
		},
	}
	actions := make([]taskSetupAction, 0, len(choices))
	for _, choice := range choices {
		args, err := taskMoveRecoveryArgsWithExecutionOptions(
			base,
			&choice.target,
			branchName,
			taskMoveRecoveryTargetChoice,
		)
		if err != nil {
			return nil, err
		}
		actions = append(actions, taskSetupAction{Kind: choice.kind, Args: args})
	}
	return actions, nil
}

func taskFreshTargetChoiceActions(base []string) ([]taskSetupAction, error) {
	return taskTargetChoiceActions(base, proto.String("<new-branch-name>"))
}

type taskMoveRecoveryOptionMode uint8

const (
	taskMoveRecoverySameRequest taskMoveRecoveryOptionMode = iota
	taskMoveRecoveryTargetChoice
)

func taskMoveRecoveryArgsWithExecutionOptions(
	base []string,
	executionTarget *taskpb.ExecutionTargetSelection,
	branchName *string,
	mode taskMoveRecoveryOptionMode,
) ([]string, error) {
	args := append([]string(nil), base...)
	if executionTarget != nil {
		selector, err := taskExecutionTargetSelector(executionTarget.Mode, executionTarget.CustomRef)
		if err != nil {
			return nil, err
		}
		args = append(args, "--execution-target", selector)
	}
	// Same-request retries preserve the exact user intent for server validation.
	// Alternatives carry a branch only when their typed target manages a Worktree.
	keepBranch := mode == taskMoveRecoverySameRequest ||
		(mode == taskMoveRecoveryTargetChoice &&
			executionTarget != nil &&
			executionTarget.Mode != workflowpb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_NONE)
	if mode != taskMoveRecoverySameRequest && mode != taskMoveRecoveryTargetChoice {
		return nil, fmt.Errorf("invalid Task move recovery option mode %d", mode)
	}
	if branchName != nil && keepBranch {
		args = append(args, "--branch-name", *branchName)
	}
	return args, nil
}

func taskAlreadyStartedGuidance(taskRef string, project *string) taskSetupGuidance {
	resume := []string{config.Command, "task", "resume", taskRef}
	move := []string{config.Command, "task", "move", taskRef, "<target-node-key>"}
	if project != nil {
		resume = append(resume, "--project", *project)
		move = append(move, "--project", *project)
	}
	return taskSetupGuidance{Outcome: taskSetupOutcomeAlreadyStartedConflict, Actions: []taskSetupAction{{Kind: taskSetupActionRetry, Args: resume}, {Kind: taskSetupActionMove, Args: move}}}
}

func taskMoveRecoveryArgs(
	taskRef string,
	targetNode string,
	project *string,
	commentary *string,
	transition *string,
	values map[string]map[string]string,
	ignore bool,
	jsonOutput bool,
) ([]string, error) {
	args := []string{config.Command, "task", "move", taskRef, targetNode}
	for _, option := range []struct {
		flag  string
		value *string
	}{{"--project", project}, {"--commentary", commentary}, {"--transition", transition}} {
		if option.value != nil {
			args = append(args, option.flag, *option.value)
		}
	}
	if len(values) != 0 {
		encoded, err := json.Marshal(values)
		if err != nil {
			return nil, err
		}
		args = append(args, "--values-json", string(encoded))
	}
	if ignore {
		args = append(args, "--ignore-dependencies")
	}
	if jsonOutput {
		args = append(args, "--json")
	}
	return args, nil
}

func projectRetainedSetupGuidance(
	base []string,
	target *taskpb.ExecutionTargetSelection,
	branchName *string,
	setupErr *worktreecontract.SetupRetainedError,
	recoveryErr error,
) (taskSetupGuidance, error) {
	details := setupErr.Details
	result := taskSetupGuidance{
		Diagnostic: &details.Diagnostic, ScriptPath: &details.ScriptPath,
		RetainedRoot: setupRoot(details.Worktree), RetainedPreviousRoot: setupRoot(details.RetainedPreviousWorktree.GetWorktree()),
	}
	freshReplacement := details.RecoveryDisposition == worktreepb.SetupRecoveryDisposition_SETUP_RECOVERY_DISPOSITION_FRESH_REPLACEMENT
	if freshReplacement {
		result.Outcome = taskSetupOutcomeMoveReplacementSetupFailure
	} else {
		result.Outcome = taskSetupOutcomeMoveSetupFailure
	}
	if recoveryErr != nil {
		result.RecoveryUnavailable = proto.String(recoveryErr.Error())
		return result, nil
	}
	if freshReplacement {
		actions, err := taskFreshTargetChoiceActions(base)
		result.Actions = actions
		return result, err
	} else {
		actions, err := taskTargetActions(base, target, branchName)
		result.Actions = actions
		return result, err
	}
}

func writeTaskSetupFailure(stderr io.Writer, action taskSetupObservedActionKind, taskRef string, project *string, target *taskpb.ExecutionTargetSelection, err error) bool {
	var setupErr *worktreecontract.SetupRetainedError
	if !errors.As(err, &setupErr) {
		return false
	}
	base := []string{config.Command, "task", string(action), taskRef}
	if project != nil {
		base = append(base, "--project", *project)
	}
	guidance, projectionErr := projectRetainedSetupGuidance(base, target, nil, setupErr, nil)
	if projectionErr != nil {
		fmt.Fprintln(stderr, errors.Join(err, projectionErr))
		return true
	}
	guidance.Outcome = taskSetupOutcomeObservedSetupFailure
	if setupErr.Details.RecoveryDisposition == worktreepb.SetupRecoveryDisposition_SETUP_RECOVERY_DISPOSITION_FRESH_REPLACEMENT {
		guidance.Outcome = taskSetupOutcomeReplacementSetupFailure
	}
	renderTaskSetupGuidance(stderr, guidance)
	return true
}

func taskSetupStringPointer(value string) *string { return &value }

func taskSetupDiagnostic(value string) (*string, error) {
	if strings.TrimSpace(value) == "" {
		return nil, errors.New("Task setup diagnostic must not be blank")
	}
	return &value, nil
}

func taskExecutionTargetSelector(mode workflowpb.ExecutionTargetMode, customRef *string) (string, error) {
	switch mode {
	case workflowpb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_NONE:
		return "none", nil
	case workflowpb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_HEAD:
		return "head", nil
	case workflowpb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_DEFAULT_BRANCH:
		return "default-branch", nil
	case workflowpb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_CUSTOM_REF:
		if customRef != nil {
			return "ref:" + *customRef, nil
		}
	}
	return "", errors.New("invalid recovery execution target")
}

func runWorkflowMutationWithSetupProgress[T any](
	ctx context.Context,
	remote apicontract.WorkflowService,
	stderr io.Writer,
	mutate func(context.Context, worktreecontract.SetupOperationID) (T, error),
	shouldWait func(T) bool,
) (T, *worktreepb.SetupEvent, error) {
	ctx, cancel := context.WithTimeout(ctx, workflowTaskSetupObservationTimeout)
	defer cancel()
	setupOperationID := worktreecontract.NewSetupOperationID()
	observation, err := subscribeWorktreeSetupProgress(ctx, remote, setupOperationID, stderr)
	if err != nil {
		var zero T
		return zero, nil, &worktreeSetupObservationError{cause: fmt.Errorf("subscribe to Worktree Setup operation: %w", err)}
	}
	defer observation.cancel(context.Canceled)
	resp, mutateErr := mutate(ctx, setupOperationID)
	if mutateErr != nil || !shouldWait(resp) {
		observation.cancel(context.Canceled)
		<-observation.done
		if ctx.Err() != nil {
			return resp, nil, &worktreeSetupObservationError{cause: ctx.Err()}
		}
		return resp, nil, mutateErr
	}
	select {
	case result := <-observation.done:
		if result.err != nil {
			return resp, nil, &worktreeSetupObservationError{cause: result.err}
		}
		return resp, result.terminal, nil
	case <-ctx.Done():
		observation.cancel(ctx.Err())
		<-observation.done
		return resp, nil, &worktreeSetupObservationError{cause: ctx.Err()}
	}
}

func subscribeWorktreeSetupProgress(ctx context.Context, remote apicontract.WorkflowService, setupOperationID worktreecontract.SetupOperationID, stderr io.Writer) (worktreeSetupObservation, error) {
	subscriber, ok := remote.(worktreeSetupProgressSubscriber)
	if !ok {
		return worktreeSetupObservation{}, errors.New("worktree setup progress subscription is unavailable")
	}
	observationCtx, cancel := context.WithCancelCause(ctx)
	subscription, err := subscriber.SubscribeWorktreeSetup(observationCtx, &worktreepb.SetupSubscribeRequest{SetupOperationId: setupOperationID.String()})
	if err != nil {
		cancel(context.Canceled)
		return worktreeSetupObservation{}, err
	}
	done := make(chan worktreeSetupObservationResult, 1)
	go func() {
		defer func() { _ = subscription.Close() }()
		for {
			event, err := subscription.Next(observationCtx)
			if err != nil {
				if errors.Is(err, io.EOF) {
					done <- worktreeSetupObservationResult{err: io.ErrUnexpectedEOF}
					return
				}
				if cause := context.Cause(observationCtx); cause != nil {
					done <- worktreeSetupObservationResult{err: cause}
				} else {
					done <- worktreeSetupObservationResult{err: err}
				}
				return
			}
			if event.GetSetupOperationId() != setupOperationID.String() {
				done <- worktreeSetupObservationResult{err: errors.New("worktree setup event operation ID does not match subscription")}
				return
			}
			writeWorktreeSetupProgress(stderr, event)
			if event.GetCompleted() != nil ||
				event.GetNotRequired() != nil ||
				event.GetFailed() != nil {
				done <- worktreeSetupObservationResult{terminal: event}
				return
			}
		}
	}()
	return worktreeSetupObservation{cancel: cancel, done: done}, nil
}

func finishObservedTaskSetup(action taskSetupObservedActionKind, stderr io.Writer, taskRef string, projectRef *string, terminal *worktreepb.SetupEvent) bool {
	guidance, err := projectTaskSetupGuidance(action, taskRef, projectRef, terminal, nil)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return false
	}
	renderTaskSetupGuidance(stderr, guidance)
	return guidance.Outcome == taskSetupOutcomeCompleted
}

func writeTaskSetupObservationError(action taskSetupObservedActionKind, stderr io.Writer, taskRef string, projectRef *string, err error) bool {
	var observationErr *worktreeSetupObservationError
	if !errors.As(err, &observationErr) {
		return false
	}
	guidance, projectionErr := projectTaskSetupGuidance(action, taskRef, projectRef, nil, observationErr)
	if projectionErr != nil {
		fmt.Fprintln(stderr, projectionErr)
		return true
	}
	renderTaskSetupGuidance(stderr, guidance)
	return true
}

func renderTaskSetupGuidance(stderr io.Writer, guidance taskSetupGuidance) {
	switch guidance.Outcome {
	case taskSetupOutcomeCompleted, taskSetupOutcomeObservationFailure:
	case taskSetupOutcomeObservedSetupFailure, taskSetupOutcomeReplacementSetupFailure:
		fmt.Fprintln(stderr, "Worktree setup failed.")
	case taskSetupOutcomeAlreadyStartedConflict:
		fmt.Fprintln(stderr, "The Task is already started. Resume it if interrupted; otherwise move it.")
	case taskSetupOutcomeMoveSetupFailure, taskSetupOutcomeMoveReplacementSetupFailure:
		fmt.Fprintln(stderr, "Worktree setup failed.")
		fmt.Fprintln(stderr, "The move was not applied.")
	default:
		panic(fmt.Sprintf("render Task setup guidance with invalid outcome %q", guidance.Outcome))
	}
	if guidance.Outcome == taskSetupOutcomeMoveReplacementSetupFailure || guidance.Outcome == taskSetupOutcomeReplacementSetupFailure {
		fmt.Fprintln(stderr, "The failed replacement Worktree was retained but is not the Task target. Choose another target with a free branch name; setup will not be retried in this root.")
	}
	if guidance.ScriptPath != nil {
		fmt.Fprintln(stderr, *guidance.ScriptPath)
	}
	if guidance.Diagnostic != nil {
		fmt.Fprintln(stderr, *guidance.Diagnostic)
	}
	if guidance.RetainedRoot != nil {
		fmt.Fprintf(stderr, "Retained Worktree: %s\n", *guidance.RetainedRoot)
	}
	if guidance.RetainedPreviousRoot != nil {
		renderRetainedWorktreeRootGuidance(stderr, *guidance.RetainedPreviousRoot)
	}
	if guidance.RecoveryUnavailable != nil {
		fmt.Fprintf(stderr, "Could not build the move retry command: %s\n", *guidance.RecoveryUnavailable)
	}
	for _, action := range guidance.Actions {
		fmt.Fprintf(stderr, "  %s\n", commandString(action.Args))
	}
}

func renderRetainedWorktreeGuidance(stderr io.Writer, retained *worktreepb.RetainedPreviousWorktree) {
	if retained == nil {
		return
	}
	renderRetainedWorktreeRootGuidance(stderr, retained.GetWorktree().GetGit().GetCanonicalRoot())
}

func renderRetainedWorktreeRootGuidance(stderr io.Writer, root string) {
	fmt.Fprintf(stderr, "Warning: previous Worktree retained at %s\n  %s\n", root, commandString([]string{config.Command, "worktree", "list"}))
}

func writeWorktreeSetupProgress(stderr io.Writer, event *worktreepb.SetupEvent) {
	if event.GetStarted() == nil {
		return
	}
	fmt.Fprintf(stderr, "Waiting for worktree setup script %s in %s.\n", event.GetStarted().GetScriptPath(), event.GetStarted().GetWorktreeRoot())
}
