package app

import (
	"core/shared/clientui"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/textutil"
)

type promptAttentionSink interface {
	onAttentionNotification(clientui.AttentionNotificationEvent, *string)
}

func tuiAcceptsAttentionNotification(event clientui.AttentionNotificationEvent) bool {
	return event.Type == clientui.AttentionNotificationEventPending &&
		event.Pending != nil &&
		tuiSupportsAttentionNotification(*event.Pending)
}

func tuiSupportsAttentionNotification(notification clientui.AttentionNotification) bool {
	switch notification.ID.Kind {
	case clientui.AttentionNotificationKindQuestion,
		clientui.AttentionNotificationKindSessionQuestionBatch,
		clientui.AttentionNotificationKindApproval,
		clientui.AttentionNotificationKindWorkflowApproval:
		return true
	default:
		return false
	}
}

func (m *uiModel) notifyPendingTranscriptPromptActivation() {
	if m == nil ||
		(m.surface() != uiSurfaceOngoingTranscript && m.surface() != uiSurfaceAsk) ||
		m.inputMode() != uiInputModeAsk ||
		m.ask.current == nil ||
		m.ask.activeProjection == nil ||
		m.ask.activeProjection.pendingActivationPreview == nil {
		return
	}
	projectedPreview := *m.ask.activeProjection.pendingActivationPreview
	m.ask.activeProjection.pendingActivationPreview = nil
	prompt := m.ask.current.prompt
	if m.promptAttention == nil || prompt.Status != transcriptpb.PromptStatus_PROMPT_STATUS_PENDING {
		return
	}
	id := clientui.AttentionNotificationID{
		Kind: clientui.AttentionNotificationKindQuestion,
		UUID: transcriptPromptToolCallID(prompt),
	}
	count := 1
	if noticeID := prompt.QuestionBatchNotificationId; noticeID != nil {
		if last := m.ask.lastNotifiedQuestionBatch; last != nil && *last == *noticeID {
			return
		}
		m.ask.lastNotifiedQuestionBatch = noticeID
		id = clientui.AttentionNotificationID{Kind: clientui.AttentionNotificationKindSessionQuestionBatch, UUID: *noticeID}
		count = len(prompt.GetQuestion().GetBatch().GetToolCallIds())
	} else if transcriptPromptIsApproval(prompt) {
		id.Kind = clientui.AttentionNotificationKindApproval
	}
	notification := clientui.AttentionNotification{
		ID:         id,
		OccurredAt: transcriptPromptCreatedAt(prompt),
		Revision:   1,
		Target: clientui.AttentionNotificationTarget{
			Kind:      clientui.AttentionNotificationTargetSessionPrompt,
			SessionID: transcriptPromptSessionID(prompt),
		},
	}
	if notification.ID.Kind == clientui.AttentionNotificationKindApproval {
		notification.Approval = &clientui.AttentionNotificationApprovalState{Message: textutil.Value(projectedPreview)}
	} else {
		notification.Question = &clientui.AttentionNotificationQuestionState{
			Preview:      projectedPreview,
			DisplayCount: count,
		}
	}
	m.promptAttention.onAttentionNotification(clientui.AttentionNotificationEvent{
		Type:    clientui.AttentionNotificationEventPending,
		Pending: &notification,
	}, &projectedPreview)
}
