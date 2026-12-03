package app

import (
	"bytes"
	"context"
	"io"
	"reflect"
	"strings"
	"testing"

	"core/cli/tui"
	"core/cli/tui/ongoing"
	"core/internal/testharness/pty/programstatus"
	"core/shared/protoapi"
	chatpb "core/shared/protoapi/gen/kent/api/chat"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sessionpb "core/shared/protoapi/gen/kent/api/session"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeids"

	tea "github.com/charmbracelet/bubbletea"
	"google.golang.org/protobuf/proto"
)

func TestRecoveryReadSuppliesDormantBaselineAcrossCutover(t *testing.T) {
	for _, tc := range []struct {
		name       string
		oneShotErr error
		early      bool
		superseded bool
	}{
		{name: "ineligible success before scheduled retry"},
		{name: "connection failure before scheduled retry", oneShotErr: io.EOF},
		{name: "early dormant reply", early: true},
		{name: "early dormant reply superseded", early: true, superseded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			early := tc.early
			start := runtimeTupleTestView(9, runtimeTupleTestIdleActivity())
			dormant := runtimeTupleTestIdleActivity()
			dormant.State = runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE
			dormant.QueueAccepting = false
			earlyDormant := runtimeTupleTestView(10, dormant)
			laterDormant := runtimeTupleTestView(12, dormant)
			laterIdle := runtimeTupleTestView(11, runtimeTupleTestIdleActivity())
			reads := &flakySessionViewClient{}
			if early {
				reads.responses = []*sessionpb.MainViewSuccess{{MainView: earlyDormant}, {MainView: laterDormant}}
			} else {
				reads.responses = []*sessionpb.MainViewSuccess{{MainView: start}, {MainView: laterIdle}, {MainView: laterDormant}}
				reads.errs = []error{io.EOF, tc.oneShotErr}
			}
			client := newTestSessionRuntimeClient(reads)
			client.storeMainView(start)
			m := sizedTestUIModel(newProjectedTestUIModel(client), 80, 24)
			m.ongoingTranscript = newOngoingTranscriptController(&ongoingSurfaceSpy{}, m.ongoingFrameInput, client.admitTranscriptMessageState, m.applyPreparedTranscriptState)
			var raw bytes.Buffer
			m.programStatus = &programStatusEmitter{output: newUITerminalOutput(&raw)}
			finalizeUIUpdate(m, nil)
			m.setTurnStatus(uiTurnPresentation{state: uiTurnDone}, true)
			finalizeUIUpdate(m, nil)
			loss := m.handleOngoingTranscriptEvent(ongoingTranscriptEvent{Kind: ongoingTranscriptEventLoss, Err: io.EOF})
			ordinary := loss().(runtimeMainViewRefreshedMsg)
			retry := m.handleRuntimeMainViewRefreshed(ordinary)
			finalizeUIUpdate(m, nil)
			if m.turnStatus.state != uiTurnDone {
				t.Fatal("detachment or early reply changed the report before cutover")
			}
			if tc.superseded {
				m.applyRuntimeMainViewState(client.storeMainView(laterIdle))
			}
			reason := ongoing.RehydrateReasonResize
			oneShot := m.handleOngoingTranscriptEvent(ongoingTranscriptEvent{Kind: ongoingTranscriptEventCutover, Reason: &reason})
			finalizeUIUpdate(m, nil)
			if early && !tc.superseded {
				if oneShot != nil || reads.count != 1 {
					t.Fatal("cutover re-read an eligible early dormant offer")
				}
			} else {
				if oneShot == nil || m.turnStatus.state != uiTurnDone {
					t.Fatal("cutover published before receiving an eligible offer")
				}
				m.Update(oneShot())
				if !early {
					if m.runtimeDisconnectStatusVisible() != (tc.oneShotErr != nil) || m.turnStatus.state != uiTurnDone {
						t.Fatal("one-shot connection outcome or baseline was incorrect")
					}
					if tc.oneShotErr == nil {
						assertRuntimeTupleView(t, client.MainView(), start)
					}
					retryCommand := m.reduceRuntimeMessage(retry().(runtimeMainViewRetryMsg)).cmd
					if retryCommand == nil {
						t.Fatal("ordinary retry was lost after the one-shot")
					}
					m.Update(retryCommand())
					if reads.count != 3 {
						t.Fatalf("Main View reads = %d, want ordinary read, one-shot and ordinary retry", reads.count)
					}
				}
			}
			var decoded programstatus.Decoder
			decoded.Feed(raw.Bytes())
			if decoded.Err != nil || len(decoded.Reports) != 2 || decoded.Reports[0].State != "done" ||
				decoded.Reports[1].State != "idle" || m.runtimeDisconnectStatusVisible() {
				t.Fatalf("want held result then one dormant baseline: %+v", decoded)
			}
		})
	}
}

