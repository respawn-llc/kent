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
		config.Command+" run wait [--output-mode <mode>] [--persistence-root <root>] <session-id>",
		"Wait for the current Run's terminal outcome; pending prompts are ignored.",
		"Returns a Final answer, no-final result, Execution error, or Interrupted outcome.",
		"Human prints final text or failure details; --output-mode json writes the observation envelope. No-final exits 1 in human mode and is successful in JSON without result text.",
		"Exit 0 for a Final answer or JSON no-final; 1 for failure or human no-final, 130 for interruption, and 2 for usage.",
		"Example: "+config.Command+" run wait <session-id>",
		"To observe and handle prompts, use "+config.Command+" run watch.",
	))
	persistenceRoot := fs.String("persistence-root", "", persistenceRootFlagUsage)
	outputModeRaw := fs.String("output-mode", string(runOutputModeFinalText), "result format: final-text|json")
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
	var result *runtimepb.LiveWaitSuccess
	var runErr error
	var closeFn func() error
	if outputMode == runOutputModeJSON {
		observed := app.RunLiveWaitWithCleanup(ctx, app.Options{ConfigRoot: strings.TrimSpace(*persistenceRoot)}, sessionID)
		result, runErr, closeFn = observed.Result, observed.Error, observed.Close
	} else {
		result, runErr = runLiveWaitApp(ctx, app.Options{ConfigRoot: strings.TrimSpace(*persistenceRoot)}, sessionID)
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
		fmt.Fprintln(os.Stderr, runErrorMessage(runErr))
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
		config.Command+" run watch [--output-mode <mode>] [--persistence-root <root>] [--ignore-questions] [--ignore-approvals] <session-id>",
		"Observe one active Run outcome or an eligible pending prompt.",
		"Returns one eligible prompt immediately (exit 0) or the active Run's terminal outcome.",
		"Excluded prompts stay pending; filtered human output points to Session review.",
		"JSON uses the same observation envelope; see run wait for terminal output and exit rules.",
		"Without an active Run, only excluded prompts produce prompts_excluded; an empty idle Session produces no_active_execution.",
		"Example: "+config.Command+" run watch <session-id>",
		"To wait through prompts for the Run result, use "+config.Command+" run wait.",
	))
	persistenceRoot := fs.String("persistence-root", "", persistenceRootFlagUsage)
	outputModeRaw := fs.String("output-mode", string(runOutputModeFinalText), "result format: final-text|json")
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
	result := runWithCleanup(ctx, app.Options{ConfigRoot: strings.TrimSpace(*persistenceRoot)}, sessionID, excludedPromptKinds)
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
		fmt.Fprintln(os.Stderr, runErrorMessage(result.Error))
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

func emitLiveSelfTargetUsage(mode runOutputMode, command string, err error, closeFn func() error) (int, bool) {
	var denied *serverapi.SessionSelfTargetError
	if !errors.As(err, &denied) {
		return 0, false
	}
	message := prompts.RenderLiveControlSelfTargetDeniedPrompt(command)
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
