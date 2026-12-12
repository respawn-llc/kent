package attentionnotify

import (
	"context"
	"errors"
	"testing"
	"time"

	"core/shared/clientui"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/textutil"
)

func TestTurnEndReachesGlobalAndMatchingSessionOnly(t *testing.T) {
	fixture := newBrokerFixture(t)
	global := fixture.subscribeDesktop()
	matching := fixture.subscribeSession("session-1")
	other := fixture.subscribeSession("session-2")
	if err := fixture.PublishSessionTurnEnd(&attentionpb.SessionTurnEnd{SessionId: "session-1", ProjectId: "project-1"}); err != nil {
		t.Fatal(err)
	}
	first, second := fixture.next(global), fixture.next(matching)
	if first.Type != clientui.AttentionNotificationEventSessionTurnEnd || first.SessionTurnEnd == nil ||
		second.Sequence != first.Sequence || second.SessionTurnEnd.SessionId != "session-1" {
		t.Fatalf("turn-end routing = %+v, %+v", first, second)
	}
	fixture.requireNoEvent(other, "another Session received completion")
	fixture.requireNoEvent(fixture.subscribeDesktop(), "completion replayed to a later subscriber")
}

func TestBrokerDeliversWorkflowOnlyAttentionToDesktop(t *testing.T) {
	const sessionID = "session-1"
	approval := clientui.AttentionNotification{
		ID:               attentionNotificationID(clientui.AttentionNotificationKindWorkflowApproval, "approval-1"),
		WorkflowApproval: &clientui.AttentionNotificationWorkflowApprovalState{},
	}
	interrupted := clientui.AttentionNotification{
		ID:                     attentionNotificationID(clientui.AttentionNotificationKindInterruptedCurrentNode, "task-1:node-1"),
		InterruptedCurrentNode: &clientui.AttentionNotificationInterruptedCurrentNodeState{},
	}
	for _, test := range []struct {
		name         string
		session      *string
		focus        clientui.AttentionNotificationTaskDetailFocus
		notification clientui.AttentionNotification
	}{
		{
			name: "approval without Session", notification: approval,
			focus: clientui.AttentionNotificationTaskDetailFocus{Kind: clientui.AttentionNotificationFocusApproval, ApprovalID: "approval-1"},
		},
		{
			name: "approval with Session", session: textutil.Value(sessionID), notification: approval,
			focus: clientui.AttentionNotificationTaskDetailFocus{Kind: clientui.AttentionNotificationFocusApproval, ApprovalID: "approval-1"},
		},
		{
			name: "interrupted node with Session", session: textutil.Value(sessionID), notification: interrupted,
			focus: clientui.AttentionNotificationTaskDetailFocus{Kind: clientui.AttentionNotificationFocusInterruptedCurrentNode},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newBrokerFixture(t)
			sub := fixture.subscribeDesktop()
			session := fixture.subscribeSession(sessionID)
			workflowID := runtimeids.NewWorkflowID()
			notification := test.notification
			notification.OccurredAt = testTime()
			notification.Revision = 1
			notification.Target = clientui.AttentionNotificationTarget{
				Kind: clientui.AttentionNotificationTargetWorkflowTask, WorkflowID: &workflowID,
				TaskID: "task-1", CurrentNodeID: textutil.Value("node-1"), Focus: &test.focus,
			}
			if test.session != nil {
				notification.Target.SessionID = *test.session
			}
			fixture.publishPending(notification)
			pending := fixture.next(sub)
			if pending.Sequence != 1 || pending.Type != clientui.AttentionNotificationEventPending || pending.Pending == nil {
				t.Fatalf("pending event = %+v", pending)
			}
			if pending.Pending.Target.Kind != notification.Target.Kind || pending.Pending.Target.SessionID != notification.Target.SessionID {
				t.Fatalf("pending target = %+v", pending.Pending.Target)
			}
			fixture.publishResolved(test.session, notification.ID, testTime().Add(time.Second))
			resolved := fixture.next(sub)
			if resolved.Sequence != 2 || resolved.Type != clientui.AttentionNotificationEventResolved || !attentionNotificationEventIDMatches(resolved, notification.ID) || resolved.Pending != nil {
				t.Fatalf("resolved event = %+v", resolved)
			}
			fixture.requireNoEvent(session, "Session received Workflow-only attention")
		})
	}
}