func TestInitialDormantSessionReportsIdleInOngoingAndDetail(t *testing.T) {
	for _, detail := range []bool{false, true} {
		t.Run(map[bool]string{false: "ongoing at 80x6", true: "detail"}[detail], func(t *testing.T) {
			activity := runtimeTupleTestIdleActivity()
			activity.State = runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE
			activity.QueueAccepting = false
			reads := &countingSessionViewClient{view: runtimeTupleTestView(10, activity)}
			client := newTestSessionRuntimeClient(reads)
			client.storeMainView(runtimeTupleTestView(9, runtimeTupleTestIdleActivity()))
			var raw bytes.Buffer
			height := 6
			if detail {
				height = 24
			}
			m := sizedTestUIModel(newProjectedTestUIModel(client, WithUIOngoingSurface(ongoing.NewSurface(&raw))), 80, height)
			m.programStatus = &programStatusEmitter{output: newUITerminalOutput(&raw)}
			read := m.startRuntimeMainViewRefresh()
			if detail {
				m.Update(tea.KeyMsg{Type: tea.KeyShiftTab})
				if m.view.Mode() != tui.ModeDetail {
					t.Fatal("did not enter Detail before the read")
				}
			}
			before := m.surface()
			m.Update(read())
			var decoded programstatus.Decoder
			decoded.Feed(raw.Bytes())
			if decoded.Err != nil || len(decoded.Reports) != 1 || decoded.Reports[0].State != "idle" || m.surface() != before {
				t.Fatalf("expected idle on the current surface: %+v", decoded)
			}
		})
	}
}

func TestDormantCaptureCannotReplaceAcceptedLiveEpoch(t *testing.T) {
	idle := runtimeTupleTestView(9, runtimeTupleTestIdleActivity())
	dormant := proto.CloneOf(idle)
	dormant.Version.Epoch = "dormant"
	dormant.Activity.State = runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE
	dormant.Activity.QueueAccepting = false
	running := runtimeTupleTestView(1, runtimeTupleTestRunningActivity())
	running.Version.Epoch = "live"
	reads := &flakySessionViewClient{responses: []*sessionpb.MainViewSuccess{{MainView: dormant}, {MainView: running}}}
	client := newTestSessionRuntimeClient(reads)
	client.storeMainView(idle)
	m := newProjectedTestUIModel(client)
	m.ongoingTranscript = newOngoingTranscriptController(&ongoingSurfaceSpy{}, m.ongoingFrameInput, client.admitTranscriptMessageState, m.applyPreparedTranscriptState)
	m.setTurnStatus(uiTurnPresentation{state: uiTurnDone}, true)
	reason := ongoing.RehydrateReasonResize
	value := m.handleOngoingTranscriptEvent(ongoingTranscriptEvent{Kind: ongoingTranscriptEventCutover, Reason: &reason})()
	m.Update(m.startRuntimeMainViewRefresh()())
	m.Update(value)
	assertRuntimeTupleView(t, client.MainView(), running)
	if !m.runtimeActivityBlocksInput() || m.turnStatus.state != uiTurnDone {
		t.Fatal("late dormant capture replaced active controls or the held report")
	}
	hydration := runtimeTupleTestHydration(1, running.Activity)
	hydration.Event.GetHydration().RuntimeReadModelUpdate.Version = running.Version
	m.Update(prepareTranscriptEvent(hydration, m.markdownLinks))
	if m.turnStatus.state != uiTurnWorking {
		t.Fatal("ordered hydration did not establish the running baseline")
	}
}

