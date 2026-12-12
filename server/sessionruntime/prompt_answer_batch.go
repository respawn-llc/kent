package sessionruntime

import (
	"context"
	"errors"
	"sort"
	"time"

	"core/server/agentruntime"
	"core/server/tools"
	"core/shared/runtimeids"
)

type PromptQuestionAnswerCommand struct {
	Answer tools.AskQuestionAnswer
}

func (PromptQuestionAnswerCommand) promptAnswerPayload() {}

type PromptApprovalAnswerCommand struct {
	Answer tools.AskQuestionApproval
}

func (PromptApprovalAnswerCommand) promptAnswerPayload() {}

type PromptDeclinedCommand struct{}

func (PromptDeclinedCommand) promptAnswerPayload() {}

type PromptAnswerPayload interface {
	promptAnswerPayload()
}

type PromptAnswerCommand struct {
	ToolCallID runtimeids.ToolCallID
	Payload    PromptAnswerPayload
}

type PromptAnswerOutcome string

const (
	PromptAnswerOutcomeResolved PromptAnswerOutcome = "resolved"
	PromptAnswerOutcomeSkipped  PromptAnswerOutcome = "skipped"
)

type PromptAnswerResult struct {
	ToolCallID runtimeids.ToolCallID
	Outcome    PromptAnswerOutcome
}

type preparedPromptAnswer struct {
	index         int
	entry         *executionPromptEntry
	delivery      executionPromptResult
	stepID        runtimeids.StepID
	questionBatch *validatedQuestionBatchDescriptor
}

func SameStepPendingPromptOrderLess(left tools.AskQuestionRequest, leftCreatedAt time.Time, right tools.AskQuestionRequest, rightCreatedAt time.Time) bool {
	if (left.QuestionBatch != nil) != (right.QuestionBatch != nil) {
		return left.QuestionBatch != nil
	}
	if left.QuestionBatch != nil && left.QuestionBatch.CandidateOrdinal != right.QuestionBatch.CandidateOrdinal {
		return left.QuestionBatch.CandidateOrdinal < right.QuestionBatch.CandidateOrdinal
	}
	if leftCreatedAt.Equal(rightCreatedAt) {
		return left.ToolCallID < right.ToolCallID
	}
	return leftCreatedAt.Before(rightCreatedAt)
}

