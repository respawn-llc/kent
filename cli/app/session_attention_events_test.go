package app

import (
	"context"
	"io"
	"testing"

	"core/shared/apicontract"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"google.golang.org/protobuf/types/known/emptypb"
)

type scriptedAttentionBroadcast struct {
	events []*taskpb.AttentionNotificationEvent
}

func (s *scriptedAttentionBroadcast) SubscribeAttentionNotifications(context.Context, *emptypb.Empty) (apicontract.AttentionNotificationSubscription, error) {
	return s, nil
}

func (s *scriptedAttentionBroadcast) Next(context.Context) (*taskpb.AttentionNotificationEvent, error) {
	if len(s.events) == 0 {
		return nil, io.EOF
	}
	event := s.events[0]
	s.events = s.events[1:]
	return event, nil
}

func (*scriptedAttentionBroadcast) Close() error { return nil }

func TestSessionAttentionEventsOnlyReportsTheSelectedSession(t *testing.T) {
	const selected = "selected-session"
	const other = "other-session"
	namingFailure := func(id string) *taskpb.AttentionNotificationEvent {
		return &taskpb.AttentionNotificationEvent{Payload: &taskpb.AttentionNotificationEvent_SessionNamingFailure{
			SessionNamingFailure: &attentionpb.SessionNamingFailure{SessionId: id},
		}}
	}
	turnEnd := func(id string) *taskpb.AttentionNotificationEvent {
		return &taskpb.AttentionNotificationEvent{Payload: &taskpb.AttentionNotificationEvent_SessionTurnEnd{
			SessionTurnEnd: &attentionpb.SessionTurnEnd{SessionId: id},
		}}
	}
	stream := &scriptedAttentionBroadcast{events: []*taskpb.AttentionNotificationEvent{
		namingFailure(other), turnEnd(other), namingFailure(selected), turnEnd(selected),
	}}
	events, stop := startSessionAttentionEvents(t.Context(), selected, stream)
	defer stop()
	failure, ok := <-events
	if !ok || failure.failure.GetSessionId() != selected || failure.turnEnd != nil || failure.err != nil {
		t.Fatalf("first event = %+v, want the selected Session's naming failure", failure)
	}
	turn, ok := <-events
	if !ok || turn.turnEnd.GetSessionId() != selected || turn.failure != nil || turn.err != nil {
		t.Fatalf("second event = %+v, want the selected Session's turn end", turn)
	}
	if extra, ok := <-events; ok {
		t.Fatalf("unexpected additional event: %+v", extra)
	}
}