func TestDormantBaselineReplacesPreviousSessionResultInSameComposer(t *testing.T) {
	var raw bytes.Buffer
	m := sizedTestUIModel(newProjectedStaticUIModel(WithUIOngoingSurface(ongoing.NewSurface(&raw))), 80, 6)
	defer m.Close()
	m.programStatus = &programStatusEmitter{output: newUITerminalOutput(&raw)}
	m.observeSession = func(_ context.Context, id runtimeids.SessionID) (sessionLaunchPlan, *runtimeLaunchPlan, error) {
		activity := runtimeTupleTestIdleActivity()
		activity.State = runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE
		activity.QueueAccepting = false
		view := runtimeTupleTestView(1, activity)
		view.Session.SessionId = id.String()
		client := newUIRuntimeClientWithReads(id.String(), &countingSessionViewClient{view: view})
		return sessionLaunchPlan{}, &runtimeLaunchPlan{Wiring: &runtimeWiring{
			runtimeClient: client, eventDispatcher: newUIEventDispatcher(nil), terminalFocus: newTerminalFocusState(),
		}}, nil
	}
	adopt := func(id runtimeids.SessionID) {
		t.Helper()
		m.pendingNewChatActions++
		message := newSessionActionDoneMsg{origin: m, chatActionResult: chatActionResult{
			session: &chatpb.ExistingSessionTarget{SessionId: id.String()},
		}}
		_, observe := m.Update(message)
		var installed bool
		for _, result := range collectCmdMessages(t, observe) {
			if loaded, ok := result.(sessionObservationLoadedMsg); ok {
				m.applySessionObservationLoaded(loaded)
				installed = true
			}
		}
		if !installed {
			t.Fatal("Session observation was not installed")
		}
	}
	a, b := runtimeids.NewSessionID(), runtimeids.NewSessionID()
	adopt(a)
	active := runtimeTupleTestRunningActivity()
	hydration := runtimeTupleTestHydration(2, active)
	hydration.Event.GetHydration().SessionIdentity.SessionId = a.String()
	m.Update(prepareTranscriptEvent(hydration, m.markdownLinks))
	m.Update(prepareTranscriptEvent(transcriptTestMessage(2, programStatusFinishState(active.ActiveStep.StepId,
		active.ActiveStep.ActiveKind, transcriptpb.RunStatus_RUN_STATUS_COMPLETED)), m.markdownLinks))
	adopt(b)
	// Installation already started the ordinary read. Deliver a fresh RPC
	// through the same handler before any transcript hydration is available.
	view, err := m.sessionRuntime.fetchMainView()
	if err != nil {
		t.Fatal(err)
	}
	m.Update(runtimeMainViewRefreshedMsg{token: m.runtimeMainViewToken, scope: m.observationScope, view: view})
	var decoded programstatus.Decoder
	decoded.Feed(raw.Bytes())
	if decoded.Err != nil || len(decoded.Reports) != 3 || decoded.Reports[0].State != "working" ||
		decoded.Reports[1].State != "done" || decoded.Reports[2].State != "idle" ||
		m.owningTurnID() != nil || m.ask.hasCurrent() {
		t.Fatalf("new dormant Session did not replace the old Turn: %+v", decoded)
	}
}

func TestDormantReplacementWaitsForCurrentSurfaceGeometry(t *testing.T) {
	for _, test := range []struct {
		name       string
		surface    uiSurface
		superseded bool
	}{
		{"Ongoing", uiSurfaceOngoingTranscript, false},
		{"Detail", uiSurfaceTranscriptDetail, false},
		{"superseded", uiSurfaceOngoingTranscript, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var raw bytes.Buffer
			view := runtimeTupleTestView(1, runtimeTupleTestIdleActivity())
			view.Activity.State = runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE
			client := newTestSessionRuntimeClient(&countingSessionViewClient{view: view})
			client.storeMainView(runtimeTupleTestView(1, runtimeTupleTestIdleActivity()))
			view.Version.Sequence++
			m := sizedTestUIModel(newProjectedTestUIModel(client, WithUIOngoingSurface(ongoing.NewSurface(&raw))), 80, 24)
			defer m.Close()
			m.activeSurface = test.surface
			m.programStatus = &programStatusEmitter{output: newUITerminalOutput(&raw)}
			m.setTurnStatus(uiTurnPresentation{state: uiTurnDone}, true)
			finalizeUIUpdate(m, nil)
			height := 3
			if test.surface == uiSurfaceTranscriptDetail {
				height = 9
			}
			m.Update(tea.WindowSizeMsg{Width: 80, Height: height})
			replacement := &ongoingReplacementObservation{cutover: true}
			m.ongoingRehydration.replacement = replacement
			m.Update(m.readReplacementDormancy(replacement)())
			var before programstatus.Decoder
			before.Feed(raw.Bytes())
			if before.Err != nil || len(before.Reports) != 1 || before.Reports[0].State != "done" {
				t.Fatalf("undersized terminal replaced the settled report: %+v", before)
			}
			expected := 2
			if test.superseded {
				client.reads.(*countingSessionViewClient).view = runtimeTupleTestView(3, runtimeTupleTestRunningActivity())
				m.Update(m.startRuntimeMainViewRefresh()())
				expected = 1
			}
			m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
			var after programstatus.Decoder
			after.Feed(raw.Bytes())
			if after.Err != nil || len(after.Reports) != expected || (expected == 2 && after.Reports[1].State != "idle") {
				t.Fatalf("usable terminal did not honor the current baseline: %+v", after)
			}
		})
	}
}

