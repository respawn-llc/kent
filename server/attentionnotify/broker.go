package attentionnotify

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"core/shared/clientui"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	"core/shared/serverapi"
	"core/shared/textutil"
)

const defaultBufferSize = 64

type Broker struct {
	mu          sync.Mutex
	nextSeq     uint64
	bufferSize  int
	closed      bool
	subscribers map[*Subscription]struct{}
}

type Subscription struct {
	sessionID *string
	ch        chan clientui.AttentionNotificationEvent
	inbox     chan struct{}
	broker    *Broker
	err       error
}

type Option func(*Broker)

func WithBufferSize(size int) Option {
	return func(b *Broker) {
		if size > 0 {
			b.bufferSize = size
		}
	}
}

func NewBroker(options ...Option) *Broker {
	broker := &Broker{
		bufferSize:  defaultBufferSize,
		subscribers: map[*Subscription]struct{}{},
	}
	for _, option := range options {
		if option != nil {
			option(broker)
		}
	}
	return broker
}

func (b *Broker) SubscribeDesktop() (*Subscription, error) {
	return b.subscribe(nil, nil)
}

func (b *Broker) SubscribeDesktopWithInbox() (*Subscription, error) {
	return b.subscribe(nil, make(chan struct{}, 1))
}

func (b *Broker) SubscribeSession(sessionID string) (*Subscription, error) {
	return b.subscribe(&sessionID, nil)
}

func (b *Broker) subscribe(sessionID *string, inbox chan struct{}) (*Subscription, error) {
	if b == nil {
		return nil, fmt.Errorf("attention notification stream is unavailable: %w", serverapi.ErrStreamUnavailable)
	}
	sub := &Subscription{broker: b, sessionID: sessionID, inbox: inbox, ch: make(chan clientui.AttentionNotificationEvent, b.bufferSize)}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.subscribers[sub] = struct{}{}
	if b.closed {
		b.closeLocked(sub, io.EOF)
	}
	return sub, nil
}

// InvalidateInbox coalesces changes that do not publish an alert. The wake-up
// has its own slot so it cannot displace an ordered notification.
func (b *Broker) InvalidateInbox() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nextSeq++
	for sub := range b.subscribers {
		if sub.inbox != nil {
			select {
			case sub.inbox <- struct{}{}:
			default:
			}
		}
	}
}

func (b *Broker) PublishPending(notification clientui.AttentionNotification) error {
	event := clientui.AttentionNotificationEvent{
		Type:    clientui.AttentionNotificationEventPending,
		Pending: &notification,
	}
	return b.publish(promptDeliverySession(notification.ID.Kind, textutil.OptionalExactString(notification.Target.SessionID)), event)
}

func (b *Broker) PublishResolved(sessionID *string, id clientui.AttentionNotificationID, occurredAt time.Time) error {
	event := clientui.AttentionNotificationEvent{
		Type:       clientui.AttentionNotificationEventResolved,
		ID:         &id,
		OccurredAt: &occurredAt,
	}
	return b.publish(promptDeliverySession(id.Kind, sessionID), event)
}

func promptDeliverySession(kind clientui.AttentionNotificationKind, sessionID *string) *string {
	switch kind {
	case clientui.AttentionNotificationKindQuestion, clientui.AttentionNotificationKindApproval:
		return sessionID
	default:
		return nil
	}
}

func (b *Broker) PublishSessionNamingFailure(failure *attentionpb.SessionNamingFailure) error {
	event := clientui.AttentionNotificationEvent{Type: clientui.AttentionNotificationEventSessionNamingFailure, SessionNamingFailure: failure}
	return b.publish(textutil.OptionalExactString(failure.SessionId), event)
}

func (b *Broker) PublishSessionTurnEnd(completion *attentionpb.SessionTurnEnd) error {
	event := clientui.AttentionNotificationEvent{Type: clientui.AttentionNotificationEventSessionTurnEnd, SessionTurnEnd: completion}
	return b.publish(textutil.OptionalExactString(completion.SessionId), event)
}

func (b *Broker) publish(sessionID *string, event clientui.AttentionNotificationEvent) error {
	if b == nil {
		return fmt.Errorf("attention notification stream is unavailable: %w", serverapi.ErrStreamUnavailable)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return io.EOF
	}
	b.nextSeq++
	event.Sequence = b.nextSeq
	for sub := range b.subscribers {
		if sub.sessionID != nil && (sessionID == nil || *sub.sessionID != *sessionID) {
			continue
		}
		select {
		case sub.ch <- event:
		default:
			b.closeLocked(sub, serverapi.ErrStreamGap)
		}
	}
	return nil
}

func (b *Broker) Close(err error) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	for sub := range b.subscribers {
		b.closeLocked(sub, err)
	}
}

func (b *Broker) closeLocked(sub *Subscription, err error) {
	if _, active := b.subscribers[sub]; active {
		delete(b.subscribers, sub)
		sub.err = err
		close(sub.ch)
	}
}

func (s *Subscription) Next(ctx context.Context) (clientui.AttentionNotificationEvent, error) {
	for {
		alert, _, err := s.NextOrInboxChange(ctx)
		if err != nil {
			return clientui.AttentionNotificationEvent{}, err
		}
		if alert != nil {
			return *alert, nil
		}
	}
}

// NextOrInboxChange returns a coalesced change with any queued alert. With no
// queued alert the caller only refreshes its snapshot.
func (s *Subscription) NextOrInboxChange(ctx context.Context) (*clientui.AttentionNotificationEvent, bool, error) {
	if s == nil {
		return nil, false, io.EOF
	}
	var event clientui.AttentionNotificationEvent
	var ok, changed bool
	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case event, ok = <-s.ch:
		select {
		case <-s.inbox:
			changed = true
		default:
		}
	case <-s.inbox:
		changed = true
		select {
		case event, ok = <-s.ch:
		default:
			return nil, true, nil
		}
	}
	if ok {
		return &event, changed, nil
	}
	if s.err != nil {
		return nil, false, serverapi.NormalizeStreamError(s.err)
	}
	return nil, false, io.EOF
}

func (s *Subscription) Close() error {
	if s == nil {
		return nil
	}
	s.broker.mu.Lock()
	s.broker.closeLocked(s, io.EOF)
	s.broker.mu.Unlock()
	return nil
}
