package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	"buf.build/go/protovalidate"
	"github.com/coder/websocket"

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
	"core/shared/workflowkey"
	"core/shared/worktreecontract"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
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
		task, err := remote.CreateWorkflowTask(ctx, &taskpb.CreateRequest{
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
	var projectRef *string
	registerOptionalStringFlag(fs, "project", taskProjectFlagHelp, &projectRef)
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
		task, err := resolveWorkflowTask(context.Background(), cfg, remote, remote, projectRef, positionals[0])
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
	var projectRef *string
	registerOptionalStringFlag(fs, "project", taskProjectFlagHelp, &projectRef)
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
		task, err := resolveWorkflowTask(context.Background(), cfg, remote, remote, projectRef, positionals[0])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		taskID := task.Summary.Id
		resp, err := awaitTaskPreparation(stderr, "Starting", taskDisplayID(task), func(ctx context.Context) (*taskpb.StartSuccess, error) {
			return remote.StartWorkflowTask(ctx, &taskpb.StartRequest{
				TaskId:                     taskID,
				InvokingSessionId:          invokingSessionID,
				ExecutionTarget:            executionTarget,
				BranchName:                 branchName,
				ProceedDespiteDependencies: *ignoreDependencies,
			})
		})
		if err != nil {
			if writeTaskPreparationObservationError(stderr, taskID, err) {
				return 1
			}
			recoveryArgs := taskCommandArgs("start", taskID)
			if projectRef != nil {
				recoveryArgs = append(recoveryArgs, "--project", task.Project.ProjectKey)
			}
			if *ignoreDependencies {
				recoveryArgs = append(recoveryArgs, "--ignore-dependencies")
			}
			if writeTaskSetupFailure(stdout, stderr, recoveryArgs, executionTarget, branchName, *jsonOut, false, nil, err) {
				return 1
			}
			var conflict *serverapi.WorkflowTaskStartConflictError
			if errors.As(err, &conflict) && conflict.Reason == serverapi.WorkflowTaskStartConflictAlreadyStarted {
				writeTaskAlreadyStartedGuidance(stderr, taskID, projectRef, task.Project.ProjectKey)
				return 1
			}
			if !writeWorkflowTaskTargetOrBranchError(stderr, task.Summary, err) &&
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
				writeTaskDependencyConfirmationRequiredForCommand(stderr, task.Summary.ShortId, taskID, &count, "", nil)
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
		applied := resp.GetApplied()
		renderRetainedWorktreeGuidance(stderr, applied.RetainedPreviousWorktree)
		if *jsonOut {
			return writeCommandJSON(stdout, stderr, output)
		}
		if err := writeTaskStartResult(stdout, task, applied); err != nil {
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

func writeWorkflowExecutionTargetError(stderr io.Writer, task *taskpb.TaskSummary, err error) bool {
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
				task.ShortId,
				"default-branch",
				workflowDefaultBranchResolutionFailureMessage(resolutionErr.Code),
			)
			fmt.Fprintf(stderr, "Resolution code: %s\n", resolutionErr.Code)
			if resolutionErr.Diagnostic != nil {
				fmt.Fprintf(stderr, "Git diagnostic: %s\n", *resolutionErr.Diagnostic)
			}
			fmt.Fprintf(stderr, "Retry Task Start for %s with one of these execution targets:\n", task.ShortId)
			for _, selector := range []string{"none", "head", "default-branch", "ref:<revision>"} {
				command := []string{
					config.Command, "task", "start", task.Id, "--execution-target", selector,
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
	var projectRef *string
	registerOptionalStringFlag(fs, "project", taskProjectFlagHelp, &projectRef)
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
		task, err := resolveWorkflowTask(context.Background(), cfg, remote, remote, projectRef, positionals[0])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		displayID := taskDisplayID(task)
		ctx, cancel := context.WithTimeout(context.Background(), workflowCommandTimeout)
		defer cancel()
		response, err := remote.DeleteWorkflowTask(ctx, &taskpb.DeleteRequest{TaskId: task.Summary.Id})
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
	var projectRef *string
	registerOptionalStringFlag(fs, "project", taskProjectFlagHelp, &projectRef)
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
		task, err := resolveWorkflowTask(context.Background(), cfg, remote, remote, projectRef, positionals[0])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		taskID := task.Summary.Id
		resp, err := awaitTaskPreparation(stderr, "Resuming", taskDisplayID(task), func(ctx context.Context) (*taskpb.ResumeSuccess, error) {
			return remote.ResumeWorkflowTask(ctx, &taskpb.ResumeRequest{
				TaskId:            taskID,
				InvokingSessionId: invokingSessionID,
				ExecutionTarget:   executionTarget,
				BranchName:        branchName,
			})
		})
		if err != nil {
			if writeTaskPreparationObservationError(stderr, taskID, err) {
				return 1
			}
			recoveryArgs := taskCommandArgs("resume", taskID)
			if projectRef != nil {
				recoveryArgs = append(recoveryArgs, "--project", task.Project.ProjectKey)
			}
			if writeTaskSetupFailure(stdout, stderr, recoveryArgs, executionTarget, branchName, false, false, nil, err) {
				return 1
			}
			if writeWorkflowTaskTargetOrBranchError(stderr, task.Summary, err) ||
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
		if noOp := resp.GetNoOp(); noOp != nil {
			renderRetainedWorktreeGuidance(stderr, noOp.RetainedPreviousWorktree)
			fmt.Fprintf(stdout, "Task %s is already resumed.\n", task.Summary.ShortId)
			return 0
		}
		applied := resp.GetApplied()
		renderRetainedWorktreeGuidance(stderr, applied.RetainedPreviousWorktree)
		if err := writeTaskResumeResult(stdout, task, applied); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	})
}

func taskInterruptSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" task interrupt", stderr, taskInterruptUsage)
	var projectRef *string
	registerOptionalStringFlag(fs, "project", taskProjectFlagHelp, &projectRef)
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
		task, err := resolveWorkflowTask(context.Background(), cfg, remote, remote, projectRef, positionals[0])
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
			TaskId:            task.Summary.Id,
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
		writeTaskLifecycleResult(stdout, "Interrupted", taskDisplayID(task))
		return 0
	})
}

func taskApproveSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" task approve", stderr, taskApproveUsage)
	projectRef := fs.String("project", ".", "Project key, UUID, or attached workspace path used to resolve a Task Short ID")
	transitionKey := fs.String("transition", "", "Workflow Transition key to select an approval")
	sourceNodeKey := fs.String("from", "", "source Node key to select an approval")
	positionals, ok, exitCode := parseInterspersedPositionals(fs, args)
	if !ok {
		return exitCode
	}
	if len(positionals) != 1 {
		fmt.Fprintln(stderr, "task approve requires <short-id-or-task-id>")
		return 2
	}
	if flagExplicit(fs, "transition") {
		*transitionKey = workflowkey.Canonical(*transitionKey)
	}
	if flagExplicit(fs, "from") {
		*sourceNodeKey = workflowkey.Canonical(*sourceNodeKey)
	}
	if flagExplicit(fs, "transition") && *transitionKey == "" {
		fmt.Fprintln(stderr, "--transition requires a non-blank Workflow Transition key")
		return 2
	}
	if flagExplicit(fs, "from") && *sourceNodeKey == "" {
		fmt.Fprintln(stderr, "--from requires a non-blank source Node key")
		return 2
	}
	invokingSessionID, err := workflowTaskInvokingSessionID()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return runWorkflowCommandSession(stderr, func(cfg config.Connection, remote *client.Remote) int {
		ctx, cancel := context.WithTimeout(context.Background(), workflowCommandTimeout)
		defer cancel()
		task, err := resolveWorkflowTask(ctx, cfg, remote, remote, projectRef, positionals[0])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		target := &taskpb.ApproveTaskTarget{TaskId: task.Summary.Id}
		if flagExplicit(fs, "transition") {
			target.TransitionKey = transitionKey
		}
		if flagExplicit(fs, "from") {
			target.SourceNodeKey = sourceNodeKey
		}
		resp, err := remote.ApproveWorkflowTask(ctx, &taskpb.ApproveRequest{
			Target:            &taskpb.ApproveRequest_Task{Task: target},
			InvokingSessionId: invokingSessionID,
		})
		if err != nil {
			if !writeWorkflowTaskApprovalSelectionError(stderr, err) &&
				!writeWorkflowTaskApprovalSelectorValidationError(stderr, err) &&
				!writeWorkflowTaskContextSelectionError(stderr, err) &&
				!writeWorkflowTaskMutationSelfTargetError(stderr, err) {
				fmt.Fprintln(stderr, err)
			}
			return 1
		}
		applied := resp.GetApplied()
		detail, err := getWorkflowTask(context.Background(), remote, &taskpb.GetRequest{TaskId: &applied.TaskId})
		if err != nil {
			fmt.Fprintf(stderr, "approved workflow change for task %s but failed to load task detail for output: %v\n", positionals[0], err)
			return 1
		}
		writeTaskLifecycleResult(stdout, "Approved", taskDisplayID(detail))
		return 0
	})
}

func taskMoveSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" task move", stderr, taskMoveUsage)
	var projectRef *string
	registerOptionalStringFlag(fs, "project", taskProjectFlagHelp, &projectRef)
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
		task, err := resolveWorkflowTask(context.Background(), cfg, remote, remote, projectRef, positionals[0])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		taskID := task.Summary.Id
		var recoveryProject *string
		if projectRef != nil {
			recoveryProject = &task.Project.ProjectKey
		}
		workflowID, err := runtimeids.ParseWorkflowID(task.Workflow.WorkflowId)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		targetNodeID := positionals[1]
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
			return writeTaskMoveOutcome(stdout, stderr, taskID, &task.Summary.ShortId, &taskpb.MoveSuccess{
				Outcome: &taskpb.MoveSuccess_NoOp{NoOp: &taskpb.MoveNoOp{CurrentNodes: noOp.CurrentNodes}},
			}, *jsonOut, nil, nil, nil)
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
		var recoveryCommentary *string
		if flagExplicit(fs, "commentary") {
			recoveryCommentary = commentary
		}
		humanRecoveryArgs := func() ([]string, error) {
			recoveryTarget := positionals[1]
			if _, err := runtimeids.ParseCanonicalUUIDv4(recoveryTarget, "target node ID"); err == nil {
				recoveryTarget, err = taskMoveDestinationKey(context.Background(), remote, task, targetNodeID)
				if err != nil {
					return nil, err
				}
			}
			return taskMoveRecoveryArgs(
				positionals[0],
				recoveryTarget,
				recoveryProject,
				recoveryCommentary,
				transitionKey,
				values,
				*ignoreDependencies,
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
		writeTaskActionPending(stderr, "Moving", positionals[0])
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
			if writeTaskPreparationObservationError(stderr, taskID, err) {
				return 1
			}
			var setupErr *worktreecontract.SetupRetainedError
			if errors.As(err, &setupErr) {
				if *jsonOut {
					_ = writeCommandJSON(stdout, stderr, taskSetupRetainedOutput(setupErr.Details))
					return 1
				}
				recoveryArgs, recoveryErr := humanRecoveryArgs()
				if writeTaskSetupFailure(stdout, stderr, recoveryArgs, executionTarget, branchName, false, true, recoveryErr, err) {
					return 1
				}
			}
			if !writeWorkflowTaskTargetOrBranchError(stderr, task.Summary, err) &&
				!writeWorkflowTaskMutationSelfTargetError(stderr, err) {
				fmt.Fprintln(stderr, err)
			}
			return 1
		}
		return writeTaskMoveOutcome(
			stdout,
			stderr,
			taskID,
			&task.Summary.ShortId,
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
	taskID string,
	shortID *string,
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
	displayID := taskID
	if shortID != nil {
		displayID = *shortID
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
				)
			}
			recoveryCommand := ""
			if recoveryErr == nil {
				recoveryCommand = commandString(recoveryArgs)
			}
			writeTaskDependencyConfirmationRequiredForCommand(
				stderr,
				displayID,
				taskID,
				&count,
				recoveryCommand,
				recoveryErr,
			)
		}
		return 1
	}
	action := "Moved"
	if noOp := resp.GetNoOp(); noOp != nil {
		action = "No-op move"
		renderRetainedWorktreeGuidance(stderr, noOp.RetainedPreviousWorktree)
	} else {
		renderRetainedWorktreeGuidance(stderr, resp.GetApplied().RetainedPreviousWorktree)
	}
	if jsonOut {
		return writeCommandJSON(stdout, stderr, output)
	}
	writeTaskLifecycleResult(stdout, action, displayID)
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