func TestRuntimeMainViewRefreshCoalescesAndDrainsAfterCompletion(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "success"},
		{name: "connection failure", err: io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := runtimeTupleTestView(9, runtimeTupleTestIdleActivity())
			latest := runtimeTupleTestView(10, runtimeTupleTestRunningActivity())
			reads := &flakySessionViewClient{
				responses: []*sessionpb.MainViewSuccess{{MainView: initial}, {MainView: latest}},
				errs:      []error{tc.err},
			}
			client := newTestSessionRuntimeClient(reads)
			client.storeMainView(initial)
			m := newProjectedTestUIModel(client)
			first := m.startRuntimeMainViewRefresh()
			for range 3 {
				if cmd := m.startRuntimeMainViewRefresh(); cmd != nil {
					t.Fatal("refresh started another read before the current completion")
				}
			}
			firstResult := first().(runtimeMainViewRefreshedMsg)
			if reads.count != 1 {
				t.Fatalf("reads before completion = %d, want 1", reads.count)
			}
			next := m.handleRuntimeMainViewRefreshed(firstResult)
			if m.runtimeDisconnectStatusVisible() != (tc.err != nil) {
				t.Fatal("completion did not project connection availability")
			}
			if next == nil {
				t.Fatal("completion did not schedule the pending refresh")
			}
			completion := next()
			if retry, ok := completion.(runtimeMainViewRetryMsg); ok {
				completion = m.reduceRuntimeMessage(retry).cmd()
			}
			lastResult := completion.(runtimeMainViewRefreshedMsg)
			if cmd := m.handleRuntimeMainViewRefreshed(lastResult); cmd != nil {
				t.Fatal("coalesced requests scheduled more than one follow-up")
			}
			if reads.count != 2 {
				t.Fatalf("total reads = %d, want 2", reads.count)
			}
			assertRuntimeTupleView(t, client.MainView(), latest)
			if !m.runtimeActivityBlocksInput() || m.runtimeDisconnectStatusVisible() {
				t.Fatal("successful follow-up did not project current activity and connection")
			}
		})
	}
}

func TestRuntimeMainViewRefreshIgnoresObsoleteCompletion(t *testing.T) {
	initial := runtimeTupleTestView(9, runtimeTupleTestIdleActivity())
	latest := runtimeTupleTestView(10, runtimeTupleTestRunningActivity())
	reads := &countingSessionViewClient{view: initial}
	client := newTestSessionRuntimeClient(reads)
	client.storeMainView(initial)
	m := newProjectedTestUIModel(client)
	first := m.startRuntimeMainViewRefresh()
	oldResult := first().(runtimeMainViewRefreshedMsg)
	m.handleRuntimeMainViewRefreshed(oldResult)

	reads.view = latest
	current := m.startRuntimeMainViewRefresh()
	m.startRuntimeMainViewRefresh()
	for _, err := range []error{nil, io.EOF} {
		oldResult.err = err
		if cmd := m.handleRuntimeMainViewRefreshed(oldResult); cmd != nil {
			t.Fatal("obsolete completion released a pending refresh")
		}
	}
	if m.runtimeDisconnectStatusVisible() {
		t.Fatal("obsolete failure changed connection availability")
	}
	assertRuntimeTupleView(t, client.MainView(), initial)
	if cmd := m.startRuntimeMainViewRefresh(); cmd != nil {
		t.Fatal("obsolete completion released the current read")
	}
	next := m.handleRuntimeMainViewRefreshed(current().(runtimeMainViewRefreshedMsg))
	if next == nil {
		t.Fatal("obsolete completion lost the pending refresh")
	}
	assertRuntimeTupleView(t, client.MainView(), latest)
	if cmd := m.handleRuntimeMainViewRefreshed(next().(runtimeMainViewRefreshedMsg)); cmd != nil {
		t.Fatal("pending refresh was not drained")
	}
	if reads.mainViewCount.Load() != 3 {
		t.Fatalf("total reads = %d, want 3", reads.mainViewCount.Load())
	}
}