func TestBrokerDeliversSameIDHigherRevisionPendingUpdates(t *testing.T) {
	fixture := newBrokerFixture(t)
	sub := fixture.subscribeDesktop()
	fixture.publishPending(testQuestionNotification("batch-1", 1))
	fixture.publishPending(testQuestionNotification("batch-1", 2))

	first := fixture.next(sub)
	second := fixture.next(sub)
	expectedID := attentionNotificationID(clientui.AttentionNotificationKindQuestion, "batch-1")
	if first.Pending.ID != expectedID || first.Pending.Revision != 1 || second.Pending.ID != expectedID || second.Pending.Revision != 2 {
		t.Fatalf("pending updates = %+v, %+v; want ID %+v with revisions 1, 2", first.Pending, second.Pending, expectedID)
	}
}

func TestBrokerDeliversSessionPromptToDesktopRoot(t *testing.T) {
	fixture := newBrokerFixture(t)
	desktop := fixture.subscribeDesktop()
	session := fixture.subscribeSession("session-1")
	fixture.publishPending(testSessionPromptNotification("prompt-1"))
	if event := fixture.next(desktop); event.Pending.Target.Kind != clientui.AttentionNotificationTargetSessionPrompt {
		t.Fatalf("desktop target = %+v", event.Pending.Target)
	}
	if event := fixture.next(session); event.Pending.Target.Kind != clientui.AttentionNotificationTargetSessionPrompt {
		t.Fatalf("session target = %+v", event.Pending.Target)
	}
}

func TestBrokerSessionRouteReceivesMatchingTaskDetailEvents(t *testing.T) {
	fixture := newBrokerFixture(t)
	matching := fixture.subscribeSession("session-1")
	other := fixture.subscribeSession("session-2")
	notification := testQuestionNotification("batch-1", 1)
	fixture.publishPending(notification)
	if event := fixture.next(matching); event.Pending == nil || event.Pending.ID != notification.ID {
		t.Fatalf("matching event = %+v", event)
	}
	fixture.publishResolved(&notification.Target.SessionID, notification.ID, testTime())
	if event := fixture.next(matching); event.Type != clientui.AttentionNotificationEventResolved || !attentionNotificationEventIDMatches(event, notification.ID) {
		t.Fatalf("matching resolution = %+v", event)
	}
	fixture.requireNoEvent(other, "wrong session received event")
}

func TestBrokerDeliversScopedResolvedWithoutActiveID(t *testing.T) {
	fixture := newBrokerFixture(t)
	sub := fixture.subscribeDesktop()
	approvalID := attentionNotificationID(clientui.AttentionNotificationKindApproval, "transition-1")
	sessionID := "session-1"
	fixture.publishResolved(&sessionID, approvalID, testTime())
	event := fixture.next(sub)
	if event.Type != clientui.AttentionNotificationEventResolved || !attentionNotificationEventIDMatches(event, approvalID) {
		t.Fatalf("resolved event = %+v", event)
	}
}

func TestBrokerDoesNotReplayEventsToNewSubscriber(t *testing.T) {
	fixture := newBrokerFixture(t)
	fixture.publishPending(testQuestionNotification("batch-1", 1))
	sub := fixture.subscribeDesktop()
	fixture.requireNoEvent(sub, "default subscription replayed old event")
}

func TestBrokerClosesLaggingSubscriberWithStreamGap(t *testing.T) {
	fixture := newBrokerFixture(t, WithBufferSize(1))
	sub := fixture.subscribeDesktop()
	fixture.publishPending(testQuestionNotification("batch-1", 1))
	fixture.publishPending(testQuestionNotification("batch-2", 1))
	_ = fixture.next(sub)
	_, err := sub.Next(context.Background())
	fixture.requireStreamGap("Next", err)
}

