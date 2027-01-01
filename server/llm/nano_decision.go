package llm

import (
	"context"
	"core/shared/config"
	"core/shared/jsoncontract"
	"core/shared/modelcontract"
	"core/shared/textutil"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
)

type DecisionAttemptObserver func(config.ConnectionID, string) *ProviderAttemptObservation
type NanoDecision func(context.Context, DecisionBatch, DecisionAttemptObserver) (DecisionResult, *config.ConnectionID, error)

func BindNanoDecision(settings config.Settings, admit NanoAdmission) NanoDecision {
	return func(ctx context.Context, b DecisionBatch, observe DecisionAttemptObserver) (DecisionResult, *config.ConnectionID, error) {
		invoke, err := admit()
		if err != nil {
			return DecisionResult{}, nil, err
		}
		result, connection, err := invoke(ctx, settings, func(target NanoTarget) (Request, error) {
			id, err := target.Settings.Connection.ConcreteID()
			if err != nil {
				return Request{}, err
			}
			properties := make(map[string]map[string]string, len(b.Questions))
			for key := range b.Questions {
				properties[key] = map[string]string{"type": "number"}
			}
			doc, err := json.Marshal(map[string]any{"type": "object", "properties": properties, "required": slices.Sorted(maps.Keys(properties)), "additionalProperties": false})
			if err != nil {
				return Request{}, err
			}
			schema, err := jsoncontract.NewPreparer(settings.Debug).StructuredDocument("compaction_decision", doc)
			if err != nil {
				return Request{}, err
			}
			input, err := json.Marshal(struct {
				Messages []DecisionCandidate `json:"messages"`
			}{b.State.Messages})
			if err != nil {
				return Request{}, err
			}
			return Request{
				Purpose:          textutil.Value(modelcontract.ProviderOperationPurposeCompactionDecision),
				Model:            target.Settings.Model,
				ObserveAttempt:   observe(*id, target.Settings.Model),
				MaxTokens:        32 + len(properties)*20,
				ToolChoiceMode:   ToolChoiceModeAutomatic,
				SystemPrompt:     b.State.Policy,
				Items:            ItemsFromMessages([]Message{{Role: RoleUser, Content: textutil.Value(string(input))}}),
				StructuredOutput: &StructuredOutput{Name: "compaction_decision", Schema: schema},
			}, nil
		})
		if err != nil {
			return DecisionResult{}, connection, err
		}
		var answers map[string]*float64
		if result.Assistant.Content == nil || json.Unmarshal([]byte(*result.Assistant.Content), &answers) != nil {
			return DecisionResult{}, connection, fmt.Errorf("%w: invalid Nano decision response", ErrInvalidRequest)
		}
		values := make(map[string]float64, len(answers))
		for k, v := range answers {
			if v == nil {
				return DecisionResult{}, connection, fmt.Errorf("%w: absent Nano probability", ErrInvalidRequest)
			}
			values[k] = *v
		}
		return DecisionResult{Answers: values}, connection, b.ValidateAnswers(values)
	}
}