func writeTaskDependencyConfirmationRequiredForCommand(
	stderr io.Writer,
	displayID string,
	taskID string,
	count *int,
	command string,
	recoveryErr error,
) {
	if count == nil {
		panic("dependency confirmation outcome requires an unsatisfied dependency count")
	}
	fmt.Fprintf(stderr, "Task %s has %d unsatisfied dependencies.\n", displayID, *count)
	fmt.Fprintf(stderr, "Review them with `%s task show %s`.\n", config.Command, taskID)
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

const workflowTaskPreparationTimeout = 2 * time.Minute

func awaitTaskPreparation[T any](stderr io.Writer, verb, taskRef string, mutate func(context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(context.Background(), workflowTaskPreparationTimeout)
	defer cancel()
	writeTaskActionPending(stderr, verb, taskRef)
	return mutate(ctx)
}

func writeTaskActionPending(stderr io.Writer, verb, taskRef string) {
	fmt.Fprintf(stderr, "%s task %s…\n", verb, taskRef)
}

func writeTaskPreparationObservationError(stderr io.Writer, taskID string, err error) bool {
	var networkError net.Error
	var invalidResponse *client.InvalidResponseError
	var unavailable *client.ServerUnavailableError
	var websocketClose websocket.CloseError
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) &&
		!errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.ErrClosedPipe) &&
		!errors.Is(err, net.ErrClosed) && !errors.As(err, &networkError) &&
		!errors.As(err, &invalidResponse) && !errors.As(err, &unavailable) && !errors.As(err, &websocketClose) {
		return false
	}
	fmt.Fprintf(stderr, "Could not confirm the Task outcome: %v\n", err)
	fmt.Fprintf(stderr, "  %s\n", commandString(taskCommandArgs("show", taskID)))
	fmt.Fprintf(stderr, "  %s\n", commandString([]string{config.Command, "worktree", "list"}))
	return true
}

type taskSetupActionKind string

const (
	taskSetupActionRetry         taskSetupActionKind = "retry"
	taskSetupActionChooseNone    taskSetupActionKind = "choose_none"
	taskSetupActionChooseHead    taskSetupActionKind = "choose_head"
	taskSetupActionChooseDefault taskSetupActionKind = "choose_default"
	taskSetupActionChooseRef     taskSetupActionKind = "choose_ref"
)

type taskSetupAction struct {
	Kind taskSetupActionKind
	Args []string
}