func TestQuestionBatchTrackerPublishesOncePerBatchAndResolvesAfterClears(t *testing.T) {
	fixture := newBrokerFixture(t)
	sub := fixture.subscribeDesktop()
	tracker, batch := fixture.questionBatch()
	session := fixture.subscribeSession(batch.Target.SessionID)
	fixture.noError("Prepare", tracker.Prepare(batch))
	fixture.noError("MarkMaterialized ask-1", tracker.MarkMaterialized(batch.StepID, "ask-1"))
	first := fixture.next(sub)
	if event := fixture.next(session); event.Sequence != first.Sequence {
		t.Fatalf("Session pending event = %+v, want sequence %d", event, first.Sequence)
	}
	if first.Pending.Question.DisplayCount != 2 {
		t.Fatalf("first question state = %+v", first.Pending.Question)
	}
	if first.Pending.Question.Preview != "question from agent" {
		t.Fatalf("first preview = %q", first.Pending.Question.Preview)
	}
	batch.Preview = "later question from agent"
	fixture.noError("Prepare emitted batch update", tracker.Prepare(batch))
	fixture.noError("MarkMaterialized ask-2", tracker.MarkMaterialized(batch.StepID, "ask-2"))
	fixture.requireNoEvent(sub, "second materialized ask redelivered batch attention")
	fixture.noError("MarkDurablyCleared ask-1", tracker.MarkDurablyCleared(batch.StepID, "ask-1"))
	fixture.noError("MarkDurablyCleared ask-2", tracker.MarkDurablyCleared(batch.StepID, "ask-2"))
	resolved := fixture.next(sub)
	if resolved.Type != clientui.AttentionNotificationEventResolved || !attentionNotificationEventIDMatches(resolved, attentionNotificationID(clientui.AttentionNotificationKindQuestion, batch.StepID)) {
		t.Fatalf("resolved event = %+v", resolved)
	}
	if event := fixture.next(session); event.Sequence != resolved.Sequence {
		t.Fatalf("Session resolved event = %+v, want sequence %d", event, resolved.Sequence)
	}
	if err := tracker.MarkMaterialized(batch.StepID, "ask-1"); !errors.Is(err, ErrBatchNotFound) {
		t.Fatalf("MarkMaterialized after resolved = %v, want ErrBatchNotFound", err)
	}
}

func TestQuestionBatchTrackerResolvesWithoutRepublishingWhenAskSkipped(t *testing.T) {
	fixture := newBrokerFixture(t)
	sub := fixture.subscribeDesktop()
	tracker, batch := fixture.questionBatch()
	fixture.noError("Prepare", tracker.Prepare(batch))
	fixture.noError("MarkMaterialized ask-1", tracker.MarkMaterialized(batch.StepID, "ask-1"))
	_ = fixture.next(sub)
	fixture.noError("MarkSkipped ask-2", tracker.MarkSkipped(batch.StepID, "ask-2"))
	fixture.requireNoEvent(sub, "skipped ask published duplicate pending attention")
	fixture.noError("MarkDurablyCleared ask-1", tracker.MarkDurablyCleared(batch.StepID, "ask-1"))
	resolved := fixture.next(sub)
	if resolved.Type != clientui.AttentionNotificationEventResolved || !attentionNotificationEventIDMatches(resolved, attentionNotificationID(clientui.AttentionNotificationKindQuestion, batch.StepID)) {
		t.Fatalf("resolved event = %+v", resolved)
	}
}

type brokerFixture struct {
	*testing.T
	*Broker
}

func newBrokerFixture(t *testing.T, options ...Option) brokerFixture {
	t.Helper()
	return brokerFixture{T: t, Broker: NewBroker(options...)}
}

func (f brokerFixture) subscribeDesktop() *Subscription {
	f.Helper()
	sub, err := f.SubscribeDesktop()
	f.noError("SubscribeDesktop", err)
	return sub
}

