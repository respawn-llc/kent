package steering

import (
	"core/server/llm"
	"core/server/tools"
	"core/shared/config"
	"core/shared/runtimeids"
)

type toolStarted[R interface {
	ToolStarted(llm.ToolCall, *tools.AskQuestionBatchMetadata) error
}] struct {
	call  llm.ToolCall
	batch *tools.AskQuestionBatchMetadata
}

func (i toolStarted[R]) dispatch(r R) error { return r.ToolStarted(i.call, i.batch) }
func ToolStarted[R interface {
	ToolStarted(llm.ToolCall, *tools.AskQuestionBatchMetadata) error
}](call llm.ToolCall, batch *tools.AskQuestionBatchMetadata) Intent[R] {
	return Intent[R]{op: toolStarted[R]{call, batch}, priority: runtimeEvent}
}

type providerToolStreaming[R interface{ ProviderToolStreaming(llm.ToolCall) error }] struct{ call llm.ToolCall }

func (i providerToolStreaming[R]) dispatch(r R) error { return r.ProviderToolStreaming(i.call) }
func ProviderToolStreaming[R interface{ ProviderToolStreaming(llm.ToolCall) error }](call llm.ToolCall) Intent[R] {
	return Intent[R]{op: providerToolStreaming[R]{call}, priority: runtimeEvent}
}

type goalStatusUpdated[R interface{ GoalStatusUpdated(T) error }, T any] struct{ update T }

func (i goalStatusUpdated[R, T]) dispatch(r R) error { return r.GoalStatusUpdated(i.update) }
func GoalStatusUpdated[R interface{ GoalStatusUpdated(T) error }, T any](update T) Intent[R] {
	return Intent[R]{op: goalStatusUpdated[R, T]{update}, priority: runtimeEvent}
}

type connectionReplaced[R interface {
	ConnectionReplaced(config.ConnectionReplacement) error
}] struct{ replacement config.ConnectionReplacement }

func (i connectionReplaced[R]) dispatch(r R) error { return r.ConnectionReplaced(i.replacement) }
func ConnectionReplaced[R interface {
	ConnectionReplaced(config.ConnectionReplacement) error
}](replacement config.ConnectionReplacement) Intent[R] {
	return Intent[R]{op: connectionReplaced[R]{replacement}, priority: runtimeEvent}
}

type runStateChanged[R interface{ RunStateChanged(T) error }, T any] struct{ state T }

func (i runStateChanged[R, T]) dispatch(r R) error { return r.RunStateChanged(i.state) }
func RunStateChanged[R interface{ RunStateChanged(T) error }, T any](state T) Intent[R] {
	return Intent[R]{op: runStateChanged[R, T]{state}, priority: runtimeEvent}
}

type runtimeActivityChanged[R interface{ RuntimeActivityChanged() error }] struct{}

type reviewerStart[R interface {
	ReviewerStart(runtimeids.StepID, *bool) error
}] struct {
	step    runtimeids.StepID
	started *bool
}

func (i reviewerStart[R]) dispatch(r R) error { return r.ReviewerStart(i.step, i.started) }
func ReviewerStart[R interface {
	ReviewerStart(runtimeids.StepID, *bool) error
}](step runtimeids.StepID, started *bool) Intent[R] {
	return Intent[R]{op: reviewerStart[R]{step, started}, priority: runtimeEvent}
}

type reviewerComplete[R interface{ ReviewerComplete(runtimeids.StepID) error }] struct{ step runtimeids.StepID }

func (i reviewerComplete[R]) dispatch(r R) error { return r.ReviewerComplete(i.step) }
func ReviewerComplete[R interface{ ReviewerComplete(runtimeids.StepID) error }](step runtimeids.StepID) Intent[R] {
	return Intent[R]{op: reviewerComplete[R]{step}, priority: runtimeEvent}
}

func (i runtimeActivityChanged[R]) dispatch(r R) error { return r.RuntimeActivityChanged() }
func RuntimeActivityChanged[R interface{ RuntimeActivityChanged() error }]() Intent[R] {
	return Intent[R]{op: runtimeActivityChanged[R]{}, priority: runtimeEvent}
}

type backgroundUpdated[R interface{ BackgroundUpdated(T) error }, T any] struct{ event T }

func (i backgroundUpdated[R, T]) dispatch(r R) error { return r.BackgroundUpdated(i.event) }
func BackgroundUpdated[R interface{ BackgroundUpdated(T) error }, T any](event T) Intent[R] {
	return Intent[R]{op: backgroundUpdated[R, T]{event}, priority: runtimeEvent}
}

type conversationUpdated[R interface{ ConversationUpdated() error }] struct{}

func (i conversationUpdated[R]) dispatch(r R) error { return r.ConversationUpdated() }
func ConversationUpdated[R interface{ ConversationUpdated() error }]() Intent[R] {
	return Intent[R]{op: conversationUpdated[R]{}, priority: runtimeEvent}
}

