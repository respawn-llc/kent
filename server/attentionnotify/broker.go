package attentionnotify

import (
	"fmt"
	"sync"
	"time"

	"core/server/internal/broadcast"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/serverapi"

	"google.golang.org/protobuf/types/known/timestamppb"
)

const defaultBufferSize = 2048

type Broker struct {
	publishMu sync.Mutex
	nextSeq   uint64
	events    *broadcast.Broker[*taskpb.AttentionNotificationEvent]
}

type Subscription = broadcast.Subscription[*taskpb.AttentionNotificationEvent]

func NewBroker() *Broker {
	return &Broker{events: broadcast.New[*taskpb.AttentionNotificationEvent](defaultBufferSize)}
}

// Subscribe returns live events. Each event is shared by the subscribers and must be treated as read-only.
func (b *Broker) Subscribe() (*Subscription, error) {
	if b == nil {
		return nil, fmt.Errorf("attention notification stream is unavailable: %w", serverapi.ErrStreamUnavailable)
	}
	return b.events.Subscribe(), nil
}

func (b *Broker) SubscribeWithInbox() (*Subscription, error) {
	if b == nil {
		return nil, fmt.Errorf("attention notification stream is unavailable: %w", serverapi.ErrStreamUnavailable)
	}
	return b.events.SubscribeWithWake(), nil
}

// InvalidateInbox signals membership changes without replaying or displacing an alert.
func (b *Broker) InvalidateInbox() {
	b.publishMu.Lock()
	defer b.publishMu.Unlock()
	b.nextSeq++
	b.events.Wake()
}

func (b *Broker) PublishPending(notification *taskpb.AttentionNotification) error {
	return b.publish(&taskpb.AttentionNotificationEvent{
		Payload: &taskpb.AttentionNotificationEvent_Pending{Pending: notification},
	})
}

func (b *Broker) PublishResolved(sessionID *string, id *taskpb.AttentionNotificationID, occurredAt time.Time) error {
	return b.publish(&taskpb.AttentionNotificationEvent{
		Payload: &taskpb.AttentionNotificationEvent_Resolved{Resolved: &taskpb.ResolvedAttentionNotification{
			Id: id, SessionId: sessionID, OccurredAt: timestamppb.New(occurredAt),
		}},
	})
}

func (b *Broker) PublishSessionNamingFailure(failure *attentionpb.SessionNamingFailure) error {
	return b.publish(&taskpb.AttentionNotificationEvent{
		Payload: &taskpb.AttentionNotificationEvent_SessionNamingFailure{SessionNamingFailure: failure},
	})
}

func (b *Broker) PublishSessionTurnEnd(completion *attentionpb.SessionTurnEnd) error {
	return b.publish(&taskpb.AttentionNotificationEvent{
		Payload: &taskpb.AttentionNotificationEvent_SessionTurnEnd{SessionTurnEnd: completion},
	})
}

func (b *Broker) publish(event *taskpb.AttentionNotificationEvent) error {
	if b == nil {
		return fmt.Errorf("attention notification stream is unavailable: %w", serverapi.ErrStreamUnavailable)
	}
	b.publishMu.Lock()
	defer b.publishMu.Unlock()
	b.nextSeq++
	event.Sequence = b.nextSeq
	return b.events.Publish(event)
}

func (b *Broker) Close(err error) {
	if b != nil {
		b.events.Close(serverapi.NormalizeStreamError(err))
	}
}