func taskTargetActions(
	base []string,
	current *taskpb.ExecutionTargetSelection,
	branchName *string,
) ([]taskSetupAction, error) {
	retryArgs, err := taskMoveRecoveryArgsWithExecutionOptions(base, current, branchName)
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
		target *taskpb.ExecutionTargetSelection
	}{
		{
			kind: taskSetupActionChooseNone,
			target: &taskpb.ExecutionTargetSelection{
				Mode: workflowpb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_NONE,
			},
		},
		{
			kind: taskSetupActionChooseHead,
			target: &taskpb.ExecutionTargetSelection{
				Mode: workflowpb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_HEAD,
			},
		},
		{
			kind: taskSetupActionChooseDefault,
			target: &taskpb.ExecutionTargetSelection{
				Mode: workflowpb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_DEFAULT_BRANCH,
			},
		},
		{
			kind: taskSetupActionChooseRef,
			target: &taskpb.ExecutionTargetSelection{
				Mode:      workflowpb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_CUSTOM_REF,
				CustomRef: proto.String("<revision>"),
			},
		},
	}
	actions := make([]taskSetupAction, 0, len(choices))
	for _, choice := range choices {
		choiceBranch := branchName
		if choice.target.Mode == workflowpb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_NONE {
			choiceBranch = nil
		}
		args, err := taskMoveRecoveryArgsWithExecutionOptions(base, choice.target, choiceBranch)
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

func taskCommandArgs(action, taskID string, positional ...string) []string {
	return append([]string{config.Command, "task", action, taskID}, positional...)
}

func writeTaskAlreadyStartedGuidance(stderr io.Writer, taskID string, project *string, projectKey string) {
	fmt.Fprintln(stderr, "The Task is already started. Resume it if interrupted; otherwise move it.")
	resume := taskCommandArgs("resume", taskID)
	move := taskCommandArgs("move", taskID, "<target-node-key>")
	if project != nil {
		resume = append(resume, "--project", projectKey)
		move = append(move, "--project", projectKey)
	}
	fmt.Fprintf(stderr, "  %s\n", commandString(resume))
	fmt.Fprintf(stderr, "  %s\n", commandString(move))
}

func taskMoveRecoveryArgs(
	taskID string,
	targetNode string,
	project *string,
	commentary *string,
	transition *string,
	values map[string]map[string]string,
	ignore bool,
) ([]string, error) {
	args := taskCommandArgs("move", taskID, targetNode)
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
	return args, nil
}

func taskMoveRecoveryArgsWithExecutionOptions(
	base []string,
	executionTarget *taskpb.ExecutionTargetSelection,
	branchName *string,
) ([]string, error) {
	args := append([]string(nil), base...)
	if executionTarget != nil {
		selector, err := taskExecutionTargetSelector(executionTarget.Mode, executionTarget.CustomRef)
		if err != nil {
			return nil, err
		}
		args = append(args, "--execution-target", selector)
	}
	if branchName != nil {
		args = append(args, "--branch-name", *branchName)
	}
	return args, nil
}

func taskSetupRecoveryActions(base []string, target *taskpb.ExecutionTargetSelection, branchName *string, disposition worktreepb.SetupRecoveryDisposition) ([]taskSetupAction, error) {
	if disposition == worktreepb.SetupRecoveryDisposition_SETUP_RECOVERY_DISPOSITION_FRESH_REPLACEMENT {
		return taskFreshTargetChoiceActions(base)
	}
	return taskTargetActions(base, target, branchName)
}

func writeTaskSetupFailure(
	stdout io.Writer,
	stderr io.Writer,
	base []string,
	target *taskpb.ExecutionTargetSelection,
	branchName *string,
	jsonOut bool,
	move bool,
	recoveryErr error,
	err error,
) bool {
	var setupErr *worktreecontract.SetupRetainedError
	if !errors.As(err, &setupErr) {
		return false
	}
	details := setupErr.Details
	if jsonOut {
		_ = writeCommandJSON(stdout, stderr, taskSetupRetainedOutput(details))
		return true
	}
	fmt.Fprintln(stderr, "Worktree setup failed.")
	if move {
		fmt.Fprintln(stderr, "The move was not applied.")
	}
	if details.RecoveryDisposition == worktreepb.SetupRecoveryDisposition_SETUP_RECOVERY_DISPOSITION_FRESH_REPLACEMENT {
		fmt.Fprintln(stderr, "The failed replacement Worktree was retained but is not the Task target. Choose another target with a free branch name; setup will not be retried in this root.")
	}
	fmt.Fprintln(stderr, details.ScriptPath)
	fmt.Fprintln(stderr, details.Diagnostic)
	fmt.Fprintf(stderr, "Retained Worktree: %s\n", details.Worktree.Git.CanonicalRoot)
	renderRetainedWorktreeGuidance(stderr, details.RetainedPreviousWorktree)
	if recoveryErr != nil {
		fmt.Fprintf(stderr, "Could not build the move retry command: %v\n", recoveryErr)
		return true
	}
	actions, recoveryErr := taskSetupRecoveryActions(base, target, branchName, details.RecoveryDisposition)
	if recoveryErr != nil {
		fmt.Fprintln(stderr, recoveryErr)
	}
	if move && len(actions) > 1 && actions[0].Kind == taskSetupActionRetry {
		retryArgs := actions[0].Args
		filtered := actions[:1]
		for _, choice := range actions[1:] {
			if !slices.Equal(retryArgs, choice.Args) {
				filtered = append(filtered, choice)
			}
		}
		actions = filtered
	}
	for _, action := range actions {
		fmt.Fprintf(stderr, "  %s\n", commandString(action.Args))
	}
	return true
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

func renderRetainedWorktreeGuidance(stderr io.Writer, retained *worktreepb.RetainedPreviousWorktree) {
	if retained == nil {
		return
	}
	root := retained.Worktree.Git.CanonicalRoot
	fmt.Fprintf(stderr, "Warning: previous Worktree retained at %s\n  %s\n", root, commandString([]string{config.Command, "worktree", "list"}))
}
