package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"core/server/llm"
	"core/shared/jsoncontract"
	"core/shared/modelcontract"
	"core/shared/rpcwire"
	"core/shared/textutil"
	"core/shared/transcriptmodel"
)

func (e *Engine) decideBatch(ctx context.Context, step string, b llm.DecisionBatch) (llm.DecisionResult, error) {
	var nativeErr error
	for attempt := 0; ; attempt++ {
		result, err := e.nativeDecision(ctx, step, b)
		if err == nil || llm.IsContextLengthOverflowError(err) {
			return result, err
		}
		if ctx.Err() != nil {
			return llm.DecisionResult{}, ctx.Err()
		}
		nativeErr = err
		if llm.IsNonRetriableModelError(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || attempt >= len(generateRetryDelays) {
			break
		}
		if err := rpcwire.WaitForRetry(ctx, generateRetryDelays[attempt]); err != nil {
			return llm.DecisionResult{}, err
		}
	}
	d := e.cfg.Decision
	if d.Nano == nil {
		return llm.DecisionResult{}, nativeErr
	}
	e.decisionWarning(step, "Decision selection failed; attempting configured Nano fallback.")
	result, err := d.Nano(ctx, func(target llm.NanoTarget) (llm.Request, error) {
		id, err := target.Settings.Connection.ConcreteID()
		if err != nil {
			return llm.Request{}, err
		}
		properties := make(map[string]map[string]string, len(b.Questions))
		required := make([]string, 0, len(b.State))
		for _, q := range b.State {
			properties[q.Name] = map[string]string{"type": "number"}
			required = append(required, q.Name)
		}
		doc, err := json.Marshal(map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false})
		if err != nil {
			return llm.Request{}, err
		}
		schema, err := jsoncontract.NewPreparer(e.cfg.Debug).StructuredDocument("compaction_decision", doc)
		if err != nil {
			return llm.Request{}, err
		}
		input, err := json.Marshal(b)
		if err != nil {
			return llm.Request{}, err
		}
		return llm.Request{Purpose: textutil.Value(modelcontract.ProviderOperationPurposeCompaction), Model: target.Settings.Model, ObserveAttempt: e.nanoDecisionObservation(step, *id, target.Settings.Model), MaxTokens: 32 + len(required)*20, ToolChoiceMode: llm.ToolChoiceModeAutomatic, SystemPrompt: "Return the yes-probability for each named question about the supplied state.", Items: llm.ItemsFromMessages([]llm.Message{{Role: llm.RoleUser, Content: textutil.Value(string(input))}}), StructuredOutput: &llm.StructuredOutput{Name: "compaction_decision", Schema: schema}}, nil
	})
	if err != nil {
		return llm.DecisionResult{}, errors.Join(nativeErr, err)
	}
	var answers map[string]*float64
	if result.Assistant.Content == nil || json.Unmarshal([]byte(*result.Assistant.Content), &answers) != nil {
		return llm.DecisionResult{}, fmt.Errorf("%w: invalid Nano decision response", llm.ErrInvalidRequest)
	}
	values := make(map[string]float64, len(answers))
	for k, v := range answers {
		if v == nil {
			return llm.DecisionResult{}, fmt.Errorf("%w: absent Nano probability", llm.ErrInvalidRequest)
		}
		values[k] = *v
	}
	if err := b.ValidateAnswers(values); err != nil {
		return llm.DecisionResult{}, err
	}
	return llm.DecisionResult{Answers: values}, nil
}

func (e *Engine) decisionWarning(step, text string) {
	if err := e.steer(step, steerLocalEntryIntent(storedLocalEntry{Visibility: transcript.EntryVisibilityOngoing, Role: string(transcript.EntryRoleWarning), Text: text})); err != nil {
		slog.Error("publish compaction decision warning", "error", err)
	}
}
