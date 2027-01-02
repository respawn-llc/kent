package attentionnotify

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/serverapi"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestTurnEndReachesAllCurrentSubscribers(t *testing.T) {
	fixture := newBrokerFixture(t)
	global := fixture.subscribe()
	matching := fixture.subscribe()
	if err := fixture.PublishSessionTurnEnd(&attentionpb.SessionTurnEnd{SessionId: "session-1", ProjectId: "project-1"}); err != nil {
		t.Fatal(err)
	}
	first, second := fixture.next(global), fixture.next(matching)
	if first.GetSessionTurnEnd().GetSessionId() != "session-1" || !proto.Equal(first, second) {
		t.Fatalf("turn-end routing = %+v, %+v", first, second)
	}
	fixture.requireNoEvent(fixture.subscribe(), "completion replayed to a later subscriber")
}

func TestBrokerDeliversSameIDHigherRevisionPendingUpdates(t *testing.T) {
	fixture := newBrokerFixture(t)
	sub := fixture.subscribe()
	fixture.publishPending(testQuestionNotification("batch-1", 1))
	fixture.publishPending(testQuestionNotification("batch-1", 2))

	first := fixture.next(sub).GetPending()
	second := fixture.next(sub).GetPending()
	if first.GetId().GetUuid() != "batch-1" || !proto.Equal(first.GetId(), second.GetId()) || first.GetRevision() != 1 || second.GetRevision() != 2 {
		t.Fatalf("pending updates = %+v, %+v; want same question with revisions 1, 2", first, second)
	}
}

func TestBrokerDeliversSessionPromptToAllSubscribers(t *testing.T) {
	fixture := newBrokerFixture(t)
	desktop := fixture.subscribe()
	session := fixture.subscribe()
	fixture.publishPending(testQuestionNotification("prompt-1", 1))
	first, second := fixture.next(desktop), fixture.next(session)
	if first.GetPending().GetTarget().GetSessionPrompt().GetSessionId() != "session-1" || !proto.Equal(first, second) {
		t.Fatalf("prompt delivery = %+v, %+v", first, second)
	}
}

func TestBrokerDeliversScopedResolvedWithoutActiveID(t *testing.T) {
	fixture := newBrokerFixture(t)
	sub := fixture.subscribe()
	approvalID := &taskpb.AttentionNotificationID{Kind: taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_APPROVAL, Value: &taskpb.AttentionNotificationID_Uuid{Uuid: "transition-1"}}
	sessionID := "session-1"
	fixture.publishResolved(&sessionID, approvalID, testTime())
	resolved := fixture.next(sub).GetResolved()
	if !proto.Equal(resolved.GetId(), approvalID) || resolved.GetSessionId() != sessionID {
		t.Fatalf("resolved event = %+v", resolved)
	}
}

func TestBrokerDoesNotReplayEventsToNewSubscriber(t *testing.T) {
	fixture := newBrokerFixture(t)
	fixture.publishPending(testQuestionNotification("batch-1", 1))
	sub := fixture.subscribe()
	fixture.requireNoEvent(sub, "default subscription replayed old event")
}

func TestInboxChangesCoalesceWithoutTakingAnAlertSlot(t *testing.T) {
	fixture := newBrokerFixture(t)
	desktop := fixture.subscribe()
	session := fixture.subscribe()
	inbox, err := fixture.SubscribeWithInbox()
	fixture.noError("SubscribeWithInbox", err)
	for range defaultBufferSize + 1 {
		fixture.InvalidateInbox()
	}
	fixture.publishPending(testQuestionNotification("first", 1))
	delivery, err := inbox.NextOrWake(t.Context())
	event := delivery.Event
	if err != nil || !delivery.Woken || !delivery.HasEvent || event.GetPending() == nil {
		t.Fatalf("coalesced change: event=%+v, changed=%t, err=%v", event, delivery.Woken, err)
	}
	for _, sub := range []*Subscription{desktop, session} {
		if alert, err := sub.NextOrWake(t.Context()); err != nil || alert.Woken || !alert.HasEvent || alert.Event.Sequence != event.Sequence {
			t.Fatalf("unexpected change on alert-only stream: %+v, %t, %v", alert.Event, alert.Woken, err)
		}
	}
	fixture.publishPending(testQuestionNotification("second", 1))
	if next, err := inbox.NextOrWake(t.Context()); err != nil || next.Woken || !next.HasEvent || next.Event.Sequence <= event.Sequence {
		t.Fatalf("expected next alert only: %+v, %t, %v", next.Event, next.Woken, err)
	}
}

