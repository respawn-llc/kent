package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"core/shared/client"
	"core/shared/config"
	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
)

func taskWaitSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	return taskObservationSubcommand(args, stdout, stderr, taskpb.ObservationMode_OBSERVATION_MODE_WAIT)
}

func taskWatchSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	return taskObservationSubcommand(args, stdout, stderr, taskpb.ObservationMode_OBSERVATION_MODE_WATCH)
}

func taskObservationUsage(mode taskpb.ObservationMode) commandUsage {
	if mode == taskpb.ObservationMode_OBSERVATION_MODE_WATCH {
		return leafCommandUsage(
			config.Command+" task watch [--project <project>] [--json] [--ignore-questions] [--ignore-approvals] <task>",
			"Report pending questions and workflow transition approvals as soon as they appear.",
			"Otherwise, wait until the task finishes, fails, or is interrupted.",
			"Ignored prompts stay pending. Workflow transition approvals are reported by default.",
			"",
			"Example: "+config.Command+" task watch KENT-123 --ignore-approvals",
			"",
			"To select an option for a prompt reported by --json:",
			"  "+config.Command+" question answer --session <answer_target.session_id> --question-id <question_id> --option <number>",
			"If watch only reports pending questions or approvals, it exits 0.",
			"To skip all prompts, use "+config.Command+" task wait. See "+config.Command+" task wait --help for exit codes.",
		)
	}
	return leafCommandUsage(
		config.Command+" task wait [--project <project>] [--json] [--include-approvals] <task>",
		"Wait until the task finishes, fails, or is interrupted.",
		"This command ignores questions and access requests.",
		"Workflow transition approvals are ignored by default. Use --include-approvals to report one.",
		"To handle them yourself, use "+config.Command+" task watch.",
		"",
		"Example: "+config.Command+" task wait KENT-123 --json",
		"",
		"The default output is text. Use --json to parse the result.",
		"Exit codes: 0 for success, 1 for failure, 2 for invalid arguments, 130 for interruption.",
	)
}

func taskObservationSubcommand(args []string, stdout io.Writer, stderr io.Writer, mode taskpb.ObservationMode) int {
	var diagnostics bytes.Buffer
	modeName := protoapi.TaskObservationMode.FromProto(mode)
	var includeApprovals, ignoreApprovals *bool
	fs := newCommandFlagSet(config.Command+" task "+modeName, &diagnostics, taskObservationUsage(mode))
	project := fs.String("project", ".", "Project key, UUID, or path")
	jsonOut := fs.Bool("json", false, "write a stable JSON envelope")
	filters := &observationPromptFilters{}
	if mode == taskpb.ObservationMode_OBSERVATION_MODE_WATCH {
		filters = registerObservationQuestionFilterFlags(fs)
	}
	switch mode {
	case taskpb.ObservationMode_OBSERVATION_MODE_WAIT:
		includeApprovals = fs.Bool("include-approvals", false, "return pending Workflow Transition Approvals")
	case taskpb.ObservationMode_OBSERVATION_MODE_WATCH:
		ignoreApprovals = fs.Bool("ignore-approvals", false, "ignore pending Workflow Transition Approvals")
	}
	positionals, ok, code := parseInterspersedPositionals(fs, args)
	if !ok {
		if code == 0 {
			_, _ = io.Copy(stderr, &diagnostics)
			return 0
		}
		if *jsonOut {
			return writeObservationUsage(stdout, strings.TrimSpace(diagnostics.String()))
		}
		_, _ = io.Copy(stderr, &diagnostics)
		return code
	}
	approvalPolicy := taskpb.ApprovalObservationPolicy_APPROVAL_OBSERVATION_POLICY_REPORT
	if mode == taskpb.ObservationMode_OBSERVATION_MODE_WAIT {
		approvalPolicy = taskpb.ApprovalObservationPolicy_APPROVAL_OBSERVATION_POLICY_IGNORE
		if *includeApprovals {
			approvalPolicy = taskpb.ApprovalObservationPolicy_APPROVAL_OBSERVATION_POLICY_REPORT
		}
	} else if *ignoreApprovals {
		approvalPolicy = taskpb.ApprovalObservationPolicy_APPROVAL_OBSERVATION_POLICY_IGNORE
	}
	if len(positionals) != 1 {
		if *jsonOut {
			return writeObservationUsage(stdout, "task reference is required")
		}
		fmt.Fprintln(stderr, "task reference is required")
		return 2
	}
	excludedPromptKinds := filters.excludedKinds()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *jsonOut {
		return taskObservationJSON(ctx, stdout, mode, approvalPolicy, *project, positionals[0], excludedPromptKinds)
	}
	return runWorkflowCommandSession(stderr, func(cfg config.Connection, remote *client.Remote) int {
		detail, response, err := observeWorkflowTask(
			ctx, cfg, remote, *project, positionals[0], mode, approvalPolicy, excludedPromptKinds,
		)
		if err != nil {
			fmt.Fprintln(stderr, err)
			if detail != nil && errors.Is(err, context.Canceled) {
				return 130
			}
			return 1
		}
		return writeTaskObservation(stdout, stderr, response, *project, len(excludedPromptKinds) > 0)
	})
}

