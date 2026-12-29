package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"testing"

	checkpoint "core/internal/testharness/pty/analyzer"
	"core/internal/testharness/pty/appfixture"
	"core/internal/testharness/requestfixture"
	"core/server/sessionstore"
	serverstartup "core/server/startup"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

type ptyCheckpointTerminalFile struct {
	*os.File
	writer              *checkpoint.Writer
	failWorkingReport   bool
	failedWorkingReport atomic.Bool
}

func newPTYCheckpointTerminalFile(file *os.File) *ptyCheckpointTerminalFile {
	return &ptyCheckpointTerminalFile{
		File:   file,
		writer: checkpoint.NewWriter(file),
	}
}

func (file *ptyCheckpointTerminalFile) Write(payload []byte) (int, error) {
	if file.failWorkingReport && bytes.Equal(payload, []byte("\x1b]7501;state=working:app=kent\x1b\\")) &&
		file.failedWorkingReport.CompareAndSwap(false, true) {
		return 0, errors.New("fixture terminal write failure")
	}
	return file.writer.Write(payload)
}

func runPTYFixtureProcess(t *testing.T, ctx context.Context, processConfig appfixture.ProcessConfig) (runErr error) {
	t.Helper()
	if err := processConfig.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(processConfig.WorkspaceRoot, 0o755); err != nil {
		return fmt.Errorf("create fixture workspace: %w", err)
	}
	terminal := newPTYCheckpointTerminalFile(os.Stdout)
	if err := terminal.writer.QueueBeforeNextWrite(checkpoint.KindScenarioStart, nil); err != nil {
		return fmt.Errorf("queue scenario-start checkpoint: %w", err)
	}
	scenarioState, runtime, err := newCheckpointPTYFixtureRuntime(processConfig.ScriptPath, terminal)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, runtime.Close()) }()
	baseURL := runtime.OpenAIBaseURL()
	if err := appfixture.WriteConfigWithOptions(ctx, processConfig.PersistenceRoot, appfixture.ConfigOptions{OpenAIBaseURL: &baseURL}); err != nil {
		return err
	}
	defer func() {
		runErr = errors.Join(runErr, appfixture.WriteObservation(
			processConfig.ObservationPath,
			runtime.Observation(runErr),
		))
	}()

	fixture := startConfiguredDaemonFixture(t, processConfig.WorkspaceRoot, serverStartupRequest(
		t, processConfig.WorkspaceRoot, processConfig.PersistenceRoot,
	), nil)
	sessionID, err := runtime.SeedSession(ctx, fixture.daemon.MetadataStore(), processConfig.WorkspaceRoot, session.MaterializedEventLog.BorrowTranscriptWriter)
	if err != nil {
		return err
	}
	options := Options{
		WorkspaceRoot:         processConfig.WorkspaceRoot,
		WorkspaceRootExplicit: true,
		SessionID:             sessionID,
		ConfigRoot:            processConfig.PersistenceRoot,
	}
	interactor := newInteractiveAuthInteractor()
	server, err := startSessionServer(ctx, options, interactor, true)
	if err != nil {
		return err
	}
	boundServer, err := ensureInteractiveProjectBinding(ctx, server)
	if err != nil {
		_ = server.Close()
		return err
	}
	if shouldCloseReboundServer(server, boundServer) {
		defer func() { _ = boundServer.Close() }()
	}
	server = boundServer

	planner := newSessionLaunchPlanner(server)
	parsedSessionID, err := runtimeids.ParseSessionID(sessionID)
	if err != nil {
		return err
	}
	launchRequest := sessionLaunchRequest{
		Mode:   launchModeInteractive,
		Intent: requestfixture.LaunchIntent(t, serverapi.OpenExistingSessionLaunchIntent(parsedSessionID)),
	}
	plan, err := planner.PlanSession(ctx, launchRequest)
	if err != nil {
		return err
	}
	runtimePlan, request, err := prepareSessionUIRun(ctx, server, planner, plan, "", false, "", false)
	if err != nil {
		return err
	}
	defer runtimePlan.Close()
	var statusFeed *programStatusFeedPTY
	scenario := os.Getenv(programStatusFeedPTYEnv)
	if scenario != "" {
		statusFeed, err = configureProgramStatusFeedPTY(ctx, request.wiring, scenario)
		if err != nil {
			return err
		}
	}
	terminal.failWorkingReport = scenario == programStatusFatalAfterWriteFailure
	composition, err := composeUIProgram(request, terminal)
	if err != nil {
		return err
	}
	wrapped := newPTYCheckpointModel(composition.model, terminal.writer, scenarioState)
	wrapped.programStatusFeed = statusFeed
	if statusFeed != nil && statusFeed.dormant && statusFeed.blankDetail {
		composition.model.startupCmds = append(composition.model.startupCmds,
			composition.model.activateSurface(uiSurfaceTranscriptDetail))
	}
	finalModel, err := runUIProgram(composition, wrapped)
	if err != nil {
		return err
	}
	final, ok := finalModel.(*ptyCheckpointModel)
	if !ok {
		return fmt.Errorf("PTY fixture final model has unexpected type %T", finalModel)
	}
	if terminal.failWorkingReport && !terminal.failedWorkingReport.Load() {
		return errors.New("fixture did not fail the ordinary Program Status write")
	}
	if programStatusFatalScenario(scenario) {
		if err := terminal.writer.Emit(checkpoint.KindScenarioComplete, nil); err != nil {
			return err
		}
		var diagnostic bytes.Buffer
		if err := writeForcedLocalExitStatus(&diagnostic, final.inner); err != nil {
			return err
		}
		return os.WriteFile(os.Getenv(programStatusFatalDiagnosticPathEnv), diagnostic.Bytes(), 0o600)
	}
	return writeForcedLocalExitStatus(composition.output, final.inner)
}

func serverStartupRequest(t *testing.T, workspaceRoot, persistenceRoot string) serverstartup.Request {
	t.Setenv(config.PersistenceRootEnvName, persistenceRoot)
	return serverstartup.Request{
		WorkspaceRoot:         workspaceRoot,
		WorkspaceRootExplicit: true,
		LoadOptions:           config.LoadOptions{ConfigRoot: persistenceRoot},
	}
}
