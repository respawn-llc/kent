package runtime

import (
	"strings"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/tools"
	"core/shared/config"
)

func (out *outputReducer) emitStepEvent(event Event) error {
	stepID, err := out.requireExactStepID()
	if err != nil {
		return err
	}
	event.StepID = &stepID
	return out.emitRaw(event)
}

func (out *outputReducer) ToolStarted(call llm.ToolCall, batch *tools.AskQuestionBatchMetadata) error {
	return out.publishToolStart(call, Event{PreparedQuestionBatch: batch, CommittedTranscriptChanged: true})
}

func (out *outputReducer) ProviderToolStreaming(call llm.ToolCall) error {
	return out.publishToolStart(call, Event{})
}

func (out *outputReducer) publishToolStart(call llm.ToolCall, event Event) error {
	stepID, err := out.requireExactStepID()
	if err != nil {
		return err
	}
	start, change, err := out.transcriptRuntimeState().RecordLiveToolStart(stepID, call)
	if err != nil || change == liveToolStartUnchanged {
		return err
	}
	if change == liveToolStartCreated {
		out.liveRun.recordToolStart(stepID)
	}
	event.Kind = EventToolCallStarted
	event.StepID = &stepID
	event.ToolCall = &start
	return out.emitRaw(event)
}

func (out *outputReducer) GoalStatusUpdated(update GoalStatusUpdate) error {
	return out.emitRaw(Event{Kind: EventGoalStatusUpdated, StepID: out.stepID(), GoalStatus: &update})
}

func (out *outputReducer) ConnectionReplaced(replacement config.ConnectionReplacement) error {
	return out.emitRaw(Event{Kind: EventConnectionReplaced, StepID: out.stepID(), ConnectionReplacement: &replacement})
}

func (out *outputReducer) RunStateChanged(state RunState) error {
	return out.emitStepEvent(Event{Kind: EventRunStateChanged, RunState: &state})
}

func (out *outputReducer) RuntimeActivityChanged() error {
	return out.emitRaw(Event{Kind: EventRuntimeActivityChanged, StepID: out.stepID()})
}

func (out *outputReducer) BackgroundUpdated(event BackgroundShellEvent) error {
	return out.emitRaw(Event{Kind: EventBackgroundUpdated, StepID: out.stepID(), Background: &event})
}

func (out *outputReducer) ConversationUpdated() error {
	return out.emitStepEvent(Event{Kind: EventConversationUpdated, CommittedTranscriptChanged: true})
}

func (out *outputReducer) ModelResponseReceived(trace ModelResponseTrace) error {
	return out.emitStepEvent(Event{Kind: EventModelResponse, ModelResponse: &trace})
}

func (out *outputReducer) ContextFactsPersistFailed(reason string) error {
	return out.emitStepEvent(Event{Kind: EventContextFactsPersistFailed, Error: reason})
}

func (out *outputReducer) PromptHistoryPersistFailed(reason string) error {
	return out.emitRaw(Event{Kind: EventPromptHistoryPersistFailed, StepID: out.stepID(), Error: reason})
}

func (out *outputReducer) StreamingErrorUpdated(text *string) error {
	if text == nil {
		out.transcriptRuntimeState().ClearStreamingError()
	} else {
		out.transcriptRuntimeState().SetStreamingError(*text)
	}
	return out.emitRaw(Event{Kind: EventStreamingErrorUpdated, StepID: out.stepID()})
}

func isRunFinal(message llm.Message) bool {
	return message.Phase != nil && *message.Phase == llm.MessagePhaseFinal
}

func (e *Engine) acceptRunProgress(stepID string, message llm.Message, provenance *TranscriptCommittedRowProvenance) error {
	if !isRunFinal(message) {
		return nil
	}
	return e.steer(stepID, steering.RunFinalAccepted[*outputReducer](steeringCommittedAssistantMessage{message: message, provenance: provenance}))
}

func (out *outputReducer) RunFinalAccepted(response steeringCommittedAssistantMessage) error {
	return out.emitStepEvent(Event{Kind: EventRunFinalAccepted, Message: response.message, CommittedProvenance: response.provenance})
}

func (out *outputReducer) LiveRunFinished(result LiveRunResult) error {
	return out.emitStepEvent(Event{Kind: EventLiveRunFinished, LiveRunResult: &result})
}

func (out *outputReducer) ProviderTurnStateInvalid() error {
	return out.emitStepEvent(Event{Kind: EventProviderTurnStateInvalid})
}

func (out *outputReducer) CompactionStarted(mode compactionMode, provider string) error {
	return out.emitStepEvent(Event{Kind: EventCompactionStarted, Compaction: &CompactionStatus{
		Mode: string(mode), Engine: "selector", Provider: strings.TrimSpace(provider),
	}})
}

func (out *outputReducer) CompactionCompleted(mode compactionMode, engine, provider string, count int) error {
	return out.emitStepEvent(Event{Kind: EventCompactionCompleted, Compaction: &CompactionStatus{
		Mode: string(mode), Engine: strings.TrimSpace(engine), Provider: strings.TrimSpace(provider), Count: count,
	}})
}

func (out *outputReducer) CompactionFailed(mode compactionMode, engine, provider string, cause error) error {
	return out.emitStepEvent(Event{Kind: EventCompactionFailed, Compaction: &CompactionStatus{
		Mode: string(mode), Engine: strings.TrimSpace(engine), Provider: strings.TrimSpace(provider), Error: strings.TrimSpace(cause.Error()),
	}})
}
