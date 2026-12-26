//go:build integration && !windows

package pty_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"core/internal/testharness/pty"
	"core/internal/testharness/pty/analyzer"
	"core/internal/testharness/pty/blackbox"
	"core/internal/testharness/pty/driver"
	"core/internal/testharness/pty/programstatus"
	"core/shared/client"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	"core/shared/serverapi"

	"github.com/google/uuid"
)

const (
	smokeEventWait   = 15 * time.Second
	smokeCleanupWait = 5 * time.Second
)

func TestProductionKentBinaryPTYNewChatProgramStatus(t *testing.T) {
	binary, err := filepath.Abs("../../../.generated/test-binaries/kent")
	if err != nil {
		t.Fatal(err)
	}
	probe := uuid.NewString()
	failureProbe, stopProbe := uuid.NewString(), uuid.NewString()
	output := "<!--" + strings.Repeat("hidden", 1200) + "-->\n\nFirst answer\n\n" + strings.Repeat("𐍈", 130)
	release := make(chan struct{})
	failed := make(chan struct{})
	badRequest := http.StatusBadRequest
	environment := newMemorySmokeEnvironment(t, []blackbox.RequiredOperation{{
		ID: uuid.New(), Route: blackbox.RouteResponses, Probe: &probe,
		Outcome: blackbox.OutcomeStream, Output: &output, SessionCacheKey: true,
		ResponsePhase: blackbox.NewResponsePhase(blackbox.ResponsePhaseFinal), Release: release,
	}, {
		ID: uuid.New(), Route: blackbox.RouteResponses, Probe: &failureProbe,
		Outcome: blackbox.OutcomeProviderFailure, FailureHTTPStatus: &badRequest, Release: failed,
	}, {
		ID: uuid.New(), Route: blackbox.RouteResponses, Probe: &stopProbe, Outcome: blackbox.OutcomeHoldSSE,
	}})
	var session *driver.Session
	t.Cleanup(func() { cleanupPTYSmoke(t, session, environment) })
	if err := environment.WaitReady(); err != nil {
		t.Fatal(err)
	}
	if err := environment.BindProject(); err != nil {
		t.Fatal(err)
	}
	clientEnvironment, err := environment.ClientEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	openTerminal := func(size pty.Dimensions, args ...string) *driver.Session {
		t.Helper()
		session, err := driver.StartSession(driver.SessionSpec{
			Path: binary, Args: append([]string{"--force-interactive", "--persistence-root", environment.Root}, args...),
			Dir: environment.Workspace, Env: append(clientEnvironment, "TERM_PROGRAM=ghostty"), Dimensions: size,
		})
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	session = openTerminal(pty.MustDimensions(3, 120))
	decoder := programstatus.Decoder{Distinct: true}
	smallCtx, stopSmall := context.WithTimeout(t.Context(), smokeEventWait)
	defer stopSmall()
smallFrame:
	for {
		select {
		case event, ok := <-session.Events():
			if !ok || event.Err != nil {
				t.Fatalf("undersized terminal exited: %+v", event)
			}
			decoder.Feed(event.TerminalBytes)
			if decoder.Err != nil || len(decoder.Reports) != 0 {
				t.Fatalf("undersized terminal reported status: %+v, %v", decoder.Reports, decoder.Err)
			}
			if event.Analysis != nil {
				for _, change := range event.Analysis.PrivateModeChanges {
					// The Session TUI, unlike the startup picker, enables focus reporting.
					if change.Mode == 1004 && change.Enabled {
						break smallFrame
					}
				}
			}
		case <-smallCtx.Done():
			t.Fatal("undersized terminal did not enter the Session TUI")
		}
	}
	size := pty.MustDimensions(40, 120)
	resizeID := uuid.New()
	if err := session.Enqueue(driver.SessionCommand{ID: resizeID, Kind: driver.SessionCommandResize, Dimensions: &size}); err != nil {
		t.Fatal(err)
	}
resizing:
	for {
		select {
		case event, ok := <-session.Events():
			if !ok || event.Err != nil {
				t.Fatalf("enlarging terminal: %+v", event)
			}
			decoder.Feed(event.TerminalBytes)
			if decoder.Err != nil || len(decoder.Reports) != 0 {
				t.Fatalf("terminal reported status before enlargement: %+v, %v", decoder.Reports, decoder.Err)
			}
			if event.Kind == driver.SessionEventCommandCompleted && event.CommandID == resizeID {
				break resizing
			}
		case <-smallCtx.Done():
			t.Fatal("terminal resize did not complete")
		}
	}
	waitProgramStatusReports(t, session, environment, &decoder, 1)
	if want := (programstatus.Report{State: "idle", App: "kent"}); len(decoder.Reports) != 1 || decoder.Reports[0] != want {
		t.Fatalf("initial reports = %+v, want one %+v", decoder.Reports, want)
	}
	if decoder.ReportRedrawCounts[0] == 0 {
		t.Fatalf("first idle did not follow its semantic prompt marker: %+v", decoder.Redraws)
	}
	ctx, cancel := context.WithTimeout(t.Context(), smokeEventWait)
	defer cancel()
	rpcURL := "ws://" + net.JoinHostPort(environment.Host, strconv.Itoa(environment.Port)) + "/rpc"
	remote, err := client.DialRemote(ctx, client.WebSocketTarget(rpcURL))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remote.Close() }()
	binding, err := remote.PlanWorkspaceBinding(ctx, &projectpb.PlanWorkspaceBindingRequest{
		Path: environment.Workspace, Mode: projectpb.WorkspaceBindingPlanMode_WORKSPACE_BINDING_PLAN_MODE_INTERACTIVE,
	})
	if err != nil {
		t.Fatal(err)
	}
	pageRequest := &projectpb.SessionPageRequest{
		ProjectId: binding.Binding.ProjectId, Category: projectpb.SessionCategory_SESSION_CATEGORY_MAIN,
	}
	page, err := remote.ListSessionPage(ctx, pageRequest)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Sessions) != 0 {
		t.Fatalf("ready New Chat created %d Sessions without input", len(page.Sessions))
	}
	submit := func(text string) {
		t.Helper()
		if err := session.Enqueue(driver.SessionCommand{
			ID: uuid.New(), Kind: driver.SessionCommandWrite, Bytes: []byte(text + "\r"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	submit(probe)
	waitProgramStatusReports(t, session, environment, &decoder, 2)
	if want := (programstatus.Report{State: "working", App: "kent"}); len(decoder.Reports) != 2 || decoder.Reports[1] != want {
		t.Fatalf("reports while first turn is held = %+v, want idle then %+v", decoder.Reports, want)
	}
	page, err = remote.ListSessionPage(ctx, pageRequest)
	if err != nil || len(page.GetSessions()) != 1 {
		t.Fatalf("live turn did not belong to one created Session: %v %v", page, err)
	}
	close(release)
	waitProgramStatusReports(t, session, environment, &decoder, 3)
	if len(decoder.Reports) != 3 || decoder.Reports[2].State != "done" || decoder.Reports[2].App != "kent" ||
		decoder.Reports[2].Kind != "" || decoder.Reports[2].Message == nil ||
		!strings.HasPrefix(*decoder.Reports[2].Message, "First answer ") ||
		!strings.ContainsRune(*decoder.Reports[2].Message, '𐍈') {
		t.Fatalf("live completion reports = %+v", decoder.Reports)
	}
	submit(failureProbe)
	waitProgramStatusReports(t, session, environment, &decoder, 4)
	close(failed)
	waitProgramStatusReports(t, session, environment, &decoder, 5)
	if decoder.Reports[3].State != "working" || decoder.Reports[4] != (programstatus.Report{State: "error", App: "kent"}) {
		t.Fatalf("provider failure reports = %+v", decoder.Reports)
	}
	submit(stopProbe)
	waitProgramStatusReports(t, session, environment, &decoder, 6)
	if decoder.Reports[5] != (programstatus.Report{State: "working", App: "kent"}) {
		t.Fatalf("new turn did not replace failed result: %+v", decoder.Reports)
	}
	scoped, err := client.DialRemoteForProjectWorkspace(ctx, client.WebSocketTarget(rpcURL), binding.Binding.ProjectId, environment.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = scoped.Close() }()
	if err := waitForHeldModelRequest(ctx, environment); err != nil {
		t.Fatal(err)
	}
	if err := session.ForceKill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-session.Done():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	session = openTerminal(size, "--session", page.Sessions[0].SessionId)
	decoder = programstatus.Decoder{Distinct: true}
	waitProgramStatusReports(t, session, environment, &decoder, 1)
	if decoder.Reports[0] != (programstatus.Report{State: "working", App: "kent"}) {
		t.Fatalf("reopening the active Session reported %+v", decoder.Reports)
	}
	stopped, err := scoped.LiveStop(ctx, &runtimepb.LiveStopRequest{
		SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: page.Sessions[0].SessionId}},
	})
	if err != nil || stopped.GetStatus() != runtimepb.LiveStopStatus_RUNTIME_LIVE_STOP_STATUS_STOPPED {
		t.Fatalf("stop active turn: %v, %v", stopped, err)
	}
	waitProgramStatusReports(t, session, environment, &decoder, 2)
	if decoder.Reports[1] != (programstatus.Report{State: "idle", App: "kent"}) {
		t.Fatalf("ordinary stop reports = %+v", decoder.Reports)
	}
	if err := session.Enqueue(driver.SessionCommand{ID: uuid.New(), Kind: driver.SessionCommandWrite, Bytes: []byte("/exit\r")}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-session.Done():
		capture, err := session.Capture()
		if err != nil || capture.ProcessExit == nil || capture.ProcessExit.Code != 0 {
			t.Fatalf("reopened Session did not quit normally: %+v, %v", capture.ProcessExit, err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func waitForHeldModelRequest(ctx context.Context, environment *memorySmokeEnvironment) error {
	for {
		snapshot := environment.Stub.Snapshot()
		if snapshot.Failure != nil {
			return snapshot.Failure
		}
		if snapshot.RequiredIndex == snapshot.RequiredTotal && snapshot.ActiveRequests > 0 {
			return nil
		}
		select {
		case <-environment.Stub.Events():
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
func waitProgramStatusReports(t *testing.T, session *driver.Session, environment *memorySmokeEnvironment, decoder *programstatus.Decoder, count int) {
	t.Helper()
	deadline := time.NewTimer(smokeEventWait)
	defer deadline.Stop()
	for len(decoder.Reports) < count {
		select {
		case event, ok := <-session.Events():
			if !ok || event.Err != nil || event.ProcessExit != nil {
				t.Fatalf("PTY ended before reporting status: %+v; %s", event, smokeDiagnostics(session, environment))
			}
			decoder.Feed(event.TerminalBytes)
			if decoder.Err != nil {
				t.Fatal(decoder.Err)
			}
		case <-deadline.C:
			t.Fatalf("wanted %d Program Status reports; got %+v; %s", count, decoder.Reports, smokeDiagnostics(session, environment))
		}
	}
}
func TestProductionKentBinaryPTYSmoke(t *testing.T) {
	runProductionSessionSmoke(t, false)
}

func TestProductionKentBinaryPTYProgramStatusOutputGating(t *testing.T) {
	runProductionSessionSmoke(t, true)
}

func runProductionSessionSmoke(t *testing.T, checkOutputGating bool) {
	t.Helper()
	binary, err := filepath.Abs("../../../.generated/test-binaries/kent")
	if err != nil {
		t.Fatalf("locate worktree Kent binary: %v", err)
	}
	probe := uuid.New().String()
	output := "ok"
	environment := newMemorySmokeEnvironment(t, []blackbox.RequiredOperation{{
		ID:              uuid.New(),
		Route:           blackbox.RouteResponses,
		Probe:           &probe,
		Outcome:         blackbox.OutcomeStream,
		Output:          &output,
		ResponsePhase:   blackbox.NewResponsePhase(blackbox.ResponsePhaseFinal),
		SessionCacheKey: true,
	}})
	var session *driver.Session
	t.Cleanup(func() {
		cleanupPTYSmoke(t, session, environment)
	})
	if err := environment.WaitReady(); err != nil {
		t.Fatalf("wait for isolated server readiness: %v; %s", err, smokeDiagnostics(session, environment))
	}
	if err := environment.BindProject(); err != nil {
		t.Fatalf("bind isolated server workspace: %v; %s", err, smokeDiagnostics(session, environment))
	}
	// The editable New composer is visible before creation actions are ready.
	// This smoke exercises model submission from an ordinary dormant Session.
	sessionID := prepareSmokeSession(t, environment)
	clientEnvironment, err := environment.ClientEnvironment()
	if err != nil {
		t.Fatalf("build isolated client environment: %v; %s", err, smokeDiagnostics(session, environment))
	}
	spec := driver.SessionSpec{
		Path:       binary,
		Args:       []string{"--force-interactive", "--persistence-root", environment.Root, "--session", sessionID},
		Dir:        environment.Workspace,
		Env:        clientEnvironment,
		Dimensions: pty.MustDimensions(40, 120),
	}
	redirected := filepath.Join(t.TempDir(), "redirected-stdout")
	if checkOutputGating {
		// Kent writes the capture directly. Tail relays it to the PTY readiness observer.
		spec.Args = append([]string{"-c", `output=$1; shift; : > "$output"; tail -n +1 -f "$output" & exec "$@" >> "$output"`, "kent-redirect", redirected, binary}, spec.Args...)
		spec.Path = "/bin/bash"
	}
	session, err = driver.StartSession(spec)
	if err != nil {
		t.Fatalf("start production Kent PTY: %v; %s", err, smokeDiagnostics(session, environment))
	}

	ready := promptReady
	if checkOutputGating {
		ready = func(analysis analyzer.Analysis) bool {
			for _, change := range analysis.PrivateModeChanges {
				if change.Enabled && change.Mode == 1004 {
					return true
				}
			}
			return false
		}
	}
	processExit, err := runModelBoundarySmoke(session, environment, probe, ready)
	if err != nil {
		t.Fatalf("run typed model-boundary smoke: %v; %s", err, smokeDiagnostics(session, environment))
	}
	select {
	case <-session.Done():
	case <-time.After(smokeEventWait):
		t.Fatalf("client PTY reactor did not stop; %s", smokeDiagnostics(session, environment))
	}

	capture, err := session.Capture()
	if err != nil {
		t.Fatalf("collect production Kent capture: %v; %s", err, smokeDiagnostics(session, environment))
	}
	if len(capture.Raw) == 0 {
		t.Fatal("expected production Kent to emit terminal bytes")
	}
	if _, err := pty.Analyze(capture); err != nil {
		t.Fatalf("analyze production Kent smoke: %v", err)
	}
	if capture.ProcessExit == nil || processExit == nil {
		t.Fatal("expected recorded process exit state")
	}
	if capture.ProcessExit.Code != 0 && !capture.ProcessExit.Signaled {
		t.Fatalf("process exit = %#v, want zero exit or signal", capture.ProcessExit)
	}
	if err := environment.Stub.Verify(); err != nil {
		t.Fatalf("verify model-boundary operation after client exit: %v; %s", err, smokeDiagnostics(session, environment))
	}
	if checkOutputGating {
		stdout, err := os.ReadFile(redirected)
		if err != nil || len(stdout) == 0 || bytes.Contains(stdout, []byte("\x1b]7501;")) {
			t.Fatalf("unexpected redirected stdout (%d bytes): %v", len(stdout), err)
		}
		assertTerminalSessionJSON(t, binary, environment, clientEnvironment, sessionID)
	}
}

func assertTerminalSessionJSON(t *testing.T, binary string, environment *memorySmokeEnvironment, env []string, id string) {
	t.Helper()
	session, err := driver.StartSession(driver.SessionSpec{
		// Disable the terminal color probe, not the PTY.
		Path: binary, Dir: environment.Workspace, Env: append(env, "CI=1"), Dimensions: pty.MustDimensions(40, 120),
		Args: []string{"questions", "list", "--session", id, "--json"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupPTYSmoke(t, session, nil) })
	ctx, cancel := context.WithTimeout(t.Context(), smokeEventWait)
	defer cancel()
	for {
		select {
		case event, ok := <-session.Events():
			if !ok {
				goto exited
			}
			if event.Err != nil {
				t.Fatal(event.Err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
exited:
	select {
	case <-session.Done():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	capture, err := session.Capture()
	if err != nil || capture.ProcessExit == nil || capture.ProcessExit.Code != 0 ||
		bytes.Contains(capture.Raw, []byte("\x1b]7501;")) || !json.Valid(capture.Raw) {
		t.Fatalf("terminal JSON output: %q, exit=%+v, err=%v", capture.Raw, capture.ProcessExit, err)
	}
}

func prepareSmokeSession(t *testing.T, environment *memorySmokeEnvironment) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), smokeEventWait)
	defer cancel()
	rpcURL := "ws://" + net.JoinHostPort(environment.Host, strconv.Itoa(environment.Port)) + "/rpc"
	remote, err := client.DialRemote(ctx, client.WebSocketTarget(rpcURL))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remote.Close() }()
	binding, err := remote.PlanWorkspaceBinding(ctx, &projectpb.PlanWorkspaceBindingRequest{
		Path: environment.Workspace, Mode: projectpb.WorkspaceBindingPlanMode_WORKSPACE_BINDING_PLAN_MODE_INTERACTIVE,
	})
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := client.DialRemoteForProjectWorkspace(ctx, client.WebSocketTarget(rpcURL), binding.Binding.ProjectId, environment.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = scoped.Close() }()
	intent, err := protoapi.SessionLaunchRequestIntentToProto(serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin()))
	if err != nil {
		t.Fatal(err)
	}
	response, err := scoped.PlanSession(ctx, &sessionlaunchpb.SessionPlanRequest{
		Mode: sessionlaunchpb.SessionLaunchMode_SESSION_LAUNCH_MODE_INTERACTIVE, Intent: intent,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response.Plan.SessionId
}

func promptReady(analysis analyzer.Analysis) bool {
	alternateScreenActive := false
	cursorVisible := false
	var after int64
	for _, change := range analysis.PrivateModeChanges {
		if change.Mode == 1049 {
			alternateScreenActive = change.Enabled
			cursorVisible = false
			after = change.ByteRange.End
			continue
		}
		if change.Mode == 25 {
			cursorVisible = change.Enabled
		}
	}
	if alternateScreenActive || !cursorVisible {
		return false
	}
	// Startup loading restores the cursor before chat has rendered. Only a
	// normal-buffer frame after that restoration can accept the smoke input.
	operations := analysis.Operations
	analysis.Operations = nil
	for _, operation := range operations {
		analysis.Operations = append(analysis.Operations, pty.OperationRecords(operation)...)
	}
	_, ready := pty.LatestReadinessBoundaryAfter(analysis, analysis.Dimensions, pty.ReadinessRendererFrame, after)
	return ready
}

type smokeStage string

const (
	smokeAwaitingPrompt      smokeStage = "prompt readiness"
	smokeAwaitingSubmit      smokeStage = "prompt submission"
	smokeAwaitingModel       smokeStage = "model operation"
	smokeAwaitingProcessExit smokeStage = "process exit"
)

func runModelBoundarySmoke(
	session *driver.Session,
	environment *memorySmokeEnvironment,
	probe string,
	ready func(analyzer.Analysis) bool,
) (*analyzer.ProcessExit, error) {
	submitID := uuid.New()
	terminateID := uuid.New()
	terminateCompleted := false
	stage := smokeAwaitingPrompt
	deadline := time.NewTimer(smokeEventWait)
	defer deadline.Stop()
	for {
		snapshot := environment.Stub.Snapshot()
		if snapshot.Failure != nil {
			return nil, fmt.Errorf("Responses stub failed during %s: %w", stage, snapshot.Failure)
		}
		if stage == smokeAwaitingModel && snapshot.RequiredConsumed() {
			if err := session.Enqueue(driver.SessionCommand{
				ID: terminateID, Kind: driver.SessionCommandTerminateProcess,
			}); err != nil {
				return nil, fmt.Errorf("enqueue client termination: %w", err)
			}
			stage = smokeAwaitingProcessExit
		}
		select {
		case event, ok := <-session.Events():
			if !ok {
				return nil, fmt.Errorf("client PTY closed during %s", stage)
			}
			if event.Kind == driver.SessionEventFailure {
				return nil, fmt.Errorf("client PTY failed during %s: %w", stage, event.Err)
			}
			if event.Kind == driver.SessionEventCommandFailed {
				return nil, fmt.Errorf("PTY command %s failed during %s: %w", event.CommandID, stage, event.Err)
			}
			if event.Kind == driver.SessionEventProcessExit {
				if stage != smokeAwaitingProcessExit || !terminateCompleted {
					return nil, fmt.Errorf("client exited during %s: %#v", stage, event.ProcessExit)
				}
				return event.ProcessExit, nil
			}
			switch stage {
			case smokeAwaitingPrompt:
				if event.Analysis != nil && ready(*event.Analysis) {
					if err := session.Enqueue(driver.SessionCommand{
						ID: submitID, Kind: driver.SessionCommandWrite, Bytes: []byte(probe + "\r"),
					}); err != nil {
						return nil, fmt.Errorf("enqueue model-boundary probe: %w", err)
					}
					stage = smokeAwaitingSubmit
				}
			case smokeAwaitingSubmit:
				if event.Kind == driver.SessionEventCommandCompleted && event.CommandID == submitID {
					stage = smokeAwaitingModel
				}
			case smokeAwaitingProcessExit:
				if event.Kind == driver.SessionEventCommandCompleted && event.CommandID == terminateID {
					terminateCompleted = true
				}
			}
		case <-session.Failure():
			if err := session.Error(); err != nil {
				return nil, fmt.Errorf("client PTY failed during %s: %w", stage, err)
			}
			return nil, fmt.Errorf("client PTY reported an unknown failure during %s", stage)
		case <-environment.Stub.Events():
		case <-environment.Server.Done():
			return nil, fmt.Errorf("isolated server exited during %s", stage)
		case <-deadline.C:
			return nil, fmt.Errorf("model-boundary smoke timed out during %s after %s", stage, smokeEventWait)
		}
	}
}

func cleanupPTYSmoke(t *testing.T, session *driver.Session, environment *memorySmokeEnvironment) {
	t.Helper()
	if session != nil {
		if err := session.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			t.Errorf("close client PTY admission: %v", err)
		}
		killAttempted := false
		select {
		case <-session.Done():
		default:
			killAttempted = true
			if err := session.ForceKill(); err != nil {
				t.Errorf("force-kill client PTY: %v", err)
			}
			select {
			case <-session.Done():
			case <-time.After(smokeCleanupWait):
				t.Errorf("client PTY did not stop within %s", smokeCleanupWait)
			}
		}
		capture, captureErr := session.Capture()
		if captureErr != nil || capture.ProcessExit == nil {
			if !killAttempted {
				if err := session.ForceKill(); err != nil {
					t.Errorf("force-kill reactor-failed client PTY: %v", err)
				}
			}
			t.Errorf("client process exit could not be confirmed: %v", captureErr)
		}
	}
	if environment != nil && environment.Server != nil {
		select {
		case <-environment.Server.Done():
		default:
			environment.Server.cancel()
			select {
			case <-environment.Server.Done():
			case <-time.After(smokeCleanupWait):
				t.Errorf("isolated server did not stop within %s", smokeCleanupWait)
			}
		}
	}
	if environment != nil && environment.Stub != nil {
		if err := environment.Stub.Stop(); err != nil {
			t.Errorf("stop Responses stub: %v", err)
		}
		select {
		case <-environment.Stub.Done():
		case <-time.After(smokeCleanupWait):
			t.Errorf("Responses stub did not stop within %s", smokeCleanupWait)
		}
	}
}

func smokeDiagnostics(session *driver.Session, environment *memorySmokeEnvironment) string {
	if environment == nil {
		return "environment=<nil>"
	}
	type captureDiagnostic struct {
		Bytes       int
		Chunks      int
		ProcessExit *analyzer.ProcessExit
	}
	var captureSummary *captureDiagnostic
	var captureErr error
	if session != nil {
		select {
		case <-session.Done():
			capture, err := session.Capture()
			if err != nil {
				captureErr = err
			} else {
				captureSummary = &captureDiagnostic{
					Bytes:       len(capture.Raw),
					Chunks:      len(capture.Chunks),
					ProcessExit: capture.ProcessExit,
				}
			}
		default:
		}
	}
	var stub *blackbox.StubSnapshot
	if environment.Stub != nil {
		snapshot := environment.Stub.Snapshot()
		stub = &snapshot
	}
	var serverErr error
	if environment.Server != nil {
		serverErr = environment.Server.Error()
	}
	return fmt.Sprintf(
		"run_root=%s stub=%#v server_error=%v capture=%#v capture_error=%v",
		environment.Root,
		stub,
		serverErr,
		captureSummary,
		captureErr,
	)
}
