package app

import (
	"bytes"
	"core/cli/tui/ongoing"
	"core/cli/tui/transcriptrender"
	"core/shared/client"
	chatpb "core/shared/protoapi/gen/kent/api/chat"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sessionpb "core/shared/protoapi/gen/kent/api/session"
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
	for _, tc := range []struct {
		name                             string
		gap, hydrate, eof, queued, later bool
		disconnected                     bool
	}{
		{name: "hydration supersedes failure", hydrate: true},
		{name: "gap preserves connection failure", gap: true, disconnected: true},
		{name: "replacement hydration supersedes failure", gap: true, hydrate: true},
		{name: "loss supersedes success", eof: true, disconnected: true},
		{name: "failure observed after hydration", hydrate: true, later: true, disconnected: true},
		{name: "ordinary refresh drains after failure", queued: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			running := runtimeTupleTestRunningActivity()
			running.ActiveStep.OwningAgentTurnStepId = &running.ActiveStep.StepId
			live := runtimeTupleTestView(11, running)
			reads := &flakySessionViewClient{responses: []*sessionpb.MainViewSuccess{{MainView: live}}, errs: []error{io.EOF}}
			if tc.eof {
				reads.errs = nil
			}
			client := newTestSessionRuntimeClient(reads)
			initial := runtimeTupleTestView(9, runtimeTupleTestIdleActivity())
			client.storeMainView(initial)
			m := sizedTestUIModel(newProjectedTestUIModel(client, WithUIOngoingSurface(ongoing.NewSurface(nil))), 80, 24)
			m.ongoingTranscript = newOngoingTranscriptController(&ongoingSurfaceSpy{}, m.ongoingFrameInput,
				client.admitTranscriptMessageState, m.applyPreparedTranscriptState)
			var output bytes.Buffer
			m.programStatus = &programStatusEmitter{output: newUITerminalOutput(&output)}
			reason := ongoing.RehydrateReasonResize
			refresh := m.handleOngoingTranscriptEvent(ongoingTranscriptEvent{Kind: ongoingTranscriptEventCutover, Reason: &reason})
			hydrate := func() {
				message := runtimeTupleTestHydration(11, running)
				message.Event.GetHydration().SessionIdentity.SessionId = detailTestSessionID
				m.Update(programStatusTranscriptEvent(message))
			}
			if tc.later {
				hydrate()
			}
			reply := refresh().(runtimeMainViewRefreshedMsg)
			if tc.gap {
				m.Update(ongoingTranscriptEvent{Kind: ongoingTranscriptEventLoss, Err: serverapi.ErrStreamGap})
			}
			if tc.eof {
				m.Update(ongoingTranscriptEvent{Kind: ongoingTranscriptEventLoss, Err: io.EOF})
			}
			if tc.hydrate && !tc.later {
				hydrate()
			}
			if tc.queued {
				m.startRuntimeMainViewRefresh()
			}
			next := m.handleRuntimeMainViewRefreshed(reply)
			if tc.queued {
				hydrate()
				results := collectCmdMessages(t, next)
				if len(results) != 1 {
					t.Fatalf("ordinary refresh results = %v", results)
				}
				result, ok := results[0].(runtimeMainViewRefreshedMsg)
				if !ok || result.request.recovery != nil {
					t.Fatalf("expected an ordinary refresh result, got %+v", results[0])
				}
				m.Update(result)
			} else if !tc.eof && next != nil {
				t.Fatal("expired recovery launched another command")
			}
			want, count := "", 1
			if tc.hydrate || tc.queued {
				want = "\x1b]7501;state=working:app=kent\x1b\\"
				assertRuntimeTupleView(t, client.MainView(), live)
			}
			if tc.queued {
				count++
			}
			if m.runtimeDisconnectStatusVisible() != tc.disconnected || output.String() != want || reads.count != count {
				t.Fatalf("disconnect=%t, OSC=%q, reads=%d", m.runtimeDisconnectStatusVisible(), output.String(), reads.count)
			}
		})
	}

	for _, deferred := range []bool{false, true} {
		t.Run(map[bool]string{false: "late recovery after running hydration", true: "queued recovery after running hydration"}[deferred], func(t *testing.T) {
			dormant := runtimeTupleTestView(1, &runtimepb.Activity{State: runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE})
			dormant.Version.Epoch = "persisted-runtime"
			running := runtimeTupleTestRunningActivity()
			running.ActiveStep.OwningAgentTurnStepId = &running.ActiveStep.StepId
			live := runtimeTupleTestView(11, running)
			reads := &countingSessionViewClient{view: dormant}
			client := newTestSessionRuntimeClient(reads)
			client.storeMainView(runtimeTupleTestView(9, runtimeTupleTestIdleActivity()))
			m := sizedTestUIModel(newProjectedTestUIModel(client, WithUIOngoingSurface(ongoing.NewSurface(nil))), 80, 24)
			m.ongoingTranscript = newOngoingTranscriptController(&ongoingSurfaceSpy{}, m.ongoingFrameInput,
				client.admitTranscriptMessageState, m.applyPreparedTranscriptState)
			control := &runtimeControlFakeClient{}
			m.sessionLiveControls = control
			var output bytes.Buffer
			m.programStatus = &programStatusEmitter{output: newUITerminalOutput(&output)}
			var reply tea.Msg
			if deferred {
				reads.view = live
				reply = m.startRuntimeMainViewRefresh()()
			}
			reason := ongoing.RehydrateReasonResize
			_, refresh := m.Update(ongoingTranscriptEvent{Kind: ongoingTranscriptEventCutover, Reason: &reason})
			if !deferred {
				for _, msg := range collectCmdMessages(t, refresh) {
					if result, ok := msg.(runtimeMainViewRefreshedMsg); ok {
						reply = result
					}
				}
			}
			if reply == nil {
				t.Fatal("missing Session read")
			}
			hydration := runtimeTupleTestHydration(11, running)
			hydration.Event.GetHydration().SessionIdentity.SessionId = detailTestSessionID
			m.Update(programStatusTranscriptEvent(hydration))
			_, next := m.Update(reply)
			_ = collectCmdMessages(t, next)
			if output.String() != "\x1b]7501;state=working:app=kent\x1b\\" || reads.mainViewCount.Load() != 1 {
				t.Fatalf("hydrated Turn wrote %q with %d Session reads", output.String(), reads.mainViewCount.Load())
			}
			assertRuntimeTupleView(t, client.MainView(), live)
			_, interrupt := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
			_ = collectCmdMessages(t, interrupt)
			if m.Transition().Exit || control.interruptCalls != 1 || m.pendingInterrupt == nil ||
				m.pendingInterrupt.stepID == nil || m.pendingInterrupt.stepID.String() != running.ActiveStep.StepId {
				t.Fatal("Ctrl+C did not interrupt the hydrated Step")
			}
		})
	}

	for _, scenario := range []struct {
		name       string
		loss       error
		earlyReply bool
		issued     bool
	}{
		{name: "resize only"},
		{name: "connection loss reply before resize", loss: errors.Join(serverapi.ErrStreamFailed, io.EOF), earlyReply: true},
		{name: "connection loss reply after resize", loss: errors.Join(serverapi.ErrStreamFailed, io.EOF)},
		{name: "pump consumed original resize before UI handled loss", loss: io.EOF, issued: true},
		{name: "stream gap before resize", loss: serverapi.ErrStreamGap},
		{name: "stream unavailable before resize", loss: serverapi.ErrStreamUnavailable},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			dormant := runtimeTupleTestView(1, &runtimepb.Activity{State: runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE})
			dormant.Version.Epoch = "replacement-runtime"
			reads := &countingSessionViewClient{view: dormant}
			client := newTestSessionRuntimeClient(reads)
			initial := runtimeTupleTestView(9, runtimeTupleTestIdleActivity())
			client.storeMainView(initial)
			m := sizedTestUIModel(newProjectedTestUIModel(client, WithUIOngoingSurface(ongoing.NewSurface(nil))), 80, 24)
			m.ongoingTranscript = newOngoingTranscriptController(&ongoingSurfaceSpy{}, m.ongoingFrameInput,
				client.admitTranscriptMessageState, m.applyPreparedTranscriptState)
			var output bytes.Buffer
			m.programStatus = &programStatusEmitter{output: newUITerminalOutput(&output)}
			hydration := runtimeTupleTestHydration(9, initial.Activity)
			hydration.Event.GetHydration().SessionIdentity.SessionId = detailTestSessionID
			m.Update(programStatusTranscriptEvent(hydration))
			done := programStatusFinishState(ongoingTestStepID().String(), runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_USER_TURN,
				transcriptpb.RunStatus_RUN_STATUS_COMPLETED)
			m.Update(programStatusTranscriptEvent(transcriptTestMessage(2, done)))
			beforeLoss := output.String()
			var lossRefresh tea.Cmd
			deliver := func(cmd tea.Cmd) {
				for _, msg := range collectCmdMessages(t, cmd) {
					if result, ok := msg.(runtimeMainViewRefreshedMsg); ok {
						_, next := m.Update(result)
						if next != nil {
							for _, followup := range collectCmdMessages(t, next) {
								if _, ok := followup.(runtimeMainViewRefreshedMsg); ok {
									t.Fatal("cutover queued another Session refresh")
								}
							}
						}
					}
				}
			}
			reason := ongoing.RehydrateReasonResize
			cutover := ongoingTranscriptEvent{Kind: ongoingTranscriptEventCutover, Reason: &reason, Loss: scenario.loss}
			if scenario.issued {
				events := make(chan ongoingTranscriptEvent, 1)
				requests := make(chan ongoing.RehydrateReason, 1)
				m.requestOngoingOpen = func(request ongoing.RehydrateReason) { requests <- request }
				go func() {
					reopen, _, loss := pumpSessionTranscriptSubscription(t.Context(),
						&scriptedTranscriptSubscription{err: scenario.loss}, events, requests, transcriptrender.MarkdownLinkLabelOnly)
					events <- ongoingTranscriptEvent{Kind: ongoingTranscriptEventCutover, Reason: reopen, Loss: loss}
				}()
				loss := nextTranscriptEvent(t, events)
				m.admitOngoingRehydration(reason)
				cutover = nextTranscriptEvent(t, events)
				_, lossRefresh = m.Update(loss)
				if len(requests) != 0 {
					t.Fatal("loss sent a second reopen request after the pump consumed the resize")
				}
			} else if scenario.loss != nil {
				_, lossRefresh = m.Update(ongoingTranscriptEvent{Kind: ongoingTranscriptEventLoss, Err: scenario.loss})
			}
			if scenario.earlyReply {
				deliver(lossRefresh)
				lossRefresh = nil
			}
			beforeCutover := output.String()
			_, refresh := m.Update(cutover)
			if output.String() != beforeCutover {
				t.Fatalf("cutover changed Program Status before the Session refresh: %q", output.String())
			}
			deliver(lossRefresh)
			deliver(refresh)
			const idle = "\x1b]7501;state=idle:app=kent\x1b\\"
			if got := output.String(); got != beforeLoss+idle || reads.mainViewCount.Load() != 1 {
				t.Fatalf("resize recovery used %d reads and wrote %q", reads.mainViewCount.Load(), got)
			}
		})
	}

	t.Run("reconnect to same Session after Stop", func(t *testing.T) {
		dormant := runtimeTupleTestView(1, &runtimepb.Activity{State: runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE})
		dormant.Version.Epoch = "replacement-runtime"
		reads := &countingSessionViewClient{view: dormant}
		client := newTestSessionRuntimeClient(reads)
		running := runtimeTupleTestRunningActivity()
		running.ActiveStep.OwningAgentTurnStepId = &running.ActiveStep.StepId
		client.storeMainView(runtimeTupleTestView(9, running))
		m := sizedTestUIModel(newProjectedTestUIModel(client, WithUIOngoingSurface(ongoing.NewSurface(nil))), 80, 24)
		m.ongoingTranscript = newOngoingTranscriptController(&ongoingSurfaceSpy{}, m.ongoingFrameInput,
			client.admitTranscriptMessageState, m.applyPreparedTranscriptState)
		var output bytes.Buffer
		m.programStatus = &programStatusEmitter{output: newUITerminalOutput(&output)}
		hydration := runtimeTupleTestHydration(9, running)
		hydration.Event.GetHydration().SessionIdentity.SessionId = detailTestSessionID
		m.Update(programStatusTranscriptEvent(hydration))
		stopped := programStatusFinishState(running.ActiveStep.StepId, running.ActiveStep.ActiveKind,
			transcriptpb.RunStatus_RUN_STATUS_INTERRUPTED)
		m.Update(programStatusTranscriptEvent(transcriptTestMessage(2, stopped)))
		const idle = "\x1b]7501;state=idle:app=kent\x1b\\"
		beforeLoss := "\x1b]7501;state=working:app=kent\x1b\\" + idle
		if output.String() != beforeLoss {
			t.Fatalf("terminal after Stop = %q", output.String())
		}

		_, loss := m.Update(ongoingTranscriptEvent{Kind: ongoingTranscriptEventLoss, Err: errors.Join(serverapi.ErrStreamFailed, io.EOF)})
		if output.String() != beforeLoss {
			t.Fatalf("subscription loss changed terminal status: %q", output.String())
		}
		results := collectCmdMessages(t, loss)
		if len(results) != 1 || reads.mainViewCount.Load() != 1 {
			t.Fatalf("loss produced %d results from %d reads", len(results), reads.mainViewCount.Load())
		}
		reply, ok := results[0].(runtimeMainViewRefreshedMsg)
		if !ok || reply.request.recovery == nil {
			t.Fatalf("expected a recovery result, got %+v", results[0])
		}
		m.Update(reply)
		if output.String() != beforeLoss+idle {
			t.Fatalf("reconnected Session did not report its idle baseline: %q", output.String())
		}
		reason := ongoing.RehydrateReasonSequenceGap
		m.Update(ongoingTranscriptEvent{Kind: ongoingTranscriptEventCutover, Reason: &reason})
		m.Update(reply)
		if output.String() != beforeLoss+idle {
			t.Fatalf("repeated read emitted another reconnect baseline: %q", output.String())
		}
	})

	t.Run("adopt Session after worktree setup error", func(t *testing.T) {
		m := sizedTestUIModel(newProjectedStaticUIModel(WithUIOngoingSurface(ongoing.NewSurface(nil))), 80, 24)
		m.presentationTarget = &uiNewSessionTarget{creation: &chatpb.NewChatTarget{}, settingsLoad: uiNewSettingsReady{}}
		var output bytes.Buffer
		m.programStatus = &programStatusEmitter{output: newUITerminalOutput(&output)}
		_, _ = finalizeUIUpdate(m, nil)
		const idle = "\x1b]7501;state=idle:app=kent\x1b\\"
		if output.String() != idle {
			t.Fatalf("ready New Chat report = %q", output.String())
		}

		m.pendingNewChatActions = 1
		sessionID := ongoingTestSessionID().String()
		_, _ = m.Update(worktreeCreateDoneMsg{
			createdSession: true,
			session:        &chatpb.ExistingSessionTarget{SessionId: sessionID},
			err:            errors.New("fixture setup failure"),
		})
		dormant := runtimeTupleTestView(10, &runtimepb.Activity{State: runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE})
		dormant.Session.SessionId = sessionID
		reply := runtimeMainViewRefreshedMsg{token: m.runtimeMainViewToken, view: dormant}
		_, _ = m.Update(reply)
		if output.String() != idle+idle {
			t.Fatalf("new Session did not report its own idle baseline: %q", output.String())
		}
		_, _ = m.Update(reply)
		if output.String() != idle+idle {
			t.Fatalf("repeated read emitted a duplicate baseline: %q", output.String())
		}
	})

	controller := newNoopOngoingTranscriptController(&ongoingSurfaceSpy{}, ongoingTestFrameProvider)
	m := newProjectedTestUIModel(&runtimeControlFakeClient{}, withUIOngoingTranscriptController(controller))
	connectionErr := errors.Join(serverapi.ErrStreamFailed, io.EOF)
	cmd := m.handleOngoingTranscriptEvent(ongoingTranscriptEvent{Kind: ongoingTranscriptEventFailure, Err: connectionErr})
	if m.runtimeMainViewInFlight == nil || cmd == nil {
		t.Fatal("transport recovery must read Session state while transcript hydration waits")
	}
	token := m.runtimeMainViewToken
	retry := m.handleRuntimeMainViewRefreshed(runtimeMainViewRefreshedMsg{token: token, err: connectionErr})
	if retry == nil {
		t.Fatal("failed reconnect read did not schedule another read")
	}
	m.reduceRuntimeMessage(retry())
	if m.runtimeMainViewInFlight == nil {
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
			m.flushProgramStatus()
			if output.String() != "\x1b]7501;state=idle:app=kent\x1b\\" {
				t.Fatalf("dormant report after enlargement = %q", output.String())
			}
		})
	}
	for _, scenario := range []string{"active read", "held hydration", "second dormant read"} {
		t.Run(scenario, func(t *testing.T) {
			client := newTestSessionRuntimeClient(&countingSessionViewClient{})
			initial := runtimeTupleTestView(9, runtimeTupleTestIdleActivity())
			client.storeMainView(initial)
			m := sizedTestUIModel(newProjectedTestUIModel(client, WithUIOngoingSurface(ongoing.NewSurface(nil))), 80, 24)
			m.setKnownSessionTarget(initial.Session.SessionId)
			m.eventDispatcher = newUIEventDispatcher(nil)
			m.ongoingTranscript = newOngoingTranscriptController(&ongoingSurfaceSpy{}, m.ongoingFrameInput,
				client.admitTranscriptMessageState, m.applyPreparedTranscriptState)
			var output bytes.Buffer
			m.programStatus = &programStatusEmitter{output: newUITerminalOutput(&output)}
			_ = m.askController().acceptEvent(m.transcriptPromptEvent(testQuestionPrompt("old", "Old question?", "Yes")))
			m.refreshTurnPrompt()
			m.flushProgramStatus()
			blocked := output.String()
			if blocked != "\x1b]7501;state=blocked:app=kent:kind=question\x1b\\" {
				t.Fatalf("initial report = %q", blocked)
			}
			setTestUITerminalSize(m, 80, 3)
			reply := func(version uint64, activity *runtimepb.Activity) {
				_, _ = m.Update(runtimeMainViewRefreshedMsg{token: m.runtimeMainViewToken, view: runtimeTupleTestView(version, activity)})
			}
			dormant := &runtimepb.Activity{State: runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE}
			reply(10, dormant)
			if m.ask.hasCurrent() {
				t.Fatal("dormant recovery kept the old prompt")
			}
			running := runtimeTupleTestRunningActivity()
			running.ActiveStep.OwningAgentTurnStepId = &running.ActiveStep.StepId
			hydration := uiDispatchedEventMsg{source: m.eventDispatcher, event: programStatusTranscriptEvent(runtimeTupleTestHydration(11, running))}
			switch scenario {
			case "active read":
				reply(11, running)
			case "held hydration":
				_, _ = m.Update(hydration)
			case "second dormant read":
				reply(11, running)
				reply(12, dormant)
			}
			if output.String() != blocked {
				t.Fatalf("undersized recovery wrote a status: %q", output.String())
			}
			_, resume := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
			want := blocked
			if scenario == "second dormant read" {
				want += "\x1b]7501;state=idle:app=kent\x1b\\"
			}
			if output.String() != want {
				t.Fatalf("terminal immediately after enlargement = %q, want %q", output.String(), want)
			}
			switch scenario {
			case "active read":
				_, _ = m.Update(hydration)
			case "held hydration":
				// An unrelated update can run before the resumed command is delivered.
				_, _ = finalizeUIUpdate(m, nil)
				for _, msg := range collectCmdMessages(t, resume) {
					if _, ok := msg.(uiDispatchedEventMsg); ok {
						_, _ = m.Update(msg)
					}
				}
			}
			if scenario != "second dormant read" {
				want += "\x1b]7501;state=working:app=kent\x1b\\"
			}
			if output.String() != want {
				t.Fatalf("terminal after recovery = %q, want %q", output.String(), want)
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
	m.setKnownSessionTarget(ongoingTestSessionID().String())
	m.terminalGeometry = terminalGeometryKnown(80, 24)
	m.setRuntimeDisconnected(true)

	_ = m.handleOngoingTranscriptEvent(ongoingTranscriptEvent{
		Kind:    ongoingTranscriptEventMessage,
		Message: ongoingHydrationMessage(1)})

	if m.runtimeDisconnectStatusVisible() {
		t.Fatal("successful transcript hydration did not clear the disconnect state")
	}
	if len(surface.calls) == 0 || surface.calls[len(surface.calls)-1].name != "render" {
		t.Fatal("recovery did not repaint the status line")
	}
	for _, section := range surface.calls[len(surface.calls)-1].frame.Sections {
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
