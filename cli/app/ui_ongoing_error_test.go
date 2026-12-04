package app

import (
	"bytes"
	"core/cli/tui/ongoing"
	"core/shared/client"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/serverapi"
	"errors"
	"fmt"
	tea "github.com/charmbracelet/bubbletea"
	"io"
	"net"
	"reflect"
	"strings"
	"testing"
)

func TestProtocolMismatchAfterRestartKeepsTUIOpen(t *testing.T) {
	for _, debug := range []bool{false, true} {
		t.Run(fmt.Sprintf("debug=%t", debug), func(t *testing.T) {
			controller := newNoopOngoingTranscriptController(&ongoingSurfaceSpy{}, ongoingTestFrameProvider)
			m := newProjectedTestUIModel(&runtimeControlFakeClient{},
				withUIOngoingTranscriptController(controller), WithUIDebug(debug))
			mismatch := &client.ProtocolVersionMismatchError{}
			err := fmt.Errorf("handshake: %w", mismatch)
			m.setRuntimeDisconnected(true)
			m.handleOngoingTranscriptEvent(ongoingTranscriptEvent{
				Kind: ongoingTranscriptEventFailure, Err: err,
			})
			if m.Transition().Exit || m.forcedLocalExit {
				t.Fatal("protocol mismatch requested TUI exit")
			}
			if !m.runtimeDisconnectStatusVisible() {
				t.Fatal("incompatible server was marked usable")
			}
			if m.transientStatusKind != uiStatusNoticeError || m.transientStatus != err.Error() {
				t.Fatal("protocol mismatch did not surface an error notice")
			}
		})
	}
}

func TestOngoingSurfaceErrorExitsTUIInRelease(t *testing.T) {
	m := newProjectedStaticUIModel()

	cmd := m.handleOngoingSurfaceError(errors.New("terminal write failed"))

	if cmd == nil {
		t.Fatal("ongoing fatal error handler did not return quit command")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("ongoing fatal error handler command did not return quit message")
	}
	if !m.Transition().Exit {
		t.Fatal("ongoing fatal error did not request clear TUI exit")
	}
}

func TestOngoingSurfaceErrorPanicsInDebug(t *testing.T) {
	m := newProjectedStaticUIModel(WithUIDebug(true))

	defer func() {
		if recover() == nil {
			t.Fatal("expected debug panic")
		}
	}()

	_ = m.handleOngoingSurfaceError(errors.New("terminal write failed"))
}

func TestOngoingTranscriptNonTransportOpenFailureExitsTUI(t *testing.T) {
	controller := newNoopOngoingTranscriptController(&ongoingSurfaceSpy{}, ongoingTestFrameProvider)
	m := newProjectedStaticUIModel(withUIOngoingTranscriptController(controller))

	cmd := m.handleOngoingTranscriptEvent(ongoingTranscriptEvent{
		Kind: ongoingTranscriptEventFailure,
		Err:  errors.New("canonical hydration is invalid")})

	if cmd == nil {
		t.Fatal("transcript-open failure did not return quit command")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("transcript-open failure command did not return Bubble Tea quit")
	}
	if !m.Transition().Exit {
		t.Fatal("transcript-open failure did not request clear TUI exit")
	}
}

func TestOngoingTranscriptTransportOpenFailureKeepsTUIAndShowsDisconnect(t *testing.T) {
	controller := newNoopOngoingTranscriptController(&ongoingSurfaceSpy{}, ongoingTestFrameProvider)
	m := newProjectedTestUIModel(
		&runtimeControlFakeClient{},
		withUIOngoingTranscriptController(controller))
	err := &net.OpError{Err: errors.New("connection refused")}

	cmd := m.handleOngoingTranscriptEvent(ongoingTranscriptEvent{Kind: ongoingTranscriptEventFailure, Err: err})

	if cmd != nil {
		for _, msg := range collectCmdMessages(t, cmd) {
			if _, quit := msg.(tea.QuitMsg); quit {
				t.Fatal("transport failure requested TUI exit")
			}
		}
	}
	if m.Transition().Exit {
		t.Fatal("transport failure requested clear TUI exit")
	}
	if !m.runtimeDisconnectStatusVisible() {
		t.Fatal("transport failure did not show the runtime disconnect status")
	}
	if got := m.runtimeDisconnectStatusText(); got != runtimeDisconnectedStatusMessage {
		t.Fatalf("disconnect status = %q, want %q", got, runtimeDisconnectedStatusMessage)
	}
}

