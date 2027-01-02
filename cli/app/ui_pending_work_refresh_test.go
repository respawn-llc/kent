package app

import (
	"core/shared/clientui"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"errors"
	"testing"
)

func TestPendingWorkRefreshHydrationScopeAndCoalescing(t *testing.T) {
	sessionA, sessionB := ongoingTestSessionID(), runtimeids.NewSessionID()
	m := newProjectedClosedUIModel(&runtimeControlFakeClient{})
	stale := m.advancePendingWorkRefreshScope(sessionA)().(pendingWorkRefreshDoneMsg)
	stale.pendingWork = pendingWorkRefreshTestWork("stale")
	m.pendingWorkRefresh.collection = pendingWorkRefreshTestWork("prior")
	controller := newOngoingTranscriptController(
		&ongoingSurfaceSpy{}, m.ongoingFrameInput,
		noopOngoingTranscriptRuntimeAdmission, m.applyPreparedTranscriptState,
	)
	if _, cmd, err := controller.Accept(ongoingHydrationMessage(1)); err != nil || cmd == nil {
		t.Fatalf("accepted hydration = cmd %v, error %v", cmd, err)
	}
	assertPendingWorkTexts(t, m)
	m.applyPendingWorkRefreshDone(stale)
	assertPendingWorkTexts(t, m)
	m.applyPendingWorkRefreshDone(pendingWorkRefreshDoneMsg{request: m.pendingWorkRefresh.inFlight, pendingWork: pendingWorkRefreshTestWork("current")})
	assertPendingWorkTexts(t, m, "current")

	if m.requestPendingWorkRefresh(sessionB) != nil || m.requestPendingWorkRefresh(sessionA) == nil {
		t.Fatal("refresh did not filter by hydrated Session")
	}
	if m.requestPendingWorkRefresh(sessionA) != nil || m.requestPendingWorkRefresh(sessionA) != nil {
		t.Fatal("overlapping refresh started another request")
	}
	followUp := m.applyPendingWorkRefreshDone(pendingWorkRefreshDoneMsg{
		request: m.pendingWorkRefresh.inFlight, pendingWork: pendingWorkRefreshTestWork("latest"),
	})
	if followUp == nil {
		t.Fatal("overlapping refresh did not schedule one follow-up")
	}
	m.applyPendingWorkRefreshDone(pendingWorkRefreshDoneMsg{request: m.pendingWorkRefresh.inFlight, err: errors.New("follow-up failed")})
	assertPendingWorkTexts(t, m, "latest")

	m.advancePendingWorkRefreshScope(sessionB)
	m.advancePendingWorkRefreshScope(sessionB)
	assertPendingWorkTexts(t, m)
	m.applyPendingWorkRefreshDone(pendingWorkRefreshDoneMsg{request: m.pendingWorkRefresh.inFlight, err: errors.New("initial fetch failed")})
	assertPendingWorkTexts(t, m)
}

func TestPendingWorkRefreshTriggersUseCapturedSession(t *testing.T) {
	sessionID := ongoingTestSessionID()
	triggers := []struct {
		name            string
		capturesSession bool
		apply           func(*uiModel, runtimeids.SessionID)
	}{
		{"Changed", false, func(m *uiModel, _ runtimeids.SessionID) {
			m.applyAdmittedTranscriptMessageState(transcriptTestMessage(2, &transcriptpb.PendingWorkChanged{}),
				runtimeTupleMergeResult{})
		}},
		{"Send/Steer", false, func(m *uiModel, _ runtimeids.SessionID) {
			m.enqueueInput("send", runtimeinput.Text("send"), runtimeinput.PendingWorkLaneSteer)
			pending := m.injectedQueue[0]
			m.inputController().handleInjectedQueueCreateDone(injectedQueueCreateDoneMsg{pending: pending, item: clientui.QueuedUserMessage{ID: pending.Request.QueueItemID.String()}})
		}},
		{"Queue", false, func(m *uiModel, _ runtimeids.SessionID) {
			m.enqueueInput("queue", runtimeinput.Text("queue"), runtimeinput.PendingWorkLaneQueue)
			pending := m.injectedQueue[0]
			m.inputController().handleInjectedQueueCreateDone(injectedQueueCreateDoneMsg{pending: pending, item: clientui.QueuedUserMessage{ID: pending.Request.QueueItemID.String()}})
		}},
		{"compact", true, func(m *uiModel, id runtimeids.SessionID) {
			m.inputController().handleCompactDone(compactDoneMsg{sessionID: id})
		}},
		{"active Worktree", true, func(m *uiModel, id runtimeids.SessionID) {
			m.setKnownSessionTarget(m.pendingWorkRefresh.sessionID.String())
			m.worktreeSwitch = &worktreeTransitionRequest{
				sessionID:  id,
				transition: runtimeinput.PendingWorkWorktreeTransition{Transition: runtimeinput.PendingWorkWorktreeTransitionLeave},
			}
			m.reduceWorktreeMessage(worktreeSwitchDoneMsg{
				ack: &worktreepb.ScheduledAcknowledgement{OperationId: runtimeids.NewQueueItemID().String()},
			})
		}},
	}
	for _, trigger := range triggers {
		for _, captured := range []runtimeids.SessionID{sessionID, runtimeids.NewSessionID()} {
			m := newProjectedStaticUIModel()
			m.resetPendingWorkRefreshScope(sessionID)
			trigger.apply(m, captured)
			want := !trigger.capturesSession || captured == sessionID
			if got := m.pendingWorkRefresh.inFlight != nil; got != want {
				t.Fatalf("%s refresh in flight = %t, want %t", trigger.name, got, want)
			}
		}
	}
}

func assertPendingWorkTexts(t *testing.T, m *uiModel, want ...string) {
	t.Helper()
	got := m.layout().queuedMessages()
	if len(got) != len(want) {
		t.Fatalf("Pending Work count = %d, want %d", len(got), len(want))
	}
	for index := range want {
		if got[index].Text != want[index] {
			t.Fatalf("Pending Work[%d] = %q, want %q", index, got[index].Text, want[index])
		}
	}
}

func pendingWorkRefreshTestWork(text string) runtimeinput.PendingWork {
	return runtimeinput.PendingWork{Items: []runtimeinput.PendingWorkItem{
		pendingWorkMessageForTest(runtimeinput.PendingWorkLaneSteer, text),
	}}
}
