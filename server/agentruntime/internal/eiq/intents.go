package eiq

import "context"

// Only the named constructors bind a reducer method. Each uses a fixed method
// expression, so the queue supplies the receiver and the caller supplies data.
type binding[R, P, T any] struct {
	value  P
	method func(R, context.Context, P) (T, error)
}

func (b binding[R, P, T]) reduce(ctx context.Context, r R) (T, error) {
	return b.method(r, ctx, b.value)
}

func ApprovalCommentary[R interface {
	ApprovalCommentary(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.ApprovalCommentary}}
}

func BackgroundUpdate[R interface {
	BackgroundUpdate(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.BackgroundUpdate}}
}

func PostJoin[R interface {
	PostJoin(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.PostJoin}}
}

func AppendEntry[R interface {
	AppendEntry(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.AppendEntry}}
}

func Steer[R interface {
	Steer(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.Steer}}
}

func GoalNotice[R interface {
	GoalNotice(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.GoalNotice}}
}

func ResumeAssignment[R interface {
	ResumeAssignment(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.ResumeAssignment}}
}

func RestoreAssignment[R interface {
	RestoreAssignment(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.RestoreAssignment}}
}

func AssignmentIdentity[R interface {
	AssignmentIdentity(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.AssignmentIdentity}}
}

func PrepareReviewer[R interface {
	PrepareReviewer(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.PrepareReviewer}}
}

func ApplyReviewer[R interface {
	ApplyReviewer(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.ApplyReviewer}}
}

func StreamingError[R interface {
	StreamingError(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.StreamingError}}
}

func Thinking[R interface {
	Thinking(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.Thinking}}
}

func ChatSettings[R interface {
	ChatSettings(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.ChatSettings}}
}

func WorkflowThinking[R interface {
	WorkflowThinking(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.WorkflowThinking}}
}

func FastMode[R interface {
	FastMode(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.FastMode}}
}

func AutoCompaction[R interface {
	AutoCompaction(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.AutoCompaction}}
}

func Questions[R interface {
	Questions(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.Questions}}
}

func ReviewerEnabled[R interface {
	ReviewerEnabled(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.ReviewerEnabled}}
}

func ReviewerFrequency[R interface {
	ReviewerFrequency(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.ReviewerFrequency}}
}

func WorktreeTerminal[R interface {
	WorktreeTerminal(context.Context, P) (T, error)
}, P, T any](value P) Intent[R, T] {
	return Intent[R, T]{binding[R, P, T]{value, R.WorktreeTerminal}}
}
