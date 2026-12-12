package testsetup

import (
	"testing"

	"core/shared/config"
)

func TestProgrammaticConfigPreservesDeclaredReviewerContextWindow(t *testing.T) {
	settings := config.DefaultOnboardingSettings()
	settings.ModelContextWindow = 128_000
	settings.ContextCompactionThresholdTokens = 100_000
	settings.Reviewer.ModelContextWindow = 96_000
	cfg := ProgrammaticConfig(t, settings)
	loaded, err := LoadConfigSnapshot(cfg, cfg.WorkspaceRoot, config.LoadOptions{})
	if err != nil || loaded.Settings.Reviewer.ModelContextWindow != 96_000 {
		t.Fatalf("explicit reviewer context = %d, error = %v", loaded.Settings.Reviewer.ModelContextWindow, err)
	}

	settings.Reviewer.ModelContextWindow = 0
	declaredZero := ProgrammaticConfigAt(cfg.PersistenceRoot, cfg.WorkspaceRoot, settings)
	if _, err := LoadConfigSnapshot(declaredZero, cfg.WorkspaceRoot, config.LoadOptions{}); err == nil {
		t.Fatal("an explicitly declared zero reviewer context must fail validation")
	}

	omitted := ProgrammaticConfigAt(cfg.PersistenceRoot, cfg.WorkspaceRoot, settings, OmitReviewerContextWindow)
	loaded, err = LoadConfigSnapshot(omitted, cfg.WorkspaceRoot, config.LoadOptions{})
	if err != nil || loaded.Settings.Reviewer.ModelContextWindow != 128_000 {
		t.Fatalf("omitted reviewer context = %d, error = %v", loaded.Settings.Reviewer.ModelContextWindow, err)
	}
}
