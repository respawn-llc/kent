package steering

import (
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/transcriptmodel"
	"time"
)

type preparedModelInput[R interface{ PreparedModelInput(T) error }, T any] struct{ input T }

func (i preparedModelInput[R, T]) dispatch(r R) error { return r.PreparedModelInput(i.input) }
func PreparedModelInput[R interface{ PreparedModelInput(T) error }, T any](input T) Intent[R] {
	return Intent[R]{op: preparedModelInput[R, T]{input}, priority: user}
}

type goalNoticeAndStatus[R interface{ GoalNoticeAndStatus(K, U) error }, K, U any] struct {
	kind   K
	update U
}

func (i goalNoticeAndStatus[R, K, U]) dispatch(r R) error {
	return r.GoalNoticeAndStatus(i.kind, i.update)
}
func GoalNoticeAndStatus[R interface{ GoalNoticeAndStatus(K, U) error }, K, U any](kind K, update U) Intent[R] {
	return Intent[R]{op: goalNoticeAndStatus[R, K, U]{kind, update}, priority: runtimeContext}
}

type reviewerFeedback[R interface{ ReviewerFeedback([]string) error }] struct{ suggestions []string }

func (i reviewerFeedback[R]) dispatch(r R) error { return r.ReviewerFeedback(i.suggestions) }
func ReviewerFeedback[R interface{ ReviewerFeedback([]string) error }](suggestions []string) Intent[R] {
	return Intent[R]{op: reviewerFeedback[R]{suggestions}, priority: normal}
}

type reviewerError[R interface{ ReviewerError(string) error }] struct{ detail string }

func (i reviewerError[R]) dispatch(r R) error { return r.ReviewerError(i.detail) }
func ReviewerError[R interface{ ReviewerError(string) error }](detail string) Intent[R] {
	return Intent[R]{op: reviewerError[R]{detail}, priority: normal}
}

type historyReplacement[R interface{ HistoryReplacement(H) error }, H any] struct{ payload H }

func (i historyReplacement[R, H]) dispatch(r R) error { return r.HistoryReplacement(i.payload) }
func HistoryReplacement[R interface{ HistoryReplacement(H) error }, H any](payload H) Intent[R] {
	return Intent[R]{op: historyReplacement[R, H]{payload}, priority: normal}
}

type resultGroupReport[R interface {
	ResultGroupReport(C, runtimeids.ToolCallID, U, O, *tools.AskQuestionBatchMetadata) error
}, C, U, O any] struct {
	collector C
	callID    runtimeids.ToolCallID
	unit      U
	outcome   O
	batch     *tools.AskQuestionBatchMetadata
}

func (i resultGroupReport[R, C, U, O]) dispatch(r R) error {
	return r.ResultGroupReport(i.collector, i.callID, i.unit, i.outcome, i.batch)
}
func ResultGroupReport[R interface {
	ResultGroupReport(C, runtimeids.ToolCallID, U, O, *tools.AskQuestionBatchMetadata) error
}, C, U, O any](collector C, callID runtimeids.ToolCallID, unit U, outcome O, batch *tools.AskQuestionBatchMetadata) Intent[R] {
	return Intent[R]{op: resultGroupReport[R, C, U, O]{collector, callID, unit, outcome, batch}, priority: normal}
}

type resultGroupOperationalFailure[R interface{ ResultGroupOperationalFailure(C, error) error }, C any] struct {
	collector C
	cause     error
}

func (i resultGroupOperationalFailure[R, C]) dispatch(r R) error {
	return r.ResultGroupOperationalFailure(i.collector, i.cause)
}
func ResultGroupOperationalFailure[R interface{ ResultGroupOperationalFailure(C, error) error }, C any](collector C, cause error) Intent[R] {
	return Intent[R]{op: resultGroupOperationalFailure[R, C]{collector, cause}, priority: normal}
}

type resultGroupFlush[R interface{ ResultGroupFlush(C) error }, C any] struct{ collector C }

func (i resultGroupFlush[R, C]) dispatch(r R) error { return r.ResultGroupFlush(i.collector) }
func ResultGroupFlush[R interface{ ResultGroupFlush(C) error }, C any](collector C) Intent[R] {
	return Intent[R]{op: resultGroupFlush[R, C]{collector}, priority: normal}
}

type resultGroupClose[R interface{ ResultGroupClose(C) error }, C any] struct{ collector C }

func (i resultGroupClose[R, C]) dispatch(r R) error { return r.ResultGroupClose(i.collector) }
func ResultGroupClose[R interface{ ResultGroupClose(C) error }, C any](collector C) Intent[R] {
	return Intent[R]{op: resultGroupClose[R, C]{collector}, priority: normal}
}

