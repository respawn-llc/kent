package runtime

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"

	"core/prompts"
	"core/server/llm"
)

func (out *compactionOutput) fitSelectedMessages(estimator llm.TokenEstimator, request llm.Request, budget int) error {
	overhead, err := llm.EstimateRequestTokens(estimator, request)
	if err != nil {
		return err
	}
	messages := out.selectedMessages
	out.selectedMessages = nil
	available := budget - overhead - out.estimateTokens(estimator)
	fits := func(messages []string) bool {
		return len(messages) == 0 || llm.EstimateItemsTokens(estimator, llm.ItemsFromMessages([]llm.Message{selectedUserReminder(messages)})) <= available
	}
	if fits(messages) {
		out.selectedMessages = messages
		return nil
	}
	type ranked struct{ index, size int }
	order := make([]ranked, len(messages))
	for i, text := range messages {
		order[i] = ranked{i, estimator.EstimateText(text)}
	}
	slices.SortStableFunc(order, func(a, b ranked) int { return cmp.Compare(b.size, a.size) })
	ranks := make([]int, len(order))
	for rank, v := range order {
		ranks[v.index] = rank
	}
	survivors := func(drop int) []string {
		kept := make([]string, 0, len(messages)-drop)
		for i, text := range messages {
			if ranks[i] >= drop {
				kept = append(kept, text)
			}
		}
		return kept
	}
	drop := sort.Search(len(messages), func(n int) bool { return fits(survivors(n)) })
	out.selectedMessages = survivors(drop)
	return nil
}

type decisionQuestion struct {
	candidate                   llm.DecisionCandidate
	instructions                string
	stateTokens, questionTokens int
}

func eligibleDecisionQuestions(limits llm.DecisionLimits, messages []string) []decisionQuestion {
	estimator := llm.DefaultTokenEstimator{}
	var result []decisionQuestion
	for i, text := range messages {
		name := "m" + strconv.Itoa(i+1)
		instructions := fmt.Sprintf(prompts.CompactionDecisionPrompt, name)
		q := decisionQuestion{llm.DecisionCandidate{Name: name, Text: text}, instructions, estimator.EstimateText(text) + 8, estimator.EstimateText(instructions) + 8}
		if decisionBatchFits(limits, 1, q.stateTokens, q.questionTokens, q.questionTokens) {
			result = append(result, q)
		}
	}
	return result
}

func decisionBatchFits(limits llm.DecisionLimits, count, state, questions, largestQuestion int) bool {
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

func (e *Engine) selectInstructions(ctx context.Context, step string, messages []string) ([]string, error) {
	d := e.cfg.Decision
	if d == nil {
		return nil, nil
	}
	eligible := eligibleDecisionQuestions(d.Target.Limits, messages)
	var selected []string
	if len(eligible) <= 2 {
		for _, q := range eligible {
			selected = append(selected, q.candidate.Text)
		}
		return selected, nil
	}
	var evaluate func([]decisionQuestion) error
	evaluate = func(questions []decisionQuestion) error {
		batch := llm.DecisionBatch{Questions: make(map[string]string, len(questions))}
		for _, q := range questions {
			batch.State = append(batch.State, q.candidate)
			batch.Questions[q.candidate.Name] = q.instructions
		}
		result, err := e.decideBatch(ctx, step, batch)
		if llm.IsContextLengthOverflowError(err) {
			if len(questions) == 1 {
				return nil
			}
			mid := len(questions) / 2
			if err := evaluate(questions[:mid]); err != nil {
				return err
			}
			return evaluate(questions[mid:])
		}
		if err != nil {
			return err
		}
		for _, q := range questions {
			if result.Answers[q.candidate.Name] >= d.Target.Threshold {
				selected = append(selected, q.candidate.Text)
			}
		}
		return nil
	}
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
		if err := evaluate(eligible[:n]); err != nil {
			return nil, err
		}
		eligible = eligible[n:]
	}
	return selected, nil
}
