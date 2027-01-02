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
	err    error
}

func New[T any](capacity int) *Broker[T] {
	return &Broker[T]{capacity: capacity, readers: make(map[*Subscription[T]]struct{})}
}

func (b *Broker[T]) Subscribe() *Subscription[T] {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := &Subscription[T]{owner: b, events: make(chan T, b.capacity)}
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
	var zero T
	if s == nil {
		return zero, io.EOF
	}
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case event, ok := <-s.events:
		if !ok {
			// Receiving the closed channel observes the terminal error.
			return zero, s.err
		}
		return event, nil
	}
}

func (s *Subscription[T]) Close() error {
	if s != nil {
		s.owner.mu.Lock()
		s.finishLocked(io.EOF)
		s.owner.mu.Unlock()
	}
	return nil
}