type compactionActivity[R interface{ CompactionActivity(M, int) error }, M any] struct {
	mode  M
	count int
}

func (i compactionActivity[R, M]) dispatch(r R) error { return r.CompactionActivity(i.mode, i.count) }
func CompactionActivity[R interface{ CompactionActivity(M, int) error }, M any](mode M, count int) Intent[R] {
	return Intent[R]{op: compactionActivity[R, M]{mode, count}, priority: runtimeEvent}
}

type compactionFinished[R interface{ CompactionFinished() error }] struct{}

func (i compactionFinished[R]) dispatch(r R) error { return r.CompactionFinished() }
func CompactionFinished[R interface{ CompactionFinished() error }]() Intent[R] {
	return Intent[R]{op: compactionFinished[R]{}, priority: runtimeEvent}
}

type agentActivity[R interface{ AgentActivity(time.Time) error }] struct{ completedAt time.Time }

func (i agentActivity[R]) dispatch(r R) error { return r.AgentActivity(i.completedAt) }
func AgentActivity[R interface{ AgentActivity(time.Time) error }](completedAt time.Time) Intent[R] {
	return Intent[R]{op: agentActivity[R]{completedAt}, priority: runtimeEvent}
}

type connectionReplacement[R interface {
	ConnectionReplacement(config.ConnectionReplacement) error
}] struct{ replacement config.ConnectionReplacement }

func (i connectionReplacement[R]) dispatch(r R) error { return r.ConnectionReplacement(i.replacement) }
func ConnectionReplacement[R interface {
	ConnectionReplacement(config.ConnectionReplacement) error
}](replacement config.ConnectionReplacement) Intent[R] {
	return Intent[R]{op: connectionReplacement[R]{replacement}, priority: runtimeEvent}
}

type liveToolAbort[R interface{ LiveToolAbort(string) error }] struct{ reason string }

func (i liveToolAbort[R]) dispatch(r R) error { return r.LiveToolAbort(i.reason) }
func LiveToolAbort[R interface{ LiveToolAbort(string) error }](reason string) Intent[R] {
	return Intent[R]{op: liveToolAbort[R]{reason}, priority: runtimeEvent}
}

type committedAssistantMessage[R interface{ CommittedAssistantMessage(M) error }, M any] struct{ committed M }

func (i committedAssistantMessage[R, M]) dispatch(r R) error {
	return r.CommittedAssistantMessage(i.committed)
}
func CommittedAssistantMessage[R interface{ CommittedAssistantMessage(M) error }, M any](committed M) Intent[R] {
	return Intent[R]{op: committedAssistantMessage[R, M]{committed}, priority: runtimeEvent}
}

type completedResponseResolution[R interface{ CompletedResponseResolution(I, O) error }, I, O any] struct {
	instruction I
	outcome     O
}

func (i completedResponseResolution[R, I, O]) dispatch(r R) error {
	return r.CompletedResponseResolution(i.instruction, i.outcome)
}
func CompletedResponseResolution[R interface{ CompletedResponseResolution(I, O) error }, I, O any](instruction I, outcome O) Intent[R] {
	return Intent[R]{op: completedResponseResolution[R, I, O]{instruction, outcome}, priority: runtimeEvent}
}

type clearStreamingState[R interface{ ClearStreamingState() error }] struct{}

func (i clearStreamingState[R]) dispatch(r R) error { return r.ClearStreamingState() }
func ClearStreamingState[R interface{ ClearStreamingState() error }]() Intent[R] {
	return Intent[R]{op: clearStreamingState[R]{}, priority: runtimeEvent}
}

type clearReasoningState[R interface{ ClearReasoningState() error }] struct{}

func (i clearReasoningState[R]) dispatch(r R) error { return r.ClearReasoningState() }
func ClearReasoningState[R interface{ ClearReasoningState() error }]() Intent[R] {
	return Intent[R]{op: clearReasoningState[R]{}, priority: runtimeEvent}
}

type resetReasoningState[R interface{ ResetReasoningState() error }] struct{}

func (i resetReasoningState[R]) dispatch(r R) error { return r.ResetReasoningState() }
func ResetReasoningState[R interface{ ResetReasoningState() error }]() Intent[R] {
	return Intent[R]{op: resetReasoningState[R]{}, priority: runtimeEvent}
}

type AssistantResponse struct {
	NativeResponse *llm.NativeResponse
	Content        *string
	Phase          *llm.MessagePhase
	ToolCalls      []llm.ToolCall
	ReasoningItems []llm.ReasoningItem
}

type assistantCommit[R interface {
	AssistantCommit(AssistantResponse, T) error
}, T any] struct {
	message AssistantResponse
	result  T
}

