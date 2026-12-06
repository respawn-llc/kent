package llm

import (
	"core/shared/config"
	"fmt"
)

type DecisionTarget struct {
	ID           config.ConnectionID
	Definition   config.ProviderConnection
	Model        string
	Limits       DecisionLimits
	Threshold    float64
	NanoFallback bool
}

func ResolveDecisionTarget(app config.App) (*DecisionTarget, error) {
	d := app.Settings.Decision
	if d.Model == nil {
		return nil, nil
	}
	id, err := d.Connection.ConcreteID()
	if err != nil {
		return nil, err
	}
	definition, err := app.Settings.ConnectionDefinition(*id)
	if err != nil {
		return nil, err
	}
	limits, known := LookupDecisionLimits(*d.Model)
	if known && limits.Protocol != definition.Protocol {
		return nil, &config.ConfigurationValidationError{Err: fmt.Errorf("decision model %q uses %s, incompatible with connection %q (%s)", *d.Model, limits.Protocol, *id, definition.Protocol), Origins: map[string]config.Origin{"decision.connection": app.Source.Sources["decision.connection"], "decision.model": app.Source.Sources["decision.model"]}}
	}
	if d.Window != nil {
		limits.ModelWindow = *d.Window
	} else if !known {
		return nil, &config.ConfigurationValidationError{Err: fmt.Errorf("decision model %q requires decision.model_context_window", *d.Model), Origins: map[string]config.Origin{"decision.model": app.Source.Sources["decision.model"]}}
	}
	if !d.Enabled {
		return nil, nil
	}
	return &DecisionTarget{ID: *id, Definition: definition, Model: *d.Model, Limits: limits, Threshold: d.Threshold, NanoFallback: d.NanoFallback}, nil
}

func ValidateAuxiliaryModels(app config.App) error {
	if _, err := ResolveNanoTargets(app.Settings); err != nil {
		return err
	}
	_, err := ResolveDecisionTarget(app)
	return err
}

// DecisionLimits describes a Decision endpoint independently of generation budgets.
type DecisionLimits struct {
	Protocol      config.ConnectionProtocol
	ModelWindow   int
	RequestLimit  *int
	QuestionLimit *int
	MaxQuestions  *int
}

func LookupDecisionLimits(model string) (DecisionLimits, bool) {
	switch model {
	case "jev-latest", "jev-preview", "jev-1.14.0", "jev-1.13.0":
		request, question := 64_000, 32_000
		return DecisionLimits{Protocol: config.ConnectionSystemOne, ModelWindow: request, RequestLimit: &request, QuestionLimit: &question}, true
	case "gpt-6-luna":
		questions := 400
		return DecisionLimits{Protocol: "openai_decisions", ModelWindow: 1_050_000, MaxQuestions: &questions}, true
	default:
		return DecisionLimits{}, false
	}
}
