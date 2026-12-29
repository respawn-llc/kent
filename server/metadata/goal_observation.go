package metadata

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"

	"core/server/goalview"
	"core/server/sessionstore"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/serverapi"
	"google.golang.org/protobuf/proto"
)

const goalObservationBufferSize = 64

type goalObservationBroker struct {
	mu       sync.Mutex
	sessions map[string]map[*goalObservationSubscription]struct{}
}

type goalObservationSubscription struct {
	broker    *goalObservationBroker
	sessionID string
	ch        chan *runtimepb.GoalObservation
	done      chan struct{}
	err       error
	sequence  uint64
	last      *runtimepb.GoalProjection
}

func newGoalObservationBroker() *goalObservationBroker {
	return &goalObservationBroker{sessions: make(map[string]map[*goalObservationSubscription]struct{})}
}

func (s *Store) SubscribeGoalObservation(
	ctx context.Context,
	req *runtimepb.GoalObserveRequest,
) (serverapi.GoalObservationSubscription, error) {
	if s == nil {
		return nil, errors.New("metadata store is required")
	}
	sessionID, err := s.ResolveSessionTarget(ctx, req.SessionId)
	if err != nil {
		return nil, err
	}
	record, err := session.ResolvePersistedSessionRecord(ctx, s, sessionID.String())
	if err != nil {
		return nil, err
	}
	status, err := goalProjection(record.Meta)
	if err != nil {
		return nil, err
	}
	return s.goalObservations.subscribe(sessionID.String(), status), nil
}

func goalProjection(meta *session.Meta) (*runtimepb.GoalProjection, error) {
	availability, err := session.GoalAvailabilityFromMeta(*meta)
	if err != nil {
		return &runtimepb.GoalProjection{}, err
	}
	projectedAvailability := goalview.AvailabilityFromSession(availability)
	goal, err := goalview.CoreFromSessionState(meta.Goal)
	if err != nil {
		return nil, err
	}
	return &runtimepb.GoalProjection{
		Goal:         goal,
		Availability: &projectedAvailability,
	}, nil
}

func (b *goalObservationBroker) subscribe(
	sessionID string,
	status *runtimepb.GoalProjection,
) *goalObservationSubscription {
	b.mu.Lock()
	defer b.mu.Unlock()
	subscription := &goalObservationSubscription{
		broker:    b,
		sessionID: sessionID,
		ch:        make(chan *runtimepb.GoalObservation, goalObservationBufferSize),
		done:      make(chan struct{}),
		sequence:  1,
		last:      cloneGoalProjection(status),
	}
	subscription.ch <- &runtimepb.GoalObservation{
		Sequence: 1,
		Kind:     runtimepb.GoalObservationKind_GOAL_OBSERVATION_KIND_HYDRATION,
		Status:   cloneGoalProjection(status),
	}
	subscribers := b.sessions[sessionID]
	if subscribers == nil {
		subscribers = make(map[*goalObservationSubscription]struct{})
		b.sessions[sessionID] = subscribers
	}
	subscribers[subscription] = struct{}{}
	return subscription
}

func (b *goalObservationBroker) publish(sessionID string, status *runtimepb.GoalProjection) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for subscription := range b.sessions[strings.TrimSpace(sessionID)] {
		if proto.Equal(subscription.last, status) {
			continue
		}
		subscription.sequence++
		message := &runtimepb.GoalObservation{
			Sequence: subscription.sequence,
			Kind:     runtimepb.GoalObservationKind_GOAL_OBSERVATION_KIND_UPDATE,
			Status:   cloneGoalProjection(status),
		}
		select {
		case subscription.ch <- message:
			subscription.last = cloneGoalProjection(status)
		default:
			b.closeLocked(subscription, errors.New("Goal observation subscriber is too slow"))
		}
	}
}

func (b *goalObservationBroker) closeLocked(subscription *goalObservationSubscription, err error) {
	subscribers := b.sessions[subscription.sessionID]
	if _, active := subscribers[subscription]; !active {
		return
	}
	delete(subscribers, subscription)
	if len(subscribers) == 0 {
		delete(b.sessions, subscription.sessionID)
	}
	subscription.err = err
	close(subscription.done)
}

func (s *goalObservationSubscription) Next(ctx context.Context) (*runtimepb.GoalObservation, error) {
	if s == nil {
		return &runtimepb.GoalObservation{}, io.EOF
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case message := <-s.ch:
		return message, nil
	case <-s.done:
		return &runtimepb.GoalObservation{}, s.err
	case <-ctx.Done():
		return &runtimepb.GoalObservation{}, context.Cause(ctx)
	}
}

func (s *goalObservationSubscription) Close() error {
	if s == nil {
		return nil
	}
	s.broker.mu.Lock()
	s.broker.closeLocked(s, io.EOF)
	s.broker.mu.Unlock()
	return nil
}

func cloneGoalProjection(input *runtimepb.GoalProjection) *runtimepb.GoalProjection {
	return proto.Clone(input).(*runtimepb.GoalProjection)
}