func (a *Authority) ResolvePromptBatch(
	ctx context.Context,
	sessionID runtimeids.SessionID,
	stepID runtimeids.StepID,
	commands []PromptAnswerCommand,
) ([]PromptAnswerResult, error) {
	if a == nil {
		return nil, errors.New("session runtime authority is required")
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	execution := a.sessionExecution(sessionID)
	if execution == nil {
		return skippedPromptAnswerResults(commands), nil
	}
	return execution.prompts.resolvePromptBatch(ctx, stepID, commands, func(answer preparedPromptAnswer) (bool, error) {
		return a.resolveExactApproval(ctx, execution, answer)
	})
}

func (s *executionPromptStore) ResolvePromptBatch(
	ctx context.Context,
	stepID runtimeids.StepID,
	commands []PromptAnswerCommand,
) ([]PromptAnswerResult, error) {
	return s.resolvePromptBatch(ctx, stepID, commands, nil)
}

func (s *executionPromptStore) resolvePromptBatch(
	ctx context.Context,
	stepID runtimeids.StepID,
	commands []PromptAnswerCommand,
	resolveApproval func(preparedPromptAnswer) (bool, error),
) ([]PromptAnswerResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.authority == nil {
		return nil, errors.New("session runtime authority is required")
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	results := skippedPromptAnswerResults(commands)
	prepared := make([]preparedPromptAnswer, 0, len(commands))
	s.mu.RLock()
	for index, command := range commands {
		entry := s.pending[string(command.ToolCallID)]
		if entry == nil || entry.snapshot.Request.StepID != stepID.String() {
			continue
		}
		delivery, err := promptResolutionForCommand(entry.snapshot.Request, command)
		if err != nil {
			s.mu.RUnlock()
			return nil, err
		}
		questionBatch, err := validateQuestionBatchMetadata(entry.snapshot.Request)
		if err != nil {
			s.mu.RUnlock()
			return nil, err
		}
		prepared = append(prepared, preparedPromptAnswer{
			index:         index,
			entry:         entry,
			delivery:      delivery,
			stepID:        stepID,
			questionBatch: questionBatch,
		})
	}
	s.mu.RUnlock()

	sort.Slice(prepared, func(i, j int) bool {
		left := prepared[i].entry.snapshot
		right := prepared[j].entry.snapshot
		return SameStepPendingPromptOrderLess(left.Request, left.CreatedAt, right.Request, right.CreatedAt)
	})
	for _, answer := range prepared {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		var resolved bool
		var err error
		if answer.entry.snapshot.Request.Approval && resolveApproval != nil {
			resolved, err = resolveApproval(answer)
		} else {
			resolved, err = s.resolvePreparedPromptAnswer(ctx, answer)
		}
		if resolved {
			results[answer.index].Outcome = PromptAnswerOutcomeResolved
		}
		if err != nil {
			return nil, err
		}
	}
	return results, nil
}

func (s *executionPromptStore) resolvePreparedPromptAnswer(ctx context.Context, answer preparedPromptAnswer) (bool, error) {
	if answer.entry.snapshot.Request.Approval {
		if answer.entry.approval == nil {
			return false, errors.New("pending Approval lifecycle is required")
		}
		return s.resolveApproval(ctx, answer, nil)
	}
	entry := answer.entry
	id := entry.snapshot.Request.ToolCallID
	s.mu.Lock()
	removed := s.removePromptEntryLocked(string(id), entry)
	if removed {
		s.resolvePromptFollowUpLocked(answer.stepID, id, answer.questionBatch)
	}
	s.mu.Unlock()
	if !removed {
		return false, nil
	}
	<-entry.publicationDone
	if entry.pendingErr != nil {
		return false, entry.pendingErr
	}
	err := s.publishResolved(entry.snapshot)
	entry.response <- answer.delivery
	return true, err
}

func (a *Authority) resolveExactApproval(
	ctx context.Context,
	execution *execution,
	answer preparedPromptAnswer,
) (bool, error) {
	execution.exactMu.Lock()
	defer execution.exactMu.Unlock()
	a.mu.Lock()
	live := a.byScope[execution.scope.ID()] == execution
	a.mu.Unlock()
	if !live || execution.resource == nil {
		return false, nil
	}
	return execution.prompts.resolveApproval(ctx, answer, func() error {
		approval, ok := answer.delivery.resolution.(tools.AskQuestionApproval)
		if !ok || approval.Decision == tools.AskQuestionApprovalDecisionDeny || approval.Commentary == nil {
			return nil
		}
		identity := tools.ExecutionIdentity{
			StepID:     answer.entry.snapshot.Request.StepID,
			ToolCallID: answer.entry.snapshot.Request.ToolCallID,
		}
		return execution.resource.withEngine(
			context.Background(),
			func(_ context.Context, engine *runtime.Engine) error {
				return engine.SubmitExactApprovalCommentary(identity, *approval.Commentary)
			},
		)
	})
}

func (s *executionPromptStore) removePromptEntryLocked(requestID string, expected *executionPromptEntry) bool {
	if s.pending[requestID] != expected {
		return false
	}
	delete(s.pending, requestID)
	return true
}

func promptResolutionForCommand(
	request tools.AskQuestionRequest,
	command PromptAnswerCommand,
) (executionPromptResult, error) {
	var resolution tools.AskQuestionResolution
	switch answer := command.Payload.(type) {
	case PromptQuestionAnswerCommand:
		resolution = answer.Answer
	case PromptApprovalAnswerCommand:
		resolution = answer.Answer
	case PromptDeclinedCommand:
		return declinedExecutionPromptResult(context.Canceled), nil
	default:
		return executionPromptResult{}, errors.New("prompt answer command payload is invalid")
	}
	return resolvedExecutionPromptResult(resolution), tools.ValidateAskQuestionResolution(request, resolution)
}

func skippedPromptAnswerResults(commands []PromptAnswerCommand) []PromptAnswerResult {
	results := make([]PromptAnswerResult, 0, len(commands))
	for _, command := range commands {
		results = append(results, PromptAnswerResult{
			ToolCallID: command.ToolCallID,
			Outcome:    PromptAnswerOutcomeSkipped,
		})
	}
	return results
}
