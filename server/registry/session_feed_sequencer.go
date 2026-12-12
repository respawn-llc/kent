package registry

import (
	"errors"
	"io"
	"sync"

	"core/server/runtimeactivity"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
)

type sessionFeedSequencer struct {
	mu     sync.Mutex
	closed bool
	// Hydration and publication serialize additions. A subscriber can leave
	// independently, including while another subscriber hydrates.
	subscribers sync.Map // *transcriptSubscription -> struct{}
}

type transcriptHydrationProjectionError struct {
	cause error
}

func (e transcriptHydrationProjectionError) Error() string {
	if e.cause == nil {
		return "transcript hydration projection failed"
	}
	return e.cause.Error()
}

func (e transcriptHydrationProjectionError) Unwrap() error {
	return e.cause
}

func (s *sessionFeedSequencer) HasSubscribers() bool {
	visible := false
	s.subscribers.Range(func(_, _ any) bool {
		visible = true
		return false
	})
	return visible
}

func (s *sessionFeedSequencer) Subscribe(
	build func() (*transcriptpb.Hydration, error),
) (*transcriptSubscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hydration, err := build()
	if err != nil {
		var projectionErr transcriptHydrationProjectionError
		if errors.As(err, &projectionErr) {
			return nil, transcriptProjectionContractError(projectionErr)
		}
		return nil, err
	}
	event := &transcriptpb.Event{Payload: &transcriptpb.Event_Hydration{Hydration: hydration}}
	sub := &transcriptSubscription{ch: make(chan *transcriptpb.Message, transcriptSubscriptionBufferSize), feed: s}
	if s.closed {
		sub.closeWithError(io.EOF)
	} else if err := sub.publish(event); err != nil {
		sub.closeWithError(transcriptPublishError(err))
	} else {
		s.subscribers.Store(sub, struct{}{})
	}
	return sub, nil
}

func (s *sessionFeedSequencer) Publish(events []*transcriptpb.Event) {
	if len(events) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.publishLocked(events)
}

func (s *sessionFeedSequencer) publishLocked(events []*transcriptpb.Event) {
	s.subscribers.Range(func(key, _ any) bool {
		sub := key.(*transcriptSubscription)
		for _, event := range events {
			if err := sub.publish(event); err != nil {
				sub.closeWithError(transcriptPublishError(err))
				break
			}
		}
		return true
	})
}

func (s *sessionFeedSequencer) PublishBuilt(build func() ([]*transcriptpb.Event, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	events, err := build()
	if err != nil {
		return err
	}
	s.publishLocked(events)
	return nil
}

func (s *sessionFeedSequencer) PublishRuntimeReadModel(update *runtimepb.ReadModelUpdate) {
	s.Publish(runtimeReadModelEvents(update))
}

func (s *sessionFeedSequencer) Close(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	// Hydration can allocate a version until it leaves the feed lock.
	update, err := runtimeactivity.BuildFeedSnapshot(runtimeactivity.NextReadModelVersion(sessionID), runtimeactivity.ResolverSnapshot{})
	if err == nil {
		s.publishLocked(runtimeReadModelEvents(update))
	}
	s.closeSubscribersLocked(io.EOF)
	return err
}

func (s *sessionFeedSequencer) closeSubscribersLocked(err error) {
	s.subscribers.Range(func(key, _ any) bool {
		key.(*transcriptSubscription).closeWithError(err)
		return true
	})
}

func (s *sessionFeedSequencer) CloseContractViolation(err error) error {
	if err == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	contractErr := transcriptProjectionContractError(err)
	s.closeSubscribersLocked(contractErr)
	return contractErr
}

func runtimeReadModelEvents(update *runtimepb.ReadModelUpdate) []*transcriptpb.Event {
	event := &transcriptpb.Event{Payload: &transcriptpb.Event_RuntimeReadModelUpdate{RuntimeReadModelUpdate: update}}
	return []*transcriptpb.Event{event}
}