func (f brokerFixture) subscribeSession(sessionID string) *Subscription {
	f.Helper()
	sub, err := f.SubscribeSession(sessionID)
	f.noError("SubscribeSession", err)
	return sub
}

func (f brokerFixture) publishPending(notification clientui.AttentionNotification) {
	f.Helper()
	f.noError("PublishPending", f.PublishPending(notification))
}

func (f brokerFixture) publishResolved(sessionID *string, id clientui.AttentionNotificationID, occurredAt time.Time) {
	f.Helper()
	f.noError("PublishResolved", f.PublishResolved(sessionID, id, occurredAt))
}

func (f brokerFixture) next(sub *Subscription) clientui.AttentionNotificationEvent {
	f.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	event, err := sub.Next(ctx)
	f.noError("Next", err)
	return event
}

func (f brokerFixture) requireNoEvent(sub *Subscription, failure string) {
	f.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	event, err := sub.Next(ctx)
	if err == nil {
		f.Fatalf("%s: %+v", failure, event)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		f.Fatalf("%s: Next error = %v, want context deadline", failure, err)
	}
}

func (f brokerFixture) requireStreamGap(operation string, err error) {
	f.Helper()
	if !errors.Is(err, serverapi.ErrStreamGap) {
		f.Fatalf("%s error = %v, want ErrStreamGap", operation, err)
	}
}

func (f brokerFixture) noError(operation string, err error) {
	f.Helper()
	if err != nil {
		f.Fatalf("%s: %v", operation, err)
	}
}

func (f brokerFixture) questionBatch() (*QuestionBatchTracker, QuestionBatch) {
	return NewQuestionBatchTracker(f.Broker), QuestionBatch{
		StepID:         "22222222-2222-4222-8222-222222222222",
		Target:         testQuestionTarget(),
		Preview:        "question from agent",
		PreparedAskIDs: []string{"ask-1", "ask-2"},
		OccurredAt:     testTime(),
	}
}

func attentionNotificationID(kind clientui.AttentionNotificationKind, uuid string) clientui.AttentionNotificationID {
	return clientui.AttentionNotificationID{Kind: kind, UUID: uuid}
}

func attentionNotificationEventIDMatches(event clientui.AttentionNotificationEvent, id clientui.AttentionNotificationID) bool {
	return event.ID != nil && *event.ID == id
}

func testQuestionNotification(id string, revision uint64) clientui.AttentionNotification {
	return clientui.AttentionNotification{
		ID:         attentionNotificationID(clientui.AttentionNotificationKindQuestion, id),
		OccurredAt: testTime(),
		Revision:   revision,
		Question: &clientui.AttentionNotificationQuestionState{
			Preview:      "question from agent",
			DisplayCount: 2,
		},
		Target: testQuestionTarget(),
	}
}

func testSessionPromptNotification(id string) clientui.AttentionNotification {
	return clientui.AttentionNotification{
		ID:         attentionNotificationID(clientui.AttentionNotificationKindQuestion, id),
		OccurredAt: testTime(),
		Revision:   1,
		Target: clientui.AttentionNotificationTarget{
			Kind:      clientui.AttentionNotificationTargetSessionPrompt,
			ProjectID: "project-1",
			SessionID: "session-1",
		},
		Question: &clientui.AttentionNotificationQuestionState{
			Preview:      "question from agent",
			DisplayCount: 1,
		},
	}
}

func testQuestionTarget() clientui.AttentionNotificationTarget {
	workflowID := runtimeids.NewWorkflowID()
	return clientui.AttentionNotificationTarget{
		Kind:        clientui.AttentionNotificationTargetWorkflowTask,
		WorkflowID:  &workflowID,
		TaskID:      "task-1",
		TaskShortID: "KT-1",
		SessionID:   "session-1",
		Focus: &clientui.AttentionNotificationTaskDetailFocus{
			Kind:   clientui.AttentionNotificationFocusQuestion,
			AskIDs: []string{"ask-1", "ask-2"},
		},
	}
}

func testTime() time.Time {
	return time.Unix(1, 0).UTC()
}
