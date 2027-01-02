// Package broadcast delivers live events to independent bounded readers.
package broadcast

import (
	"context"
	"io"
	"sync"

	"core/shared/serverapi"
)

type Broker[T any] struct {
	mu       sync.Mutex
	capacity int
	readers  map[*Subscription[T]]struct{}
}

type Subscription[T any] struct {
	owner  *Broker[T]
	events chan T
	wake   chan struct{}
	err    error
}

func New[T any](capacity int) *Broker[T] {
	return &Broker[T]{capacity: capacity, readers: make(map[*Subscription[T]]struct{})}
}

func (b *Broker[T]) Subscribe() *Subscription[T] { return b.subscribe(nil) }

// SubscribeWithWake reserves one coalescing signal slot outside the event queue.
func (b *Broker[T]) SubscribeWithWake() *Subscription[T] { return b.subscribe(make(chan struct{}, 1)) }

func (b *Broker[T]) Wake() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for s := range b.readers {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

func (b *Broker[T]) subscribe(wake chan struct{}) *Subscription[T] {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := &Subscription[T]{owner: b, wake: wake, events: make(chan T, b.capacity)}
	if b.readers == nil {
		s.err = io.EOF
		close(s.events)
	} else {
		b.readers[s] = struct{}{}
	}
	return s
}

func (b *Broker[T]) Publish(event T) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.readers == nil {
		return io.EOF
	}
	for s := range b.readers {
		select {
		case s.events <- event:
		default:
			s.finishLocked(serverapi.ErrStreamGap)
		}
	}
	return nil
}

func (b *Broker[T]) Close(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil {
		err = io.EOF
	}
	for s := range b.readers {
		s.finishLocked(err)
	}
	b.readers = nil
}

func (s *Subscription[T]) finishLocked(err error) {
	if _, active := s.owner.readers[s]; active {
		delete(s.owner.readers, s)
		s.err = err
		close(s.events)
	}
}

func (s *Subscription[T]) Next(ctx context.Context) (T, error) {
	delivery, err := s.next(ctx, false)
	return delivery.Event, err
}

// Delivery keeps a coalesced wake separate from the event payload. Both
// can be present when an event and a wake were queued together.
type Delivery[T any] struct {
	Event    T
	HasEvent bool
	Woken    bool
}

func (s *Subscription[T]) NextOrWake(ctx context.Context) (Delivery[T], error) {
	return s.next(ctx, true)
}

func (s *Subscription[T]) next(ctx context.Context, withWake bool) (Delivery[T], error) {
	var d Delivery[T]
	if s == nil {
		return d, io.EOF
	}
	var wake <-chan struct{}
	if withWake {
		wake = s.wake
	}
	select {
	case <-ctx.Done():
		return d, ctx.Err()
	case d.Event, d.HasEvent = <-s.events:
		select {
		case <-wake:
			d.Woken = true
		default:
		}
	case <-wake:
		d.Woken = true
		select {
		case d.Event, d.HasEvent = <-s.events:
		default:
			return d, nil
		}
	}
	if !d.HasEvent {
		return d, s.err
	}
	return d, nil
}

func (s *Subscription[T]) Close() error {
	if s != nil {
		s.owner.mu.Lock()
		s.finishLocked(io.EOF)
		s.owner.mu.Unlock()
	}
	return nil
}