type modelResponseReceived[R interface{ ModelResponseReceived(T) error }, T any] struct{ trace T }

func (i modelResponseReceived[R, T]) dispatch(r R) error { return r.ModelResponseReceived(i.trace) }
func ModelResponseReceived[R interface{ ModelResponseReceived(T) error }, T any](trace T) Intent[R] {
	return Intent[R]{op: modelResponseReceived[R, T]{trace}, priority: runtimeEvent}
}

type contextFactsPersistFailed[R interface{ ContextFactsPersistFailed(string) error }] struct{ reason string }

func (i contextFactsPersistFailed[R]) dispatch(r R) error {
	return r.ContextFactsPersistFailed(i.reason)
}
func ContextFactsPersistFailed[R interface{ ContextFactsPersistFailed(string) error }](reason string) Intent[R] {
	return Intent[R]{op: contextFactsPersistFailed[R]{reason}, priority: runtimeEvent}
}

type promptHistoryPersistFailed[R interface{ PromptHistoryPersistFailed(string) error }] struct{ reason string }

func (i promptHistoryPersistFailed[R]) dispatch(r R) error {
	return r.PromptHistoryPersistFailed(i.reason)
}
func PromptHistoryPersistFailed[R interface{ PromptHistoryPersistFailed(string) error }](reason string) Intent[R] {
	return Intent[R]{op: promptHistoryPersistFailed[R]{reason}, priority: runtimeEvent}
}

type streamingErrorUpdated[R interface{ StreamingErrorUpdated(*string) error }] struct{ text *string }

func (i streamingErrorUpdated[R]) dispatch(r R) error { return r.StreamingErrorUpdated(i.text) }
func StreamingErrorUpdated[R interface{ StreamingErrorUpdated(*string) error }](text *string) Intent[R] {
	return Intent[R]{op: streamingErrorUpdated[R]{text}, priority: runtimeEvent}
}

type runFinalAccepted[R interface{ RunFinalAccepted(T) error }, T any] struct{ response T }

func (i runFinalAccepted[R, T]) dispatch(r R) error { return r.RunFinalAccepted(i.response) }
func RunFinalAccepted[R interface{ RunFinalAccepted(T) error }, T any](response T) Intent[R] {
	return Intent[R]{op: runFinalAccepted[R, T]{response}, priority: runtimeEvent}
}

type liveRunFinished[R interface{ LiveRunFinished(T) error }, T any] struct{ result T }

func (i liveRunFinished[R, T]) dispatch(r R) error { return r.LiveRunFinished(i.result) }
func LiveRunFinished[R interface{ LiveRunFinished(T) error }, T any](result T) Intent[R] {
	return Intent[R]{op: liveRunFinished[R, T]{result}, priority: runtimeEvent}
}

type providerTurnStateInvalid[R interface{ ProviderTurnStateInvalid() error }] struct{}

func (i providerTurnStateInvalid[R]) dispatch(r R) error { return r.ProviderTurnStateInvalid() }
func ProviderTurnStateInvalid[R interface{ ProviderTurnStateInvalid() error }]() Intent[R] {
	return Intent[R]{op: providerTurnStateInvalid[R]{}, priority: runtimeEvent}
}

type compactionStarted[R interface{ CompactionStarted(T, string) error }, T any] struct {
	mode     T
	provider string
}

func (i compactionStarted[R, T]) dispatch(r R) error { return r.CompactionStarted(i.mode, i.provider) }
func CompactionStarted[R interface{ CompactionStarted(T, string) error }, T any](mode T, provider string) Intent[R] {
	return Intent[R]{op: compactionStarted[R, T]{mode, provider}, priority: runtimeEvent}
}

type compactionCompleted[R interface {
	CompactionCompleted(T, string, string, int) error
}, T any] struct {
	mode     T
	engine   string
	provider string
	count    int
}

func (i compactionCompleted[R, T]) dispatch(r R) error {
	return r.CompactionCompleted(i.mode, i.engine, i.provider, i.count)
}
func CompactionCompleted[R interface {
	CompactionCompleted(T, string, string, int) error
}, T any](mode T, engine string, provider string, count int) Intent[R] {
	return Intent[R]{op: compactionCompleted[R, T]{mode, engine, provider, count}, priority: runtimeEvent}
}

type compactionFailed[R interface {
	CompactionFailed(T, string, string, error) error
}, T any] struct {
	mode     T
	engine   string
	provider string
	cause    error
}

func (i compactionFailed[R, T]) dispatch(r R) error {
	return r.CompactionFailed(i.mode, i.engine, i.provider, i.cause)
}
func CompactionFailed[R interface {
	CompactionFailed(T, string, string, error) error
}, T any](mode T, engine string, provider string, cause error) Intent[R] {
	return Intent[R]{op: compactionFailed[R, T]{mode, engine, provider, cause}, priority: runtimeEvent}
}
