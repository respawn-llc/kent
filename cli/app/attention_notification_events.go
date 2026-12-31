package app

import (
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
)

func (m *uiModel) notifyPendingTranscriptPromptActivation() {
	if m == nil ||
		(m.surface() != uiSurfaceOngoingTranscript && m.surface() != uiSurfaceAsk) ||
		m.inputMode() != uiInputModeAsk ||
		m.ask.current == nil ||
		m.ask.activeProjection == nil ||
		m.ask.activeProjection.pendingActivationPreview == nil {
		return
	}
	preview := *m.ask.activeProjection.pendingActivationPreview
	m.ask.activeProjection.pendingActivationPreview = nil
	prompt := m.ask.current.prompt
	if m.promptAttention != nil && prompt.Status == transcriptpb.PromptStatus_PROMPT_STATUS_PENDING {
		m.promptAttention.onPrompt(transcriptPromptIsApproval(prompt), preview)
	}
}
