package config

import (
	"fmt"
	"math"
	"strings"
)

const defaultDecisionConcurrency = 8

type DecisionSettings struct {
	Connection   *ConnectionSelection
	Model        *string
	Window       *int
	Concurrency  int
	NanoFallback bool
	Enabled      bool
	Threshold    float64
}

type decisionModelSetting struct{ optionalStringSetting }

func (decisionModelSetting) appliesToSubagentRole() bool { return false }

func decisionThresholdSetting() scalarSetting[float64] {
	const key = "decision.features.compaction.threshold"
	return scalarSetting[float64]{
		key: key, defaultValue: 0.65,
		apply: func(s *settingsState, v float64) { s.Settings.Decision.Threshold = v },
		get:   func(s settingsState) float64 { return s.Settings.Decision.Threshold },
		equal: func(a, b float64) bool { return a == b },
		decodeFile: func(raw settingsFile, path []string) (float64, bool, error) {
			v, ok, err := lookupFileValue(raw, path)
			if err != nil || !ok {
				return 0, ok, err
			}
			switch n := v.(type) {
			case int64:
				return float64(n), true, nil
			case float64:
				return n, true, nil
			default:
				return 0, false, &SettingsKeyTypeError{Key: key, ExpectedType: "number"}
			}
		}, doc: settingDocOptions{omitInTOML: true},
	}
}

func validateDecision(state settingsState, sources map[string]Origin) error {
	d := state.Settings.Decision
	if math.IsNaN(d.Threshold) || d.Threshold < 0 || d.Threshold > 1 {
		return configurationValidationError(fmt.Errorf("compaction decision threshold must be between zero and one"), sources, "decision.features.compaction.threshold")
	}
	if d.Window != nil && *d.Window < 1 {
		return configurationValidationError(fmt.Errorf("decision window must be positive"), sources, "decision.model_context_window")
	}
	if d.Concurrency < 1 {
		return configurationValidationError(fmt.Errorf("decision concurrency must be positive"), sources, "decision.concurrency")
	}
	if d.Connection == nil && d.Model == nil {
		return nil
	}
	if d.Connection == nil || d.Model == nil || strings.TrimSpace(*d.Model) == "" {
		return configurationValidationError(fmt.Errorf("decision requires a connection and model"), sources, "decision.connection", "decision.model")
	}
	id, err := d.Connection.ConcreteID()
	if err != nil {
		return err
	}
	if def, present := state.Settings.Connections[*id]; present && def.Protocol != ConnectionSystemOne {
		return configurationValidationError(fmt.Errorf("connection %q does not support Decision requests", *id), sources, "decision.connection")
	}
	return nil
}
