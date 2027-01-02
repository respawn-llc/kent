package steering

import (
	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/transcriptmodel"
)

type Context struct {
	Kind           *llm.MessageType
	SourcePath     *string
	Content        *string
	CompactContent *string
	Worktree       *session.WorktreeContext
}

type approval[R interface{ Approval(string) error }] struct{ commentary string }

func (i approval[R]) dispatch(r R) error { return r.Approval(i.commentary) }

func Approval[R interface{ Approval(string) error }](commentary string) Intent[R] {
	return Intent[R]{op: approval[R]{commentary: commentary}, priority: user}
}

type userShellResult[R interface {
	UserShellResult(string, string, runtimeids.QueueItemID) error
}] struct {
	command string
	output  string
	source  runtimeids.QueueItemID
}

func (i userShellResult[R]) dispatch(r R) error {
	return r.UserShellResult(i.command, i.output, i.source)
}

func UserShellResult[R interface {
	UserShellResult(string, string, runtimeids.QueueItemID) error
}](command, output string, source runtimeids.QueueItemID) Intent[R] {
	return Intent[R]{op: userShellResult[R]{command: command, output: output, source: source}, priority: user}
}

type interruption[R interface{ Interruption() error }] struct{}

func (i interruption[R]) dispatch(r R) error { return r.Interruption() }

func Interruption[R interface{ Interruption() error }]() Intent[R] {
	return Intent[R]{op: interruption[R]{}, priority: normal}
}

type modelFeedback[R interface{ ModelFeedback(string) error }] struct{ text string }

func (i modelFeedback[R]) dispatch(r R) error { return r.ModelFeedback(i.text) }

func ModelFeedback[R interface{ ModelFeedback(string) error }](text string) Intent[R] {
	return Intent[R]{op: modelFeedback[R]{text: text}, priority: normal}
}

type resourceReminder[R interface{ ResourceReminder(string) error }] struct{ text string }

func (i resourceReminder[R]) dispatch(r R) error { return r.ResourceReminder(i.text) }

func ResourceReminder[R interface{ ResourceReminder(string) error }](text string) Intent[R] {
	return Intent[R]{op: resourceReminder[R]{text: text}, priority: normal}
}

type compactionReminder[R interface{ CompactionReminder(string) error }] struct{ text string }

func (i compactionReminder[R]) dispatch(r R) error { return r.CompactionReminder(i.text) }

func CompactionReminder[R interface{ CompactionReminder(string) error }](text string) Intent[R] {
	return Intent[R]{op: compactionReminder[R]{text: text}, priority: normal}
}

type backgroundNotice[R interface{ BackgroundNotice(T) error }, T any] struct{ event T }

func (i backgroundNotice[R, T]) dispatch(r R) error { return r.BackgroundNotice(i.event) }

func BackgroundNotice[R interface{ BackgroundNotice(T) error }, T any](event T) Intent[R] {
	return Intent[R]{op: backgroundNotice[R, T]{event: event}, priority: normal}
}

type goalNudge[R interface{ GoalNudge(session.GoalState) error }] struct{ goal session.GoalState }

func (i goalNudge[R]) dispatch(r R) error { return r.GoalNudge(i.goal) }

func GoalNudge[R interface{ GoalNudge(session.GoalState) error }](goal session.GoalState) Intent[R] {
	return Intent[R]{op: goalNudge[R]{goal: goal}, priority: normal}
}

type persistedGoalNotice[R interface {
	PersistedGoalNotice(T, *session.GoalState) error
}, T any] struct {
	kind T
	goal *session.GoalState
}

func (i persistedGoalNotice[R, T]) dispatch(r R) error { return r.PersistedGoalNotice(i.kind, i.goal) }

func PersistedGoalNotice[R interface {
	PersistedGoalNotice(T, *session.GoalState) error
}, T any](kind T, goal *session.GoalState) Intent[R] {
	return Intent[R]{op: persistedGoalNotice[R, T]{kind: kind, goal: goal}, priority: runtimeContext}
}

type finalAnswerToolCalls[R interface{ FinalAnswerToolCalls([]llm.ToolCall) error }] struct{ calls []llm.ToolCall }

func (i finalAnswerToolCalls[R]) dispatch(r R) error { return r.FinalAnswerToolCalls(i.calls) }