func (i assistantCommit[R, T]) dispatch(r R) error { return r.AssistantCommit(i.message, i.result) }
func AssistantCommit[R interface {
	AssistantCommit(AssistantResponse, T) error
}, T any](message AssistantResponse, result T) Intent[R] {
	return Intent[R]{op: assistantCommit[R, T]{message, result}, priority: normal}
}

type assistantDelta[R interface {
	AssistantDelta(llm.AssistantDelta) error
}] struct{ delta llm.AssistantDelta }

func (i assistantDelta[R]) dispatch(r R) error { return r.AssistantDelta(i.delta) }
func AssistantDelta[R interface {
	AssistantDelta(llm.AssistantDelta) error
}](delta llm.AssistantDelta) Intent[R] {
	return Intent[R]{op: assistantDelta[R]{delta}, priority: runtimeEvent}
}

type assistantSourceComplete[R interface {
	AssistantSourceComplete(llm.AssistantSource) error
}] struct{ input llm.AssistantSource }

func (i assistantSourceComplete[R]) dispatch(r R) error { return r.AssistantSourceComplete(i.input) }
func AssistantSourceComplete[R interface {
	AssistantSourceComplete(llm.AssistantSource) error
}](input llm.AssistantSource) Intent[R] {
	return Intent[R]{op: assistantSourceComplete[R]{input}, priority: runtimeEvent}
}

type reasoningDelta[R interface {
	ReasoningDelta(llm.ReasoningSummaryDelta) error
}] struct{ delta llm.ReasoningSummaryDelta }

func (i reasoningDelta[R]) dispatch(r R) error { return r.ReasoningDelta(i.delta) }
func ReasoningDelta[R interface {
	ReasoningDelta(llm.ReasoningSummaryDelta) error
}](delta llm.ReasoningSummaryDelta) Intent[R] {
	return Intent[R]{op: reasoningDelta[R]{delta}, priority: runtimeEvent}
}

type generationContext[R interface {
	GenerationContext(session.GenerationContextRecord) error
}] struct {
	record session.GenerationContextRecord
}

func (i generationContext[R]) dispatch(r R) error { return r.GenerationContext(i.record) }
func GenerationContext[R interface {
	GenerationContext(session.GenerationContextRecord) error
}](record session.GenerationContextRecord) Intent[R] {
	return Intent[R]{op: generationContext[R]{record}, priority: runtimeContext}
}

type repairMissingToolOutputs[R interface{ RepairMissingToolOutputs(D, *int) error }, D any] struct {
	disposition D
	repaired    *int
}

func (i repairMissingToolOutputs[R, D]) dispatch(r R) error {
	return r.RepairMissingToolOutputs(i.disposition, i.repaired)
}
func RepairMissingToolOutputs[R interface{ RepairMissingToolOutputs(D, *int) error }, D any](disposition D, repaired *int) Intent[R] {
	return Intent[R]{op: repairMissingToolOutputs[R, D]{disposition, repaired}, priority: normal}
}

type cacheRequest[R interface {
	CacheRequest(session.CacheRequestObservationRecord) error
}] struct {
	record session.CacheRequestObservationRecord
}

func (i cacheRequest[R]) dispatch(r R) error { return r.CacheRequest(i.record) }
func CacheRequest[R interface {
	CacheRequest(session.CacheRequestObservationRecord) error
}](record session.CacheRequestObservationRecord) Intent[R] {
	return Intent[R]{op: cacheRequest[R]{record}, priority: runtimeEvent}
}

type providerObservation[R interface {
	ProviderObservation(session.CacheResponseObservationRecord, *transcript.CacheWarning) error
}] struct {
	response session.CacheResponseObservationRecord
	warning  *transcript.CacheWarning
}

func (i providerObservation[R]) dispatch(r R) error {
	return r.ProviderObservation(i.response, i.warning)
}
func ProviderObservation[R interface {
	ProviderObservation(session.CacheResponseObservationRecord, *transcript.CacheWarning) error
}](response session.CacheResponseObservationRecord, warning *transcript.CacheWarning) Intent[R] {
	return Intent[R]{op: providerObservation[R]{response, warning}, priority: runtimeEvent}
}

type decisionNotice[R interface {
	DecisionNotice(transcript.DecisionNotice) error
}] struct {
	notice transcript.DecisionNotice
}

func (i decisionNotice[R]) dispatch(r R) error { return r.DecisionNotice(i.notice) }

func DecisionNotice[R interface {
	DecisionNotice(transcript.DecisionNotice) error
}](notice transcript.DecisionNotice) Intent[R] {
	return Intent[R]{op: decisionNotice[R]{notice}, priority: runtimeEvent}
}