func TestDelayedTranscriptRuntimeTupleCannotRollBackNewerUnaryState(t *testing.T) {
	runtimeClient := newTestSessionRuntimeClient(&countingSessionViewClient{})
	v9 := runtimeTupleTestView(9, runtimeTupleTestIdleActivity())
	runtimeClient.storeMainView(v9)
	m := newProjectedTestUIModel(runtimeClient)
	controller := newOngoingTranscriptController(
		&ongoingSurfaceSpy{},
		m.ongoingFrameInput,
		runtimeClient.admitTranscriptMessageState,
		m.applyPreparedTranscriptState,
	)
	if _, _, err := controller.Accept(runtimeTupleTestHydration(9, runtimeTupleTestIdleActivity())); err != nil {
		t.Fatalf("accept initial hydration: %v", err)
	}

	v11 := runtimeTupleTestView(11, runtimeTupleTestIdleActivity())
	canonical := runtimeClient.storeMainView(v11)
	m.applyRuntimeMainViewState(canonical)
	delayed := runtimeTupleTestUpdateMessage(2, 10, runtimeTupleTestRunningActivity())
	if _, cmd, err := controller.Accept(delayed); err != nil {
		t.Fatalf("accept delayed runtime update: %v", err)
	} else if cmd != nil {
		t.Fatal("lower-sequence runtime update scheduled an unexpected refresh")
	}

	assertRuntimeTupleView(t, runtimeClient.MainView(), v11)
	if m.runtimeActivityBusy() || m.runtimeActivityBlocksInput() {
		t.Fatalf("delayed running state blocked input: projection=%+v lifecycle=%+v", m.runtimeActivityProjection, m.runtimeLifecycle.Run)
	}
	if m.currentStepID != "" {
		t.Fatalf("delayed running state restored active Step %q", m.currentStepID)
	}
	if m.turnStatus == nil || m.turnStatus.state != uiTurnIdle || m.statusLineSpinning() {
		t.Fatal("delayed running state changed Session status or spinner")
	}
}

func TestMatchingOrderedRuntimeTupleReportsWorkingInEitherArrivalOrder(t *testing.T) {
	for _, order := range []string{"refresh first", "stream first"} {
		t.Run(order, func(t *testing.T) {
			client := newTestSessionRuntimeClient(&countingSessionViewClient{})
			client.storeMainView(runtimeTupleTestView(9, runtimeTupleTestIdleActivity()))
			m := sizedTestUIModel(newProjectedTestUIModel(client), 80, 24)
			var raw bytes.Buffer
			m.programStatus = &programStatusEmitter{output: newUITerminalOutput(&raw)}
			controller := newOngoingTranscriptController(&ongoingSurfaceSpy{}, m.ongoingFrameInput, client.admitTranscriptMessageState, m.applyPreparedTranscriptState)
			accept := func(message *transcriptpb.Message) {
				t.Helper()
				_, cmd, err := controller.Accept(message)
				if err != nil {
					t.Fatal(err)
				}
				finalizeUIUpdate(m, cmd)
			}
			accept(runtimeTupleTestHydration(9, runtimeTupleTestIdleActivity()))
			activity := runtimeTupleTestRunningActivity()
			refresh := func() {
				cmd := m.applyRuntimeMainViewState(client.storeMainView(runtimeTupleTestView(10, activity)))
				finalizeUIUpdate(m, cmd)
			}
			if order == "refresh first" {
				refresh()
				if m.statusLineSpinning() || m.turnStatus.state != uiTurnIdle {
					t.Fatal("unary refresh alone started Turn presentation")
				}
			}
			accept(runtimeTupleTestUpdateMessage(2, 10, activity))
			if !m.statusLineSpinning() {
				t.Fatal("ordered activity did not start the Turn spinner")
			}
			if order == "stream first" {
				refresh()
			}
			var decoded programstatus.Decoder
			decoded.Feed(raw.Bytes())
			if decoded.Err != nil || len(decoded.Reports) != 2 || decoded.Reports[0].State != "idle" || decoded.Reports[1].State != "working" {
				t.Fatalf("expected idle and one working report, got %+v", decoded)
			}
		})
	}
}

