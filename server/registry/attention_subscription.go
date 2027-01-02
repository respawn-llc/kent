package registry

import (
	"context"
	"errors"
	"log/slog"

	"core/server/attentionnotify"
	"core/server/sessionruntime"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
)

// An opted-in Desktop stream interleaves count snapshots with live alerts.
// Its sequence includes both kinds of frames. The single stream reader runs
// projection work outside the broker and never delays a publishing Runtime.
type inboxSubscription struct {
	*attentionnotify.Subscription
	registry *RuntimeRegistry
	sequence uint64
	last     *uint32
	refresh  bool
}

func (s *inboxSubscription) Next(ctx context.Context) (*taskpb.AttentionNotificationEvent, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if s.refresh {
			event, err := s.snapshot(ctx)
			if err != nil {
				return nil, err
			}
			s.refresh = false
			if event != nil {
				return event, nil
			}
		}
		delivery, err := s.NextOrWake(ctx)
		if err != nil {
			return nil, err
		}
		if !delivery.HasEvent {
			s.refresh = true
			continue
		}
		alert := delivery.Event
		s.refresh = delivery.Woken || alert.GetPending() != nil || alert.GetResolved() != nil
		// Alerts retain their identities across reconnects. A broker change
		// reserves room for an updated count even when it has no alert.
		s.sequence = alert.Sequence * 2
		return &taskpb.AttentionNotificationEvent{Sequence: s.sequence, Payload: alert.Payload}, nil
	}
}

func (s *inboxSubscription) snapshot(ctx context.Context) (*taskpb.AttentionNotificationEvent, error) {
	count, err := s.registry.inboxTaskCount(ctx)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var busy *sessionruntime.WorkflowTaskSnapshotBusyError
	if errors.As(err, &busy) {
		s.registry.refreshInboxAfterRelease(busy)
		return nil, nil
	}
	if err != nil {
		// Keep the last badge and continue delivering alerts. The next
		// change or subscription will request a fresh projection.
		slog.Warn("Inbox Task count unavailable", "error", err)
		return nil, nil
	}
	if s.last != nil && *s.last == count {
		return nil, nil
	}
	s.last = &count
	s.sequence++
	return &taskpb.AttentionNotificationEvent{
		Sequence: s.sequence,
		Payload:  &taskpb.AttentionNotificationEvent_InboxTaskCount{InboxTaskCount: count},
	}, nil
}

// One waiter covers all subscribers. Keep the stream free to deliver
// alerts while the owner finishes, then wake the count readers once.
func (r *RuntimeRegistry) refreshInboxAfterRelease(busy *sessionruntime.WorkflowTaskSnapshotBusyError) {
	if !r.inboxRefreshPending.CompareAndSwap(false, true) {
		return
	}
	go func() {
		busy.WaitForRelease()
		r.inboxRefreshPending.Store(false)
		r.attentionBroker.InvalidateInbox()
	}()
}
