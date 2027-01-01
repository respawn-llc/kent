package runtime

import (
	"cmp"
	"context"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"core/prompts"
	"core/server/llm"
	"core/server/sessionstore"
)

func (e *Engine) fitCompactionInstructions(ctx context.Context, out *compactionOutput, engine session.CompactionEngine, input, preview []llm.ResponseItem) error {
	locked, err := e.ensureLocked()
	if err != nil {
		return err
	}
	request, err := e.requestShape(ctx, locked, generationRequest, true, nil)
	if err != nil {
		return err
	}
	meta, _ := scanMetaContext(input, nil)
	collector := newMetaContextCollector(nil)
	collector.addMessages(meta)
	projection := collector.result().Projection()
	known := append(continuationPrefix(engine, projection), projection.Environment...)
	request.Items = append(llm.ItemsFromMessages(known), preview...)
	budget := int(e.contextPolicy.ContextWindowTokens) - request.MaxTokens
	return out.fitSelectedMessages(e.connectionSnapshot().TokenEstimator, request, budget)
}

func (out *compactionOutput) fitSelectedMessages(estimator llm.TokenEstimator, request llm.Request, budget int) error {
	overhead, err := llm.EstimateRequestTokens(estimator, request)
	if err != nil {
		return err
	}
	instructions := *out.preservedInstructions
	messages := instructions.Messages
	withoutReminder := *out
	withoutReminder.preservedInstructions = nil
	available := budget - overhead - withoutReminder.estimateTokens(estimator)
	now := time.Now()
	fits := func(messages []session.PreservedInstruction) bool {
		if len(messages) == 0 {
			return true
		}
		reminder := selectedUserReminder(session.CompactionPreservedInstructions{Introduction: instructions.Introduction, Messages: messages}, now)
		return llm.EstimateItemsTokens(estimator, llm.ItemsFromMessages([]llm.Message{reminder})) <= available
	}
	if fits(messages) {
		return nil
	}
	type ranked struct{ index, size int }
	order := make([]ranked, len(messages))
	for i, text := range messages {
		order[i] = ranked{i, estimator.EstimateText(text.Text)}
	}
	slices.SortStableFunc(order, func(a, b ranked) int { return cmp.Compare(b.size, a.size) })
	ranks := make([]int, len(order))
	for rank, v := range order {
		ranks[v.index] = rank
	}
	survivors := func(drop int) []session.PreservedInstruction {
		kept := make([]session.PreservedInstruction, 0, len(messages)-drop)
		for i, text := range messages {
			if ranks[i] >= drop {
				kept = append(kept, text)
			}
		}
		return kept
	}
	drop := sort.Search(len(messages), func(n int) bool { return fits(survivors(n)) })
	instructions.Messages = survivors(drop)
	if len(instructions.Messages) == 0 {
		out.preservedInstructions = nil
	} else {
		out.preservedInstructions = &instructions
	}
	return nil
}

type decisionQuestion struct {
	index                       int
	candidate                   llm.DecisionCandidate
	instructions                string
	stateTokens, questionTokens int
}

var decisionPolicyTokens = (llm.DefaultTokenEstimator{}).EstimateText(prompts.CompactionDecisionPolicy) + 8

func eligibleDecisionQuestions(limits llm.DecisionLimits, messages []session.PreservedInstruction) []decisionQuestion {
	estimator := llm.DefaultTokenEstimator{}
	var result []decisionQuestion
	for i, message := range messages {
		text := message.Text
		name := "m" + strconv.Itoa(i+1)
		instructions := prompts.RenderMessagePreservationQuestion(name)
		q := decisionQuestion{i, llm.DecisionCandidate{Name: name, Text: text}, instructions, estimator.EstimateText(text) + 8, estimator.EstimateText(instructions) + 8}
		if decisionBatchFits(limits, 1, q.stateTokens, q.questionTokens, q.questionTokens) {
			result = append(result, q)
		}
	}
	return result
}

func decisionBatchFits(limits llm.DecisionLimits, count, state, questions, largestQuestion int) bool {
	state += decisionPolicyTokens
	budget := limits.ModelWindow
	if limits.RequestLimit != nil {
		budget = min(budget, *limits.RequestLimit)
	}
	if limits.MaxQuestions != nil && count > *limits.MaxQuestions {
		return false
	}
	if limits.QuestionLimit != nil && state+largestQuestion+8 > *limits.QuestionLimit*9/10 {
		return false
	}
	return state+questions+8 <= budget*9/10
}

func (e *Engine) selectInstructions(ctx context.Context, step string, messages []session.PreservedInstruction) ([]session.PreservedInstruction, error) {
	d := e.cfg.Decision
	if d == nil {
		return nil, nil
	}
	eligible := eligibleDecisionQuestions(d.Target.Limits, messages)
	var selected []session.PreservedInstruction
	if len(eligible) <= 2 {
		for _, q := range eligible {
			selected = append(selected, messages[q.index])
		}
		return selected, nil
	}
	selectionCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	keepMessage := make([]bool, len(messages))
	var workers sync.WaitGroup
	var submit func([]decisionQuestion) error
	submit = func(questions []decisionQuestion) error {
		if err := d.Permits.Acquire(selectionCtx, 1); err != nil {
			return err
		}
		if err := selectionCtx.Err(); err != nil {
			d.Permits.Release(1)
			return err
		}
		batch := llm.DecisionBatch{State: llm.DecisionState{Policy: prompts.CompactionDecisionPolicy}, Questions: make(map[string]string, len(questions))}
		for _, q := range questions {
			batch.State.Messages = append(batch.State.Messages, q.candidate)
			batch.Questions[q.candidate.Name] = q.instructions
		}
		workers.Go(func() {
			result, nativeOverflow, err := e.decideBatch(selectionCtx, step, batch)
			if nativeOverflow {
				d.Permits.Release(1)
				if len(questions) == 1 {
					return
				}
				mid := len(questions) / 2
				if err := submit(questions[:mid]); err != nil {
					cancel(err)
					return
				}
				if err := submit(questions[mid:]); err != nil {
					cancel(err)
				}
				return
			}
			if err != nil {
				cancel(err)
				d.Permits.Release(1)
				return
			}
			for _, q := range questions {
				keepMessage[q.index] = result.Answers[q.candidate.Name] >= d.Target.Threshold
			}
			d.Permits.Release(1)
		})
		return nil
	}
	var submissionErr error
	for len(eligible) > 0 {
		n, state, sum, largest := 0, 0, 0, 0
		for _, q := range eligible {
			state += q.stateTokens
			sum += q.questionTokens
			largest = max(largest, q.questionTokens)
			if !decisionBatchFits(d.Target.Limits, n+1, state, sum, largest) {
				break
			}
			n++
		}
		if err := submit(eligible[:n]); err != nil {
			submissionErr = err
			break
		}
		eligible = eligible[n:]
	}
	workers.Wait()
	if cause := context.Cause(selectionCtx); cause != nil {
		return nil, cause
	}
	if submissionErr != nil {
		return nil, submissionErr
	}
	selectedMessages := make([]session.PreservedInstruction, 0, len(messages))
	for index, keep := range keepMessage {
		if keep {
			selectedMessages = append(selectedMessages, messages[index])
		}
	}
	return selectedMessages, nil
}