func TestOrderedPromptResolutionRevealsTurnDespiteNewerUnaryIdle(t *testing.T) {
	client := newTestSessionRuntimeClient(&countingSessionViewClient{})
	client.storeMainView(runtimeTupleTestView(9, runtimeTupleTestIdleActivity()))
	m := sizedTestUIModel(newProjectedTestUIModel(client), 80, 24)
	var raw bytes.Buffer
	m.programStatus = &programStatusEmitter{output: newUITerminalOutput(&raw)}
	controller := newOngoingTranscriptController(&ongoingSurfaceSpy{}, m.ongoingFrameInput, client.admitTranscriptMessageState, m.applyPreparedTranscriptState)
	accept := func(message *transcriptpb.Message) {
		t.Helper()
		_, cmd, err := controller.Accept(message)
		if err != nil {
			t.Fatal(err)
		}
		finalizeUIUpdate(m, cmd)
	}
	activity := runtimeTupleTestRunningActivity()
	hydration := runtimeTupleTestHydration(10, activity)
	prompt := testQuestionPrompt("pending", "<!--"+strings.Repeat("hidden", 1200)+"-->\n\n**Continue?**\n\n"+strings.Repeat("𐍈", 1200))
	hydration.Event.GetHydration().PendingPrompts = []*transcriptpb.Prompt{prompt}
	accept(hydration)
	accept(runtimeTupleTestUpdateMessage(2, 10, activity))
	finalizeUIUpdate(m, m.applyRuntimeMainViewState(client.storeMainView(runtimeTupleTestView(11, runtimeTupleTestIdleActivity()))))
	resolved := proto.CloneOf(prompt)
	resolved.Status = transcriptpb.PromptStatus_PROMPT_STATUS_RESOLVED
	accept(transcriptTestMessage(3, resolved))
	accept(transcriptTestMessage(4, programStatusFinishState(activity.ActiveStep.StepId, activity.ActiveStep.ActiveKind, transcriptpb.RunStatus_RUN_STATUS_COMPLETED)))
	var decoded programstatus.Decoder
	decoded.Feed(raw.Bytes())
	if decoded.Err != nil || len(decoded.Reports) != 3 || decoded.Reports[0].State != "blocked" ||
		decoded.Reports[1].State != "working" || decoded.Reports[2].State != "done" {
		t.Fatalf("want blocked, working, done; got %+v", decoded)
	}
	if preview := decoded.Reports[0].Message; preview == nil || !strings.HasPrefix(*preview, "Continue? 𐍈") {
		t.Fatalf("bounded Question preview: %v", preview)
	}
}

func TestRuntimeTupleEqualityIncludesReviewerActivity(t *testing.T) {
	inactive := runtimeTupleTestIdleActivity()
	running := proto.Clone(inactive).(*runtimepb.Activity)
	running.Reviewer = runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INVOKING

	if runtimeActivitiesEqual(inactive, running) {
		t.Fatal("runtime activities with different Reviewer state compared equal")
	}
	addressing := proto.Clone(inactive).(*runtimepb.Activity)
	addressing.Reviewer = runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_ADDRESSING_FEEDBACK
	if err := protoapi.Validate(addressing); err != nil {
		t.Fatalf("addressing-feedback Reviewer activity failed validation: %v", err)
	}
	if runtimeActivitiesEqual(running, addressing) {
		t.Fatal("runtime activities with different Reviewer phases compared equal")
	}
}

func TestRuntimeMainViewRefreshCommitsOnlyWhenReducerHandlesCandidate(t *testing.T) {
	v10 := runtimeTupleTestView(10, runtimeTupleTestIdleActivity())
	v10.Status = &runtimepb.Status{
		ReviewerFrequency: "edits",
		ReviewerEnabled:   true,
		ThinkingLevel:     "high",
	}
	v10.Session.SessionName = proto.String("captured unary metadata")
	v10.Session.ExecutionTarget = &worktreepb.SessionExecutionTarget{
		WorkspaceId:      proto.String("workspace-1"),
		WorkspaceName:    "workspace",
		WorkspaceRoot:    "/workspace",
		EffectiveWorkdir: "/workspace",
	}
	reads := &countingSessionViewClient{view: v10}
	runtimeClient := newTestSessionRuntimeClient(reads)
	v9 := runtimeTupleTestView(9, runtimeTupleTestIdleActivity())
	runtimeClient.storeMainView(v9)
	m := newProjectedTestUIModel(runtimeClient)
	controller := newOngoingTranscriptController(
		&ongoingSurfaceSpy{},
		m.ongoingFrameInput,
		runtimeClient.admitTranscriptMessageState,
		m.applyPreparedTranscriptState,
	)
	if _, _, err := controller.Accept(runtimeTupleTestHydration(9, v9.Activity)); err != nil {
		t.Fatalf("accept initial hydration: %v", err)
	}

	refresh := m.startRuntimeMainViewRefresh()
	if refresh == nil {
		t.Fatal("refresh request did not return a command")
	}
	msg, ok := refresh().(runtimeMainViewRefreshedMsg)
	if !ok {
		t.Fatalf("refresh command returned %T, want runtimeMainViewRefreshedMsg", refresh())
	}
	assertRuntimeTupleView(t, runtimeClient.MainView(), v9)
	if !runtimeActivitiesEqual(m.runtimeActivityProjection, v9.Activity) {
		t.Fatalf("UI projection changed before reducer: %+v", m.runtimeActivityProjection)
	}

	v11 := runtimeTupleTestView(11, runtimeTupleTestIdleActivity())
	if _, _, err := controller.Accept(runtimeTupleTestUpdateMessage(2, 11, v11.Activity)); err != nil {
		t.Fatalf("accept newer transcript update: %v", err)
	}
	m.handleRuntimeMainViewRefreshed(msg)

	got := runtimeClient.MainView()
	assertRuntimeTupleView(t, got, v11)
	if got.Status.ReviewerFrequency != "edits" || !got.Status.ReviewerEnabled {
		t.Fatalf("unary status metadata was not projected: %+v", got.Status)
	}
	if got.Session.GetSessionName() != "captured unary metadata" || got.Session.ExecutionTarget.GetWorkspaceId() != "workspace-1" {
		t.Fatalf("unary session metadata was not projected: %+v", got.Session)
	}
	if m.reviewerMode != "edits" || !m.reviewerEnabled || m.sessionName == nil || *m.sessionName != "captured unary metadata" {
		t.Fatalf("UI metadata was not projected: reviewer=%q enabled=%t session=%v", m.reviewerMode, m.reviewerEnabled, m.sessionName)
	}
}

