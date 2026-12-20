package attentionnotify

import (
	"context"
	"errors"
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
	nextID      uint64
	nextSeq     uint64
	bufferSize  int
	closed      bool
	subscribers map[uint64]*Subscription
}

type Subscription struct {
	sessionID *string
	ch        chan clientui.AttentionNotificationEvent
	onClose   func()

	mu   sync.Mutex
	err  error
	done bool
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
		subscribers: map[uint64]*Subscription{},
	}
	for _, option := range options {
		if option != nil {
			option(broker)
		}
	}
	return broker
}

func (b *Broker) SubscribeDesktop() (*Subscription, error) {
	return b.subscribe(nil)
}

func (b *Broker) SubscribeSession(sessionID string) (*Subscription, error) {
	return b.subscribe(&sessionID)
}

func (b *Broker) subscribe(sessionID *string) (*Subscription, error) {
	if b == nil {
		return nil, fmt.Errorf("attention notification stream is unavailable: %w", serverapi.ErrStreamUnavailable)
	}
	sub := &Subscription{sessionID: sessionID, ch: make(chan clientui.AttentionNotificationEvent, b.bufferSize)}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		sub.closeWithError(io.EOF)
		return sub, nil
	}
	id := b.nextID
	b.nextID++
	sub.onClose = func() {
		b.mu.Lock()
		delete(b.subscribers, id)
		b.mu.Unlock()
	}
	b.subscribers[id] = sub
	b.mu.Unlock()
	return sub, nil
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
	if b.closed {
		b.mu.Unlock()
		return io.EOF
	}
	b.nextSeq++
	event.Sequence = b.nextSeq
	subs := make([]*Subscription, 0, len(b.subscribers))
	for _, sub := range b.subscribers {
		if sub.sessionID == nil || (sessionID != nil && *sub.sessionID == *sessionID) {
			subs = append(subs, sub)
		}
	}
	b.mu.Unlock()
	for _, sub := range subs {
		if !sub.publish(event) {
			sub.closeWithError(serverapi.ErrStreamGap)
		}
	}
	return nil
}

func (b *Broker) Close(err error) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	subs := make([]*Subscription, 0, len(b.subscribers))
	for id, sub := range b.subscribers {
		subs = append(subs, sub)
		delete(b.subscribers, id)
	}
	b.mu.Unlock()
	for _, sub := range subs {
		sub.closeWithError(err)
	}
}

func (s *Subscription) publish(event clientui.AttentionNotificationEvent) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return false
	}
	select {
	case s.ch <- event:
		return true
	default:
		return false
	}
}

func (s *Subscription) Next(ctx context.Context) (clientui.AttentionNotificationEvent, error) {
	if s == nil {
		return clientui.AttentionNotificationEvent{}, io.EOF
	}
	select {
	case <-ctx.Done():
		return clientui.AttentionNotificationEvent{}, ctx.Err()
	case event, ok := <-s.ch:
		if ok {
			return event, nil
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.err != nil {
			return clientui.AttentionNotificationEvent{}, serverapi.NormalizeStreamError(s.err)
		}
		return clientui.AttentionNotificationEvent{}, io.EOF
	}
}

func (s *Subscription) Close() error {
	if s == nil {
		return nil
	}
	s.closeWithError(io.EOF)
	return nil
}

func (s *Subscription) closeWithError(err error) {
	if s == nil {
		return
	}
	var onClose func()
	s.mu.Lock()
	if s.done {
		s.mu.Unlock()
		return
	}
	s.done = true
	s.err = err
	close(s.ch)
	onClose = s.onClose
	s.mu.Unlock()
	if onClose != nil {
		onClose()
	}
}

var ErrBatchNotFound = errors.New("question batch is not registered")