func taskObservationJSON(
	ctx context.Context,
	stdout io.Writer,
	mode taskpb.ObservationMode,
	approvalPolicy taskpb.ApprovalObservationPolicy,
	projectRef string,
	ref string,
	excludedPromptKinds []promptpb.ObservationPromptKind,
) int {
	cfg, remote, err := openBindingCommandRemoteLifecycle(ctx, ".")
	var closeFn func() error
	if remote != nil {
		closeFn = remote.Close
	}
	operation := observationOperationTaskWait
	if mode == taskpb.ObservationMode_OBSERVATION_MODE_WATCH {
		operation = observationOperationTaskWatch
	}
	if err != nil {
		return emitObservationError(stdout, operation, nil, ctx, err, nil, closeFn)
	}
	detail, response, err := observeWorkflowTask(
		ctx, cfg, remote, projectRef, ref, mode, approvalPolicy, excludedPromptKinds,
	)
	var target observationJSONTarget
	if detail != nil {
		target = observationTargetTask(detail.Summary.Id)
	}
	if err != nil {
		return emitObservationError(stdout, operation, target, ctx, err, nil, closeFn)
	}
	if response.TaskId != detail.Summary.Id {
		err := &client.InvalidResponseError{
			Operation: "workflow task observation",
			Cause:     fmt.Errorf("response task ID %q does not match requested task %q", response.TaskId, detail.Summary.Id),
		}
		envelope, exitCode := projectObservationError(operation, target, ctx, err)
		return emitObservationJSONWithCleanup(stdout, envelope, exitCode, nil, closeFn)
	}
	envelope, exitCode, err := projectTaskObservationJSON(detail.Summary.Id, response)
	if err != nil {
		err = &client.InvalidResponseError{Operation: "workflow task observation", Cause: err}
		envelope, exitCode = projectObservationError(operation, target, ctx, err)
	}
	return emitObservationJSONWithCleanup(stdout, envelope, exitCode, nil, closeFn)
}

func observeWorkflowTask(
	ctx context.Context,
	cfg config.Connection,
	remote *client.Remote,
	projectRef string,
	ref string,
	mode taskpb.ObservationMode,
	approvalPolicy taskpb.ApprovalObservationPolicy,
	excludedPromptKinds []promptpb.ObservationPromptKind,
) (*taskpb.TaskDetail, *taskpb.ObserveSuccess, error) {
	detail, err := resolveWorkflowTask(ctx, cfg, remote, remote, projectRef, ref)
	if err != nil {
		return nil, nil, err
	}
	response, err := remote.ObserveWorkflowTask(ctx, &taskpb.ObserveRequest{
		TaskId: detail.Summary.Id, ProjectId: detail.Summary.ProjectId, Mode: mode,
		ApprovalPolicy:      approvalPolicy,
		ExcludedPromptKinds: excludedPromptKinds,
	})
	if err != nil {
		return detail, nil, err
	}
	return detail, response, nil
}

