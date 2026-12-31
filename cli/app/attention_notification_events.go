package app

import transcriptpb "core/shared/protoapi/gen/kent/api/transcript"

func (m *uiModel) notifyPendingTranscriptPromptActivation() {
	if m == nil ||
		(m.surface() != uiSurfaceOngoingTranscript && m.surface() != uiSurfaceAsk) ||
		m.inputMode() != uiInputModeAsk ||
		m.ask.current == nil ||
		m.ask.activeProjection == nil {
		return
	}
	preview := m.ask.activeProjection.pendingActivationPreview
	m.ask.activeProjection.pendingActivationPreview = nil
	prompt := m.ask.current.prompt
	if prompt.Status != transcriptpb.PromptStatus_PROMPT_STATUS_PENDING {
		return
	}
	var batchCount *int
	if noticeID := prompt.QuestionBatchNotificationId; noticeID != nil {
		if last := m.ask.lastShownQuestionBatch; last != nil && *last == *noticeID {
			return
		}
		m.ask.lastShownQuestionBatch = noticeID
		count := len(prompt.GetQuestion().GetBatch().GetToolCallIds())
		batchCount = &count
	}
	if preview != nil && m.promptAttention != nil {
		m.promptAttention.onPrompt(transcriptPromptIsApproval(prompt), *preview, batchCount)
	}
}