func TestBrokerClosesLaggingSubscriberWithStreamGap(t *testing.T) {
	fixture := newBrokerFixture(t)
	sub := fixture.subscribe()
	healthy := fixture.subscribe()
	for seq := 1; seq <= defaultBufferSize+1; seq++ {
		fixture.publishPending(testQuestionNotification("batch", 1))
		if got := fixture.next(healthy).Sequence; got != uint64(seq) {
			t.Fatalf("healthy subscriber received sequence %d, want %d", got, seq)
		}
	}
	fixture.noError("close after overflow", sub.Close())
	for seq := 1; seq <= defaultBufferSize; seq++ {
		if got := fixture.next(sub).Sequence; got != uint64(seq) {
			t.Fatalf("buffered sequence %d, want %d", got, seq)
		}
	}
	_, err := sub.Next(context.Background())
	fixture.requireStreamGap("Next", err)
}

func TestBrokerCanceledWaitAndShutdown(t *testing.T) {
	f := newBrokerFixture(t)
	sub := f.subscribe()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := sub.Next(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wait: %v", err)
	}
	f.publishPending(testQuestionNotification("batch", 1))
	cause := errors.New("publisher failed")
	f.Close(cause)
	f.Close(nil)
	f.next(sub)
	if _, err := sub.Next(t.Context()); !errors.Is(err, cause) || !errors.Is(err, serverapi.ErrStreamFailed) {
		t.Fatalf("shutdown lost its cause: %v", err)
	}
	if _, err := f.subscribe().Next(t.Context()); !errors.Is(err, io.EOF) {
		t.Fatalf("late subscription: %v", err)
	}
	if err := f.PublishPending(testQuestionNotification("later", 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("late publish: %v", err)
	}
}

func TestBrokerConcurrentPublishAndClose(t *testing.T) {
	f := newBrokerFixture(t)
	closing, healthy := f.subscribe(), f.subscribe()
	var wg sync.WaitGroup
	const publishes = 32
	for range publishes {
		wg.Go(func() {
			if err := f.PublishPending(testQuestionNotification("batch", 1)); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if err := closing.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for seq := 1; seq <= publishes; seq++ {
		if got := f.next(healthy).Sequence; got != uint64(seq) {
			t.Fatalf("publication order: got %d, want %d", got, seq)
		}
	}
	for seq := uint64(1); ; seq++ {
		event, err := closing.Next(t.Context())
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || event.Sequence != seq {
			t.Fatalf("closing subscriber: got %d, %v, want prefix through %d", event.Sequence, err, seq)
		}
	}
}

type brokerFixture struct {
	*testing.T
	*Broker
}

func newBrokerFixture(t *testing.T) brokerFixture {
	t.Helper()
	return brokerFixture{T: t, Broker: NewBroker()}
}

func (f brokerFixture) subscribe() *Subscription {
	f.Helper()
	sub, err := f.Subscribe()
	f.noError("Subscribe", err)
	return sub
}

func (f brokerFixture) publishPending(notification *taskpb.AttentionNotification) {
	f.Helper()
	f.noError("PublishPending", f.PublishPending(notification))
}

func (f brokerFixture) publishResolved(sessionID *string, id *taskpb.AttentionNotificationID, occurredAt time.Time) {
	f.Helper()
	f.noError("PublishResolved", f.PublishResolved(sessionID, id, occurredAt))
}

func (f brokerFixture) next(sub *Subscription) *taskpb.AttentionNotificationEvent {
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

func testQuestionNotification(id string, revision uint64) *taskpb.AttentionNotification {
	return &taskpb.AttentionNotification{
		Id:         &taskpb.AttentionNotificationID{Kind: taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION, Value: &taskpb.AttentionNotificationID_Uuid{Uuid: id}},
		OccurredAt: timestamppb.New(testTime()),
		Revision:   revision,
		State: &taskpb.AttentionNotification_Question{Question: &attentionpb.QuestionState{
			Preview:      "question from agent",
			DisplayCount: 2,
		}},
		Target: &taskpb.AttentionNotificationTarget{
			Target: &taskpb.AttentionNotificationTarget_SessionPrompt{SessionPrompt: &taskpb.SessionPromptAttentionTarget{
				ProjectId: "project-1", SessionId: "session-1",
			}},
		},
	}
}

func testTime() time.Time {
	return time.Unix(1, 0).UTC()
}
