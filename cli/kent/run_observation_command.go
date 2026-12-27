package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"core/cli/app"
	"core/prompts"
	"core/shared/client"
	"core/shared/config"
	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

func runLiveWaitSubcommand(args []string) int {
	var diagnostics bytes.Buffer
	fs := newCommandFlagSet(config.Command+" run wait", &diagnostics, leafCommandUsage(
		config.Command+" run wait [--output-mode <mode>] [--persistence-root <root>] [--force] <session-id>",
		"Wait for the active run to finish and print its final answer.",
		"This command ignores questions and access requests.",
		"To handle them yourself, use "+config.Command+" run watch.",
		"",
		"Example: "+config.Command+" run wait --output-mode=json 42",
		"",
		"Exit codes: 0 for success, 1 for failure, 2 for invalid arguments, 130 for interruption.",
		"No final answer: exit 1 by default, or 0 with --output-mode=json and no result field.",
	))
	persistenceRoot := fs.String("persistence-root", "", persistenceRootFlagUsage)
	outputModeRaw := fs.String("output-mode", string(runOutputModeFinalText), "result format: final-text|json")
	force := registerRunObservationForce(fs)
	outputMode, ok, code := parseObservationFlags(fs, args, outputModeRaw, &diagnostics)
	if !ok {
		return code
	}
	remaining := fs.Args()
	if len(remaining) != 1 {
		return runObservationUsage(outputMode, "usage: kent run wait <session-id>")
	}
	sessionID, err := parseCLILiveSessionID(remaining[0])
	if err != nil {
		return runObservationUsage(outputMode, err.Error())
	}
	if err := publishPersistenceRootEnv(*persistenceRoot); err != nil {
		return runObservationUsage(outputMode, err.Error())
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	opts := runObservationOptions(*persistenceRoot, *force)
	var result *runtimepb.LiveWaitSuccess
	var runErr error
	var closeFn func() error
	if outputMode == runOutputModeJSON {
		observed := app.RunLiveWaitWithCleanup(ctx, opts, sessionID)
		result, runErr, closeFn = observed.Result, observed.Error, observed.Close
	} else {
		result, runErr = runLiveWaitApp(ctx, opts, sessionID)
	}
	continueRoot := continueCommandPersistenceRoot(*persistenceRoot)
	continueHint := buildRunContinueHint(liveErrorSelector(sessionID, runErr), continueRoot)
	if runErr != nil {
		if code, denied := emitLiveSelfTargetUsage(outputMode, "kent run wait "+strings.Join(args, " "), runErr, closeFn); denied {
			return code
		}
		if outputMode == runOutputModeJSON {
			return emitRunWaitJSON(os.Stdout, sessionID.String(), result, runErr, ctx, closeFn)
		}
		writeRunObservationError(runErr)
		if continueHint != "" {
			fmt.Fprintln(os.Stderr)
			fmt.Fprintln(os.Stderr, continueHint)
		}
		if runErrorCode(runErr) == "interrupted" {
			return 130
		}
		return 1
	}
	if outputMode == runOutputModeJSON {
		return emitRunWaitJSON(os.Stdout, sessionID.String(), result, nil, ctx, closeFn)
	}
	identity := protoapi.SessionIdentityFromProto(result.SessionId, result.ShortId)
	continueHint = buildRunContinueHint(identity.String(), continueRoot)
	emitRunFinalText(os.Stdout, nil, result.GetAssistantFinalAnswer().GetResult(), continueHint)
	return 0
}

func runLiveWatchSubcommand(args []string) int {
	return runLiveWatchSubcommandWithCleanup(args, app.RunLiveWatchWithCleanup)
}

type liveWatchCleanupRunner func(
	context.Context,
	app.Options,
	runtimeids.SessionSelector,
	[]promptpb.ObservationPromptKind,
) app.RunLiveWatchResult

func runLiveWatchSubcommandWithCleanup(args []string, runWithCleanup liveWatchCleanupRunner) int {
	var diagnostics bytes.Buffer
	fs := newCommandFlagSet(config.Command+" run watch", &diagnostics, leafCommandUsage(
		config.Command+" run watch [--output-mode <mode>] [--persistence-root <root>] [--ignore-questions] [--ignore-approvals] [--force] <session-id>",
		"Wait for a question, an access request, or the end of the run.",
		"Print the first matching prompt and exit 0, even if it was already pending.",
		"Ignored prompts stay pending. To skip all prompts, use "+config.Command+" run wait.",
		"",
		"Example: "+config.Command+" run watch --ignore-questions 42",
		"",
		"To select an option for the prompt reported by --output-mode=json:",
		"  "+config.Command+" question answer --session <answer_target.session_id> --question-id <question_id> --option <number>",
		"If the session is idle and no prompt matches, watch exits 1.",
		"The JSON error code is prompts_excluded if the filters hid every pending prompt.",
		"See "+config.Command+" run wait --help for run results and exit codes.",
	))
	persistenceRoot := fs.String("persistence-root", "", persistenceRootFlagUsage)
	outputModeRaw := fs.String("output-mode", string(runOutputModeFinalText), "result format: final-text|json")
	force := registerRunObservationForce(fs)
	filters := registerObservationPromptFilterFlags(fs)
	outputMode, ok, code := parseObservationFlags(fs, args, outputModeRaw, &diagnostics)
	if !ok {
		return code
	}
	if len(fs.Args()) != 1 {
		return runObservationUsage(outputMode, "usage: kent run watch <session-id>")
	}
	sessionID, err := parseCLILiveSessionID(fs.Args()[0])
	if err != nil {
		return runObservationUsage(outputMode, err.Error())
	}
	if err := publishPersistenceRootEnv(*persistenceRoot); err != nil {
		return runObservationUsage(outputMode, err.Error())
	}
	excludedPromptKinds := filters.excludedKinds()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	result := runWithCleanup(ctx, runObservationOptions(*persistenceRoot, *force), sessionID, excludedPromptKinds)
	response := result.Response
	if result.Error != nil {
		if code, denied := emitLiveSelfTargetUsage(outputMode, "kent run watch "+strings.Join(args, " "), result.Error, result.Close); denied {
			return code
		}
		if outputMode == runOutputModeJSON {
			return emitObservationError(os.Stdout, observationOperationRunWatch, observationSessionErrorTarget(sessionID.String(), result.Error), ctx, result.Error, nil, result.Close)
		}
		if result.Close != nil {
			_ = result.Close()
		}
		writeRunObservationError(result.Error)
		if errors.Is(result.Error, context.Canceled) {
			return 130
		}
		return 1
	}
	if outputMode == runOutputModeJSON {
		envelope, exitCode, projectionErr := projectRunWatchJSON(response)
		if projectionErr != nil {
			return emitObservationError(os.Stdout, observationOperationRunWatch, observationSessionErrorTarget(sessionID.String(), projectionErr), ctx, &client.InvalidResponseError{
				Operation: "runtime live watch", Cause: projectionErr,
			}, nil, result.Close)
		}
		return emitObservationJSONWithCleanup(os.Stdout, envelope, exitCode, nil, result.Close)
	}
	if result.Close != nil {
		_ = result.Close()
	}
	identity := protoapi.SessionIdentityFromProto(response.SessionId, response.ShortId)
	continueRoot := continueCommandPersistenceRoot(*persistenceRoot)
	return writeRunWatchResponse(
		os.Stdout,
		os.Stderr,
		response,
		buildRunContinueHint(identity.String(), continueRoot),
		len(excludedPromptKinds) > 0,
		continueRoot,
	)
}

const runObservationDeadlockMessage = "Observing this Run would create a possible deadlock. Use --force to wait anyway."

func registerRunObservationForce(fs *flag.FlagSet) *bool {
	return fs.Bool("force", false, "wait even if Kent detects a possible deadlock")
}

func runObservationOptions(persistenceRoot string, force bool) app.Options {
	if force {
		fmt.Fprintln(os.Stderr, "Warning: --force allows this Run observation even if Kent detects a possible deadlock.")
	}
	return app.Options{ConfigRoot: strings.TrimSpace(persistenceRoot), ForceRunObservation: force}
}

func writeRunObservationError(err error) {
	if deadlock := serverapi.ResourceDeadlockDetails(err); deadlock != nil {
		fmt.Fprintln(os.Stderr, runObservationDeadlockMessage)
		writeResourceCycle(os.Stderr, deadlock.Cycle)
		return
	}
	fmt.Fprintln(os.Stderr, runErrorMessage(err))
}

func emitLiveSelfTargetUsage(mode runOutputMode, command string, err error, closeFn func() error) (int, bool) {
	var denied *serverapi.SessionSelfTargetError
	if !errors.As(err, &denied) {
		return 0, false
	}
	message := prompts.RenderLiveControlSelfTargetDeniedPrompt(command)
	if mode == runOutputModeJSON {
		return emitObservationJSONWithCleanup(
			os.Stdout,
			observationJSONEnvelope{
				Status: "error",
				Error:  &observationJSONError{Code: "usage", Message: message},
			},
			2,
			nil,
			closeFn,
		), true
	}
	if closeFn != nil {
		if closeErr := closeFn(); closeErr != nil {
			message += "\n" + closeErr.Error()
		}
	}
	return runObservationUsage(mode, message), true
}

func runObservationUsage(mode runOutputMode, message string) int {
	if mode == runOutputModeJSON {
		return writeObservationUsage(os.Stdout, message)
	}
	emitRunUsageError(mode, message)
	return 2
}

func parseObservationFlags(fs *flag.FlagSet, args []string, raw *string, diagnostics *bytes.Buffer) (runOutputMode, bool, int) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = os.Stderr.Write(diagnostics.Bytes())
			return "", false, 0
		}
		mode, modeErr := parseRunOutputMode(*raw)
		if modeErr == nil && mode == runOutputModeJSON {
			return "", false, writeObservationUsage(os.Stdout, err.Error())
		}
		_, _ = os.Stderr.Write(diagnostics.Bytes())
		return "", false, 2
	}
	mode, err := parseRunOutputMode(*raw)
	if err != nil {
		emitRunUsageError(runOutputModeFinalText, err.Error())
		return "", false, 2
	}
	return mode, true, 0
}