func TestRuntimeMainViewRefreshAllowsLateSameSessionMetadata(t *testing.T) {
	v10 := runtimeTupleTestView(10, runtimeTupleTestIdleActivity())
	v10.Status = &runtimepb.Status{
		ReviewerFrequency: "stale unary reviewer",
		ThinkingLevel:     "stale unary thinking",
	}
	reads := &countingSessionViewClient{view: v10}
	runtimeClient := newTestSessionRuntimeClient(reads)
	v9 := runtimeTupleTestView(9, runtimeTupleTestIdleActivity())
	v9.Status = &runtimepb.Status{ReviewerFrequency: "initial", ThinkingLevel: "initial"}
	runtimeClient.storeMainView(v9)
	m := newProjectedTestUIModel(runtimeClient)

	refresh := m.startRuntimeMainViewRefresh()
	msg, ok := refresh().(runtimeMainViewRefreshedMsg)
	if !ok {
		t.Fatal("refresh command returned an unexpected message")
	}
	statusMessage := &transcriptpb.Message{Event: &transcriptpb.Event{Payload: &transcriptpb.Event_SessionStatus{SessionStatus: &transcriptpb.SessionStatus{
		ReviewerFrequency: "fresh transcript reviewer",
		ThinkingLevel:     "fresh transcript thinking",
		CompactionMode:    "auto",
	}}}}

	admission, err := runtimeClient.admitTranscriptMessageState(statusMessage)
	if err != nil {
		t.Fatalf("admit transcript status: %v", err)
	}
	m.applyAdmittedTranscriptMessageState(statusMessage, admission)

	m.handleRuntimeMainViewRefreshed(msg)

	got := runtimeClient.MainView()
	assertRuntimeTupleView(t, got, v10)
	if got.Status.ReviewerFrequency != "stale unary reviewer" || got.Status.ThinkingLevel != "stale unary thinking" {
		t.Fatalf("late same-Session metadata was not applied: %+v", got.Status)
	}
	if m.reviewerMode != "stale unary reviewer" || m.thinkingLevel != "stale unary thinking" {
		t.Fatalf("UI did not project late same-Session metadata: reviewer=%q thinking=%q", m.reviewerMode, m.thinkingLevel)
	}
}

func TestRuntimeMainViewRefreshCannotChangeAdoptedSession(t *testing.T) {
	initial := runtimeTupleTestView(9, runtimeTupleTestIdleActivity())
	client := newTestSessionRuntimeClient(&countingSessionViewClient{view: initial})
	client.storeMainView(initial)
	m := newProjectedTestUIModel(client)
	refresh := m.startRuntimeMainViewRefresh()
	completion := refresh().(runtimeMainViewRefreshedMsg)
	nextID := "223e4567-e89b-42d3-a456-426614174000"
	m.pendingNewChatActions = 1
	m.applyNewSessionActionDone(newSessionActionDoneMsg{
		origin: m,
		chatActionResult: chatActionResult{
			session: &chatpb.ExistingSessionTarget{SessionId: nextID},
		},
	})
	for _, err := range []error{nil, io.EOF} {
		completion.err = err
		if cmd := m.handleRuntimeMainViewRefreshed(completion); cmd != nil {
			t.Fatal("previous Session completion affected the adopted Session")
		}
		if m.currentRuntimeSessionID() != nextID || m.runtimeDisconnectStatusVisible() {
			t.Fatal("previous Session completion changed the destination or connection status")
		}
	}
}

