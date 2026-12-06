package runtime

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"core/prompts"
	"core/server/llm"
)

func (out *compactionOutput) fitSelectedMessages(estimator llm.TokenEstimator, request llm.Request, budget int) error {
	overhead, err := llm.EstimateRequestTokens(estimator, request)
	if err != nil {
		return err
	}
	out.selectedMessages = slices.Clone(out.selectedMessages)
	for len(out.selectedMessages) > 0 && overhead+out.estimateTokens(estimator) > budget {
		largest, size := 0, estimator.EstimateText(out.selectedMessages[0])
		for i, text := range out.selectedMessages[1:] {
			if tokens := estimator.EstimateText(text); tokens > size {
				largest, size = i+1, tokens
			}
		}
		out.selectedMessages = slices.Delete(out.selectedMessages, largest, largest+1)
	}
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