func TestDormantTranscriptReconnectReadsMainViewWithoutHydration(t *testing.T) {
	controller := newNoopOngoingTranscriptController(&ongoingSurfaceSpy{}, ongoingTestFrameProvider)
	m := newProjectedTestUIModel(&runtimeControlFakeClient{}, withUIOngoingTranscriptController(controller))
	connectionErr := errors.Join(serverapi.ErrStreamFailed, io.EOF)
	cmd := m.handleOngoingTranscriptEvent(ongoingTranscriptEvent{Kind: ongoingTranscriptEventFailure, Err: connectionErr})
	if !m.runtimeMainViewBusy || cmd == nil {
		t.Fatal("transport recovery must read Session state while transcript hydration waits")
	}
	token := m.runtimeMainViewToken
	retry := m.handleRuntimeMainViewRefreshed(runtimeMainViewRefreshedMsg{token: token, err: connectionErr})
	if retry == nil {
		t.Fatal("failed reconnect read did not schedule another read")
	}
	m.reduceRuntimeMessage(retry())
	if !m.runtimeMainViewBusy {
		t.Fatal("retry did not start a read")
	}
	view := m.runtimeClient().MainView()
	m.handleRuntimeMainViewRefreshed(runtimeMainViewRefreshedMsg{token: m.runtimeMainViewToken, view: view})
	if m.runtimeDisconnectStatusVisible() {
		t.Fatal("successful read must restore reachability without transcript hydration")
	}

	for _, surface := range []uiSurface{uiSurfaceOngoingTranscript, uiSurfaceAsk} {
		t.Run(string(surface), func(t *testing.T) {
			m := newSizedProjectedClosedUIModel(&runtimeControlFakeClient{}, 80, 3, WithUISessionID(detailTestSessionID),
				WithUIOngoingSurface(ongoing.NewSurface(nil)),
				withUIOngoingTranscriptController(newNoopOngoingTranscriptController(&ongoingSurfaceSpy{}, ongoingTestFrameProvider)))
			var output bytes.Buffer
			m.programStatus = &programStatusEmitter{output: newUITerminalOutput(&output)}
			_ = m.askController().acceptEvent(m.transcriptPromptEvent(testQuestionPrompt("old", "Old question?", "Yes")))
			m.activeSurface = surface
			m.refreshTurnPrompt()
			view := runtimeTupleTestView(11, &runtimepb.Activity{State: runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE})
			view.Session.SessionId = detailTestSessionID
			m = updateUIModel(t, m, runtimeMainViewRefreshedMsg{token: m.runtimeMainViewToken, view: view})
			if m.ask.hasCurrent() || m.surface() != uiSurfaceOngoingTranscript || m.turnStatus.state != uiTurnIdle {
				t.Fatal("dormant recovery did not retire the old prompt and restore the idle composer")
			}
			if output.Len() != 0 {
				t.Fatal("dormant recovery emitted a report below the Ongoing minimum")
			}
			setTestUITerminalSize(m, 80, 24)
			m.reconcileTurnBaseline()
			_ = m.flushProgramStatus()
			if output.String() != "\x1b]7501;state=idle:app=kent\x1b\\" {
				t.Fatalf("dormant report after enlargement = %q", output.String())
			}
		})
	}
}

func TestRecoveredTranscriptHydrationClearsDisconnectStatusLine(t *testing.T) {
	surface := &ongoingSurfaceSpy{}
	m := newProjectedTestUIModel(
		&runtimeControlFakeClient{},
		WithUIOngoingSurface(ongoing.NewSurface(nil)))
	m.ongoingTranscript = newNoopOngoingTranscriptController(surface, m.ongoingFrameInput)
	m.terminalGeometry = terminalGeometryKnown(80, 24)
	m.setRuntimeDisconnected(true)

	_ = m.handleOngoingTranscriptEvent(ongoingTranscriptEvent{
		Kind:    ongoingTranscriptEventMessage,
		Message: ongoingHydrationMessage(1)})

	if m.runtimeDisconnectStatusVisible() {
		t.Fatal("successful transcript hydration did not clear the disconnect state")
	}
	if got, want := surface.callKinds(), []string{"apply", "render"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("recovery surface calls = %v, want %v", got, want)
	}
	for _, section := range surface.calls[1].frame.Sections {
		for _, line := range section.Lines {
			if strings.Contains(line, runtimeDisconnectedStatusMessage) {
				t.Fatalf("recovery repaint retained disconnect status: %q", line)
			}
		}
	}
}

func TestRejectedPostReconnectTranscriptMessageRetainsDisconnectStatus(t *testing.T) {
	controller := newNoopOngoingTranscriptController(&ongoingSurfaceSpy{}, ongoingTestFrameProvider)
	m := newProjectedTestUIModel(
		&runtimeControlFakeClient{},
		withUIOngoingTranscriptController(controller))
	m.setRuntimeDisconnected(true)

	_ = m.handleOngoingTranscriptEvent(ongoingTranscriptEvent{
		Kind:    ongoingTranscriptEventMessage,
		Message: ongoingTranscriptMessage(2, reflect.TypeFor[*transcriptpb.Event_SessionStatus]())})

	if !m.runtimeDisconnectStatusVisible() {
		t.Fatal("rejected post-reconnect message cleared the disconnect status")
	}
}

func TestPendingScratchResetFailureExitsWithoutResettingOrReopeningTranscript(t *testing.T) {
	nativeSurface := ongoing.NewSurface(&failingTerminalCursorWriter{failAfter: 0})
	controller := newNoopOngoingTranscriptController(nativeSurface, ongoingTestFrameProvider)
	reopenCount := 0
	m := sizedTestUIModel(newProjectedStaticUIModel(
		WithUIOngoingSurface(nativeSurface),
		withUIOngoingTranscriptController(controller),
		WithUIOngoingTranscriptReopen(func(ongoing.RehydrateReason) { reopenCount++ })), 40, 10)
	reason := ongoing.RehydrateReasonResize
	cmd := m.handleOngoingTranscriptEvent(ongoingTranscriptEvent{Kind: ongoingTranscriptEventCutover, Reason: &reason})

	if cmd == nil {
		t.Fatal("failed scratch reset did not request fatal exit")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("failed scratch reset did not return Bubble Tea quit")
	}
	if reopenCount != 0 {
		t.Fatalf("failed scratch reset reopened transcript %d times", reopenCount)
	}
}