func runtimeTupleTestView(
	sequence uint64,
	activity *runtimepb.Activity,
) *runtimepb.MainView {
	return &runtimepb.MainView{
		Version:  &runtimepb.ReadModelVersion{Epoch: "runtime-tuple-test", Generation: 1, Sequence: sequence},
		Session:  &runtimepb.SessionView{SessionId: detailTestSessionID},
		Status:   &runtimepb.Status{},
		Activity: activity,
	}
}

func runtimeTupleTestHydration(
	sequence uint64,
	activity *runtimepb.Activity,
) *transcriptpb.Message {
	message := ongoingHydrationMessage(1)
	payload := message.Event.GetHydration()
	payload.SessionIdentity.SessionId = detailTestSessionID
	payload.RuntimeReadModelUpdate = &runtimepb.ReadModelUpdate{
		Version:  &runtimepb.ReadModelVersion{Epoch: "runtime-tuple-test", Generation: 1, Sequence: sequence},
		Activity: activity,
	}
	message = &transcriptpb.Message{Sequence: 1, Event: &transcriptpb.Event{Payload: &transcriptpb.Event_Hydration{Hydration: payload}}}
	return message
}

func runtimeTupleTestUpdateMessage(
	deliverySequence uint64,
	runtimeSequence uint64,
	activity *runtimepb.Activity,
) *transcriptpb.Message {
	return &transcriptpb.Message{Sequence: deliverySequence, Event: &transcriptpb.Event{Payload: &transcriptpb.Event_RuntimeReadModelUpdate{RuntimeReadModelUpdate: &runtimepb.ReadModelUpdate{
		Version:  &runtimepb.ReadModelVersion{Epoch: "runtime-tuple-test", Generation: 1, Sequence: runtimeSequence},
		Activity: activity,
	}}}}

}

func runtimeTupleTestIdleActivity() *runtimepb.Activity {
	return &runtimepb.Activity{
		State:          runtimepb.ActivityState_RUNTIME_ACTIVITY_REGISTERED_IDLE,
		Reviewer:       runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE,
		QueueAccepting: true,
	}
}

func runtimeTupleTestRunningActivity() *runtimepb.Activity {
	return &runtimepb.Activity{
		State:          runtimepb.ActivityState_RUNTIME_ACTIVITY_RUNNING,
		Reviewer:       runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE,
		QueueAccepting: true,
		ActiveStep: &runtimepb.ActiveStep{
			StepId:                ongoingTestStepID().String(),
			ActiveKind:            runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_USER_TURN,
			OwningAgentTurnStepId: proto.String(ongoingTestStepID().String()),
		},
	}
}

func assertRuntimeTupleView(t *testing.T, got, want *runtimepb.MainView) {
	t.Helper()
	if !protoapi.ReadModelVersionsEqual(got.Version, want.Version) || !runtimeActivitiesEqual(got.Activity, want.Activity) {
		t.Fatalf(
			"runtime tuple = version=%+v activity=%+v, want version=%+v activity=%+v",
			got.Version,
			got.Activity,
			want.Version,
			want.Activity,
		)
	}
}

func assertRuntimeTupleHydrationError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected stale/conflicting hydration developer error")
	}
	developerErr, ok := err.(ongoing.DeveloperError)
	if !ok {
		t.Fatalf("hydration error = %T, want ongoing.DeveloperError", err)
	}
	if _, ok := developerErr.Facts["current_version"]; !ok {
		t.Fatalf("hydration error lacks current version diagnostics: %+v", developerErr)
	}
	if _, ok := developerErr.Facts["incoming_version"]; !ok {
		t.Fatalf("hydration error lacks incoming version diagnostics: %+v", developerErr)
	}
}

func assertUnchanged[T any](t *testing.T, label string, got, want T) {
	t.Helper()
	if gotMessage, ok := any(got).(proto.Message); ok {
		if !proto.Equal(gotMessage, any(want).(proto.Message)) {
			t.Fatalf("%s changed: got %+v, want %+v", label, got, want)
		}
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s changed: got %+v, want %+v", label, got, want)
	}
}
