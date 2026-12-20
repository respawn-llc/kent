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
			"Print pending questions and access requests as soon as they appear.",
			"Otherwise, wait until the task finishes, fails, or is interrupted.",
			"Ignored prompts stay pending. Watch skips workflow transition approvals.",
			"",
			"Example: "+config.Command+" task watch KENT-123 --ignore-approvals",
			"",
			"To select an option for a prompt reported by --json:",
			"  "+config.Command+" question answer --session <answer_target.session_id> --question-id <question_id> --option <number>",
			"If watch only reports prompts, it exits 0.",
			"To skip all prompts, use "+config.Command+" task wait. See "+config.Command+" task wait --help for exit codes.",
		)
	}
	return leafCommandUsage(
		config.Command+" task wait [--project <project>] [--json] <task>",
		"Wait until the task finishes, fails, or is interrupted.",
		"This command ignores questions and access requests.",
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
	fs := newCommandFlagSet(config.Command+" task "+modeName, &diagnostics, taskObservationUsage(mode))
	project := fs.String("project", ".", "Project key, UUID, or path")
	jsonOut := fs.Bool("json", false, "print the outcome as JSON")
	filters := &observationPromptFilters{}
	if mode == taskpb.ObservationMode_OBSERVATION_MODE_WATCH {
		filters = registerObservationPromptFilterFlags(fs)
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
		return taskObservationJSON(ctx, stdout, mode, *project, positionals[0], excludedPromptKinds)
	}
	return runWorkflowCommandSession(stderr, func(cfg config.Connection, remote *client.Remote) int {
		detail, response, err := observeWorkflowTask(ctx, cfg, remote, *project, positionals[0], mode, excludedPromptKinds)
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
	detail, response, err := observeWorkflowTask(ctx, cfg, remote, projectRef, ref, mode, excludedPromptKinds)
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
	excludedPromptKinds []promptpb.ObservationPromptKind,
) (*taskpb.TaskDetail, *taskpb.ObserveSuccess, error) {
	detail, err := resolveWorkflowTask(ctx, cfg, remote, remote, projectRef, ref)
	if err != nil {
		return nil, nil, err
	}
	response, err := remote.ObserveWorkflowTask(ctx, &taskpb.ObserveRequest{
		TaskId: detail.Summary.Id, ProjectId: detail.Summary.ProjectId, Mode: mode,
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
		default:
			fmt.Fprintln(stderr, "invalid task observation response: missing outcome")
			return 1
		}
	}
	return exitCode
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