func FinalAnswerToolCalls[R interface{ FinalAnswerToolCalls([]llm.ToolCall) error }](calls []llm.ToolCall) Intent[R] {
	return Intent[R]{op: finalAnswerToolCalls[R]{calls: calls}, priority: normal}
}

type metaContext[R interface{ MetaContext(Context) error }] struct{ context Context }

func (i metaContext[R]) dispatch(r R) error { return r.MetaContext(i.context) }

func MetaContext[R interface{ MetaContext(Context) error }](context Context) Intent[R] {
	return Intent[R]{op: metaContext[R]{context: context}, priority: runtimeContext}
}

type operatorFeedback[R interface{ OperatorFeedback(string, *string) error }] struct {
	text      string
	condensed *string
}

func (i operatorFeedback[R]) dispatch(r R) error { return r.OperatorFeedback(i.text, i.condensed) }

func OperatorFeedback[R interface{ OperatorFeedback(string, *string) error }](text string, condensed *string) Intent[R] {
	return Intent[R]{op: operatorFeedback[R]{text: text, condensed: condensed}, priority: normal}
}

type clientFeedback[R interface{ ClientFeedback(T) error }, T any] struct{ feedback T }

func (i clientFeedback[R, T]) dispatch(r R) error {
	return r.ClientFeedback(i.feedback)
}

func ClientFeedback[R interface{ ClientFeedback(T) error }, T any](feedback T) Intent[R] {
	return Intent[R]{op: clientFeedback[R, T]{feedback: feedback}, priority: normal}
}

type skillWarning[R interface{ SkillWarning(*Context, string) error }] struct {
	context *Context
	text    string
}

func (i skillWarning[R]) dispatch(r R) error { return r.SkillWarning(i.context, i.text) }

func SkillWarning[R interface{ SkillWarning(*Context, string) error }](context *Context, text string) Intent[R] {
	return Intent[R]{op: skillWarning[R]{context: context, text: text}, priority: runtimeContext}
}

type reasoningTrace[R interface{ ReasoningTrace(string, *int64, T) error }, T any] struct {
	text     string
	duration *int64
	identity T
}

func (i reasoningTrace[R, T]) dispatch(r R) error {
	return r.ReasoningTrace(i.text, i.duration, i.identity)
}

func ReasoningTrace[R interface{ ReasoningTrace(string, *int64, T) error }, T any](text string, duration *int64, identity T) Intent[R] {
	return Intent[R]{op: reasoningTrace[R, T]{text: text, duration: duration, identity: identity}, priority: normal}
}

type reasoningOmission[R interface{ ReasoningOmission(int) error }] struct{ count int }

func (i reasoningOmission[R]) dispatch(r R) error { return r.ReasoningOmission(i.count) }

func ReasoningOmission[R interface{ ReasoningOmission(int) error }](count int) Intent[R] {
	return Intent[R]{op: reasoningOmission[R]{count: count}, priority: normal}
}

type providerModelMismatch[R interface{ ProviderModelMismatch(string, string) error }] struct {
	requested string
	served    string
}

func (i providerModelMismatch[R]) dispatch(r R) error {
	return r.ProviderModelMismatch(i.requested, i.served)
}

func ProviderModelMismatch[R interface{ ProviderModelMismatch(string, string) error }](requested string, served string) Intent[R] {
	return Intent[R]{op: providerModelMismatch[R]{requested: requested, served: served}, priority: normal}
}

type connectionFallback[R interface {
	ConnectionFallback(config.ConnectionReplacement) error
}] struct{ notice config.ConnectionReplacement }

func (i connectionFallback[R]) dispatch(r R) error { return r.ConnectionFallback(i.notice) }

func ConnectionFallback[R interface {
	ConnectionFallback(config.ConnectionReplacement) error
}](notice config.ConnectionReplacement) Intent[R] {
	return Intent[R]{op: connectionFallback[R]{notice: notice}, priority: normal}
}

type connectionsUnavailable[R interface {
	ConnectionsUnavailable(transcript.ConnectionsUnavailableNotice) error
}] struct {
	notice transcript.ConnectionsUnavailableNotice
}

func (i connectionsUnavailable[R]) dispatch(r R) error { return r.ConnectionsUnavailable(i.notice) }

func ConnectionsUnavailable[R interface {
	ConnectionsUnavailable(transcript.ConnectionsUnavailableNotice) error
}](notice transcript.ConnectionsUnavailableNotice) Intent[R] {
	return Intent[R]{op: connectionsUnavailable[R]{notice: notice}, priority: normal}
}