func writeTaskObservation(
	stdout io.Writer,
	stderr io.Writer,
	response *taskpb.ObserveSuccess,
	projectRef string,
	filtersEnabled bool,
) int {
	if stderr == nil {
		stderr = io.Discard
	}
	exitCode := 0
	questionCount := 0
	for _, outcome := range response.Outcomes {
		if outcome.GetQuestion() != nil {
			questionCount++
		}
	}
	for index, outcome := range response.Outcomes {
		if index > 0 {
			fmt.Fprintln(stdout)
		}
		switch selected := outcome.Outcome.(type) {
		case *taskpb.ObserveOutcome_Done:
			fmt.Fprintf(stdout, "Task %s entered Done status\n", response.TaskShortId)
		case *taskpb.ObserveOutcome_Question:
			detail := selected.Question
			question, err := protoapi.ObservationQuestionFromProto(detail.Question)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			var identity runtimeids.SessionIdentity
			switch {
			case question.Ask != nil:
				identity = runtimeids.SessionIdentity{ID: question.Ask.SessionID, ShortID: question.Ask.ShortID}
			case question.Approval != nil:
				identity = runtimeids.SessionIdentity{ID: question.Approval.SessionID, ShortID: question.Approval.ShortID}
			default:
				fmt.Fprintln(stderr, "question outcome has no question payload")
				return 1
			}
			displayID := identity.String()
			hintArgs := []string{"--task", response.TaskShortId}
			if questionCount > 1 {
				hintArgs = []string{"--session", displayID}
			}
			if strings.TrimSpace(projectRef) != "" && projectRef != "." && questionCount == 1 {
				hintArgs = append(hintArgs, "--project", projectRef)
			}
			writeTaskOutcomeDiscriminator(stdout, &displayID, detail.ScriptPath, detail.NodeKey)
			writeObservedQuestionForWatch(stdout, question, hintArgs, filtersEnabled, "")
		case *taskpb.ObserveOutcome_ExecutionError:
			if err := writeTaskObservationFailure(stdout, selected.ExecutionError); err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			exitCode = 1
		case *taskpb.ObserveOutcome_Interrupted:
			if err := writeTaskObservationFailure(stdout, selected.Interrupted); err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			if exitCode == 0 {
				exitCode = 130
			}
		case *taskpb.ObserveOutcome_WorkflowTransitionApproval:
			snapshot := selected.WorkflowTransitionApproval.GetApprovalSnapshot()
			if snapshot == nil {
				fmt.Fprintln(stderr, "invalid task observation response: missing workflow transition approval snapshot")
				return 1
			}
			writeTaskWorkflowTransitionApproval(stdout, snapshot)
		default:
			fmt.Fprintln(stderr, "invalid task observation response: missing outcome")
			return 1
		}
	}
	return exitCode
}

func writeTaskWorkflowTransitionApproval(stdout io.Writer, snapshot *taskpb.ApprovalSnapshot) {
	source := workflowNodeOutputLabel(snapshot.SourceNodeDisplayName, snapshot.SourceNodeKey)
	if snapshot.ChoiceAvailability == taskpb.ApprovalChoiceAvailability_APPROVAL_CHOICE_AVAILABILITY_UNAVAILABLE {
		fmt.Fprintf(stdout, "Transition %s [choice unavailable]:\n", source)
	} else {
		targets := make([]string, 0, len(snapshot.Targets))
		for _, target := range snapshot.Targets {
			targets = append(targets, workflowNodeOutputLabel(target.DisplayName, target.Key))
		}
		fmt.Fprintf(stdout, "Transition %s -> %s:\n", source, strings.Join(targets, ", "))
	}
	fmt.Fprintln(stdout, "Outputs:")
	for index, output := range snapshot.OutputValues {
		if index > 0 {
			fmt.Fprintln(stdout, "---")
		}
		fmt.Fprintf(stdout, "- %s:\n", output.Name)
		fmt.Fprint(stdout, output.Value)
		if !strings.HasSuffix(output.Value, "\n") {
			fmt.Fprintln(stdout)
		}
	}
	if snapshot.Commentary != nil {
		if len(snapshot.OutputValues) > 0 {
			fmt.Fprintln(stdout, "---")
		}
		fmt.Fprintln(stdout, "- commentary:")
		fmt.Fprint(stdout, *snapshot.Commentary)
		if !strings.HasSuffix(*snapshot.Commentary, "\n") {
			fmt.Fprintln(stdout)
		}
	}
}

func workflowNodeOutputLabel(name string, key *string) string {
	if key == nil {
		return name
	}
	return fmt.Sprintf("%s (%s)", name, *key)
}

func writeTaskObservationFailure(stdout io.Writer, detail *taskpb.ObserveFailure) error {
	displayID := optionalSessionDisplayID(detail.SessionId, detail.ShortId)
	writeTaskOutcomeDiscriminator(stdout, displayID, detail.ScriptPath, detail.NodeKey)
	fmt.Fprintln(stdout, detail.Failure.Reason)
	if detail.Failure.Diagnostic != nil {
		fmt.Fprintln(stdout, *detail.Failure.Diagnostic)
	}
	return nil
}

func writeTaskOutcomeDiscriminator(stdout io.Writer, sessionID, scriptPath, nodeKey *string) {
	if sessionID != nil {
		fmt.Fprintf(stdout, "Session %s", *sessionID)
	} else if scriptPath != nil {
		fmt.Fprintf(stdout, "Script %s", *scriptPath)
	} else {
		return
	}
	if nodeKey != nil {
		fmt.Fprintf(stdout, " (Node %s)", *nodeKey)
	}
	fmt.Fprintln(stdout, ":")
}
