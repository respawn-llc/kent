package registry

import (
	"context"
	"errors"
	"log/slog"

	"core/server/attentionnotify"
	"core/server/sessionruntime"
	"core/server/workflowview"
	"core/shared/clientui"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/textutil"

	"google.golang.org/protobuf/types/known/timestamppb"
)

// An opted-in Desktop stream interleaves count snapshots with live alerts.
// Its sequence includes both kinds of frames. The single stream reader runs
// projection work outside the broker and never delays a publishing Runtime.
type inboxSubscription struct {
	*attentionSubscription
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
		alert, changed, err := s.native.NextOrInboxChange(ctx)
		if err != nil {
			return nil, err
		}
		if alert == nil {
			s.refresh = true
			continue
		}
		s.refresh = changed || alert.Type == clientui.AttentionNotificationEventPending || alert.Type == clientui.AttentionNotificationEventResolved
		// Alerts retain their identities across reconnects. A broker change
		// reserves room for an updated count even when it has no alert.
		s.sequence = alert.Sequence * 2
		alert.Sequence = s.sequence
		return s.project(ctx, *alert)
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

type attentionSubscription struct {
	native   *attentionnotify.Subscription
	registry *RuntimeRegistry
}

func (s *attentionSubscription) Close() error { return s.native.Close() }

func (s *attentionSubscription) Next(ctx context.Context) (*taskpb.AttentionNotificationEvent, error) {
	event, err := s.native.Next(ctx)
	if err != nil {
		return nil, err
	}
	return s.project(ctx, event)
}

func (s *attentionSubscription) project(ctx context.Context, event clientui.AttentionNotificationEvent) (*taskpb.AttentionNotificationEvent, error) {
	result := &taskpb.AttentionNotificationEvent{Sequence: event.Sequence}
	switch event.Type {
	case clientui.AttentionNotificationEventSessionTurnEnd:
		result.Payload = &taskpb.AttentionNotificationEvent_SessionTurnEnd{SessionTurnEnd: event.SessionTurnEnd}
	case clientui.AttentionNotificationEventSessionNamingFailure:
		result.Payload = &taskpb.AttentionNotificationEvent_SessionNamingFailure{SessionNamingFailure: event.SessionNamingFailure}
	case clientui.AttentionNotificationEventResolved:
		id := attentionNotificationID(*event.ID)
		result.Payload = &taskpb.AttentionNotificationEvent_Resolved{Resolved: &taskpb.ResolvedAttentionNotification{
			Id: id, OccurredAt: timestamppb.New(*event.OccurredAt),
		}}
	case clientui.AttentionNotificationEventPending:
		notification, err := attentionNotification(event.Pending)
		if err != nil {
			return nil, err
		}
		if event.Pending.Target.SessionID != "" {
			shortID, err := s.registry.attentionSessionShortID(ctx, event.Pending.Target.SessionID)
			if err != nil {
				return nil, err
			}
			switch target := notification.Target.Target.(type) {
			case *taskpb.AttentionNotificationTarget_SessionPrompt:
				target.SessionPrompt.ShortId = shortID
			case *taskpb.AttentionNotificationTarget_WorkflowTask:
				target.WorkflowTask.SessionShortId = shortID
			}
		}
		result.Payload = &taskpb.AttentionNotificationEvent_Pending{Pending: notification}
	}
	return result, nil
}

func attentionNotification(pending *clientui.AttentionNotification) (*taskpb.AttentionNotification, error) {
	id := attentionNotificationID(pending.ID)
	target := attentionNotificationTarget(pending.Target)
	result := &taskpb.AttentionNotification{
		Id: id, OccurredAt: timestamppb.New(pending.OccurredAt), Revision: pending.Revision, Target: target,
	}
	switch pending.ID.Kind {
	case clientui.AttentionNotificationKindQuestion:
		question, err := attentionQuestionState(pending.Question)
		if err != nil {
			return nil, err
		}
		result.State = &taskpb.AttentionNotification_Question{Question: question}
	case clientui.AttentionNotificationKindApproval:
		result.State = &taskpb.AttentionNotification_Approval{Approval: attentionApprovalState(pending.Approval)}
	case clientui.AttentionNotificationKindWorkflowApproval:
		result.State = &taskpb.AttentionNotification_WorkflowApproval{WorkflowApproval: &taskpb.WorkflowApprovalState{
			SourceNodeName: pending.WorkflowApproval.SourceNodeName, TargetNodeNames: pending.WorkflowApproval.TargetNodeNames,
		}}
	case clientui.AttentionNotificationKindInterruptedCurrentNode:
		state := pending.InterruptedCurrentNode
		detail := &taskpb.InterruptedCurrentNodeState{
			Message: textutil.OptionalExactString(state.Message), Reason: textutil.OptionalExactString(state.Reason),
		}
		if state.DetailJSON != "" {
			var err error
			detail.Details, err = workflowview.InterruptionDetails(state.DetailJSON)
			if err != nil {
				return nil, err
			}
		}
		result.State = &taskpb.AttentionNotification_InterruptedCurrentNode{InterruptedCurrentNode: detail}
	}
	return result, nil
}

func attentionNotificationID(id clientui.AttentionNotificationID) *taskpb.AttentionNotificationID {
	result := &taskpb.AttentionNotificationID{Uuid: id.UUID}
	switch id.Kind {
	case clientui.AttentionNotificationKindQuestion:
		result.Kind = taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION
	case clientui.AttentionNotificationKindApproval:
		result.Kind = taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_APPROVAL
	case clientui.AttentionNotificationKindWorkflowApproval:
		result.Kind = taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_WORKFLOW_APPROVAL
	case clientui.AttentionNotificationKindInterruptedCurrentNode:
		result.Kind = taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_INTERRUPTED_CURRENT_NODE
	}
	return result
}

func attentionNotificationTarget(target clientui.AttentionNotificationTarget) *taskpb.AttentionNotificationTarget {
	if target.Kind == clientui.AttentionNotificationTargetSessionPrompt {
		return &taskpb.AttentionNotificationTarget{
			Target: &taskpb.AttentionNotificationTarget_SessionPrompt{SessionPrompt: &taskpb.SessionPromptAttentionTarget{
				ProjectId: target.ProjectID, SessionId: target.SessionID,
			}},
		}
	}
	focus := &taskpb.AttentionNotificationTaskFocus{}
	switch target.Focus.Kind {
	case clientui.AttentionNotificationFocusQuestion:
		focus.Focus = &taskpb.AttentionNotificationTaskFocus_Question{Question: &taskpb.QuestionFocus{AskIds: target.Focus.AskIDs}}
	case clientui.AttentionNotificationFocusApproval:
		focus.Focus = &taskpb.AttentionNotificationTaskFocus_Approval{Approval: &taskpb.ApprovalFocus{ApprovalId: target.Focus.ApprovalID}}
	case clientui.AttentionNotificationFocusInterruptedCurrentNode:
		focus.Focus = &taskpb.AttentionNotificationTaskFocus_InterruptedCurrentNode{InterruptedCurrentNode: &taskpb.InterruptedCurrentNodeFocus{}}
	}
	return &taskpb.AttentionNotificationTarget{
		Target: &taskpb.AttentionNotificationTarget_WorkflowTask{WorkflowTask: &taskpb.WorkflowTaskAttentionTarget{
			ProjectId: textutil.OptionalExactString(target.ProjectID), WorkflowId: target.WorkflowID.String(),
			TaskId: target.TaskID, TaskShortId: textutil.OptionalExactString(target.TaskShortID),
			TaskTitle: textutil.OptionalExactString(target.TaskTitle), SessionId: textutil.OptionalExactString(target.SessionID),
			CurrentNodeId: target.CurrentNodeID, CurrentNodeBranchKey: target.CurrentNodeBranchKey, Focus: focus,
		}},
	}
}
