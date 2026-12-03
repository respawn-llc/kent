package app

import (
	"core/cli/tui/transcriptrender"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/textutil"
)

// The ordered observation prepares display text without changing the wire event.
// The map is scoped to a single envelope, not a prompt collection.
type transcriptStatusPreviews struct {
	questions map[string]string
	finish    *string
}

func prepareTranscriptEvent(message *transcriptpb.Message, links transcriptrender.MarkdownLinkPresentation) ongoingTranscriptEvent {
	event := ongoingTranscriptEvent{Kind: ongoingTranscriptEventMessage, Message: message}
	prepareQuestion := func(prompt *transcriptpb.Prompt) {
		if prompt.GetStatus() != transcriptpb.PromptStatus_PROMPT_STATUS_PENDING || prompt.GetQuestion() == nil {
			return
		}
		if event.Previews.questions == nil {
			event.Previews.questions = make(map[string]string)
		}
		event.Previews.questions[transcriptPromptToolCallID(prompt)] = notificationMarkdownPreview(transcriptPromptQuestion(prompt), links)
	}
	switch payload := message.GetEvent().GetPayload().(type) {
	case *transcriptpb.Event_Hydration:
		for _, prompt := range payload.Hydration.GetPendingPrompts() {
			prepareQuestion(prompt)
		}
	case *transcriptpb.Event_Prompt:
		prepareQuestion(payload.Prompt)
	case *transcriptpb.Event_StepState:
		switch detail := payload.StepState.GetFinishDetail().(type) {
		case *transcriptpb.StepState_AssistantFinal:
			event.Previews.finish = textutil.OptionalExactString(notificationMarkdownPreview(detail.AssistantFinal, links))
		case *transcriptpb.StepState_Failure:
			event.Previews.finish = textutil.OptionalExactString(stepFailurePreview(detail.Failure, links))
		}
	}
	return event
}
