package launch

import (
	"core/internal/testharness/testsetup"
	"errors"
	"path/filepath"
	"testing"

	"core/server/sessionstore"
	"core/shared/config"
	"core/shared/serverapi"
	"core/shared/textutil"
	"core/shared/toolspec"
)

func launchTestStringPtr(value string) *string { return &value }

func TestActiveToolIDsDynamicDefaultChoosesPatchForGPTModels(t *testing.T) {
	settings := validLaunchSettings("gpt-6-sol")
	source := defaultToolSources()

	ids, err := ActiveToolIDsForPlan(settings, source, nil)
	if err != nil {
		t.Fatalf("ActiveToolIDsForPlan: %v", err)
	}
	if !containsTool(ids, toolspec.ToolPatch) || containsTool(ids, toolspec.ToolEdit) {
		t.Fatalf("enabled tools = %+v, want patch without edit", ids)
	}
}

func TestActiveToolIDsDynamicDefaultChoosesEditForNonGPTModels(t *testing.T) {
	settings := testsetup.WithResponsesProvider(validLaunchSettings("claude-sonnet-4.5"), "http://127.0.0.1:1/v1")
	source := defaultToolSources()

	ids, err := ActiveToolIDsForPlan(settings, source, nil)
	if err != nil {
		t.Fatalf("ActiveToolIDsForPlan: %v", err)
	}
	if containsTool(ids, toolspec.ToolPatch) || !containsTool(ids, toolspec.ToolEdit) {
		t.Fatalf("enabled tools = %+v, want edit without patch", ids)
	}
}

func TestActiveToolIDsRejectsEffectivePatchAndEdit(t *testing.T) {
	settings := validLaunchSettings("claude-sonnet-4.5")
	settings.EnabledTools[toolspec.ToolEdit] = true
	source := defaultToolSources()
	source.Sources["tools.edit"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "tools.edit"}}

	_, err := ActiveToolIDsForPlan(settings, source, nil)
	if err == nil || !errors.Is(err, ErrPatchEditToolsConflict) {
		t.Fatalf("error = %v, want mutual exclusion failure", err)
	}
}

func TestActiveToolIDsLockedSessionPreservesPatchAndEdit(t *testing.T) {
	settings := validLaunchSettings("claude-sonnet-4.5")
	locked := &session.LockedContract{EnabledTools: []string{"patch", "edit"}}

	ids, err := ActiveToolIDsForPlan(settings, defaultToolSources(), locked)
	if err != nil {
		t.Fatalf("ActiveToolIDsForPlan: %v", err)
	}
	if !containsTool(ids, toolspec.ToolPatch) || !containsTool(ids, toolspec.ToolEdit) {
		t.Fatalf("enabled tools = %+v, want locked patch+edit preserved", ids)
	}
}

func TestActiveToolIDsLockedSessionPreservesExplicitZeroTools(t *testing.T) {
	settings := validLaunchSettings("gpt-6-sol")
	locked := &session.LockedContract{HasEnabledTools: true}

	ids, err := ActiveToolIDsForPlan(settings, defaultToolSources(), locked)
	if err != nil {
		t.Fatalf("ActiveToolIDsForPlan: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("enabled tools = %+v, want explicit zero-tool lock", ids)
	}
}

func TestActiveToolIDsLegacyMissingLockUsesEffectiveConfig(t *testing.T) {
	settings := validLaunchSettings("gpt-6-sol")
	locked := &session.LockedContract{}

	ids, err := ActiveToolIDsForPlan(settings, defaultToolSources(), locked)
	if err != nil {
		t.Fatalf("ActiveToolIDsForPlan: %v", err)
	}
	if !containsTool(ids, toolspec.ToolPatch) {
		t.Fatalf("enabled tools = %+v, want effective config fallback for legacy missing lock", ids)
	}
}

func TestApplyRunPromptOverridesSubagentExplicitEditToolWins(t *testing.T) {
	store := createTestSession(t, t.TempDir())
	app := loadLaunchConfig(t, t.TempDir(), "model = \"gpt-6-sol\"")
	settings := app.Settings
	settings.Subagents = map[string]config.SubagentRole{
		"worker": {
			Settings: config.Settings{
				Model: "gpt-6-sol",
				EnabledTools: map[toolspec.ID]bool{
					toolspec.ToolPatch: false,
					toolspec.ToolEdit:  true,
				},
			},
			Sources: map[string]config.Origin{
				"tools.patch": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "tools.patch"}},

				"tools.edit": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "tools.edit"}},
			},
		},
	}
	plan := sessionPlanWithSnapshot(SessionPlan{
		ActiveSettings: settings,
		EnabledTools:   []toolspec.ID{toolspec.ToolPatch},
		Source:         app.Source,
	}, store, filepath.Dir(store.Dir()))

	updated, _, err := (Planner{ContainerDir: filepath.Dir(store.Dir())}).ApplyRunPromptOverridesWithStore(plan, store, serverapi.RunPromptOverrides{AgentRole: launchTestStringPtr("worker")}, RunPromptOverrideOptions{})
	if err != nil {
		t.Fatalf("ApplyRunPromptOverrides: %v", err)
	}
	if containsTool(updated.EnabledTools, toolspec.ToolPatch) || !containsTool(updated.EnabledTools, toolspec.ToolEdit) {
		t.Fatalf("enabled tools = %+v, want explicit subagent edit without patch", updated.EnabledTools)
	}
}

func TestApplyRunPromptOverridesSubagentToolSourceSurvivesModelOverride(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(config.PersistenceRootEnvName, t.TempDir())
	store := createTestSession(t, t.TempDir())
	app := loadLaunchConfig(t, t.TempDir(), "model = \"gpt-6-sol\"")
	settings := app.Settings
	settings.Subagents = map[string]config.SubagentRole{
		"worker": {
			Settings: config.Settings{
				Model: "gpt-6-sol",
				EnabledTools: map[toolspec.ID]bool{
					toolspec.ToolPatch: false,
					toolspec.ToolEdit:  true,
				},
			},
			Sources: map[string]config.Origin{
				"tools.patch": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "tools.patch"}},

				"tools.edit": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "tools.edit"}},
			},
		},
	}
	plan := sessionPlanWithSnapshot(SessionPlan{
		ActiveSettings: settings,
		EnabledTools:   []toolspec.ID{toolspec.ToolPatch},
		WorkspaceRoot:  t.TempDir(),
		Source:         app.Source,
	}, store, filepath.Dir(store.Dir()))

	updated, _, err := (Planner{ContainerDir: filepath.Dir(store.Dir())}).ApplyRunPromptOverridesWithStore(plan, store, serverapi.RunPromptOverrides{AgentRole: launchTestStringPtr("worker"), Model: "gpt-6-sol"}, RunPromptOverrideOptions{})
	if err != nil {
		t.Fatalf("ApplyRunPromptOverrides: %v", err)
	}
	if containsTool(updated.EnabledTools, toolspec.ToolPatch) || !containsTool(updated.EnabledTools, toolspec.ToolEdit) {
		t.Fatalf("enabled tools = %+v, want explicit subagent edit preserved across model override", updated.EnabledTools)
	}
	if updated.Source.Sources["tools.edit"].Kind != config.SourceInput || updated.Source.Sources["tools.patch"].Kind != config.SourceInput {
		t.Fatalf("tool sources = %+v, want subagent markers preserved", updated.Source.Sources)
	}
}

func defaultToolSources() config.SourceReport {
	sources := map[string]config.Origin{}
	for _, id := range toolspec.CatalogIDs() {
		key := "tools." + toolspec.ConfigName(id)
		sources[key] = config.Origin{Kind: config.SourceDefault, Property: config.PropertyAddress{Key: key}}
	}
	return config.SourceReport{Sources: sources}
}

func validLaunchSettings(model string) config.Settings {
	return testsetup.ProviderSettings(config.Settings{
		Model:                            model,
		ThinkingLevel:                    "medium",
		NotificationMethod:               "auto",
		Theme:                            "auto",
		WebSearch:                        "native",
		ProviderIdentifier:               config.Command,
		ServerHost:                       "127.0.0.1",
		ServerPort:                       53082,
		Reviewer:                         config.ReviewerSettings{Frequency: "edits", Model: model, ThinkingLevel: "medium", ModelContextWindow: 272000, TimeoutSeconds: 60},
		Timeouts:                         config.Timeouts{ModelRequestSeconds: 400},
		ShellOutputMaxChars:              16000,
		MinimumExecToBgSeconds:           15,
		CompactionMode:                   "local",
		BGShellsOutput:                   "default",
		Shell:                            config.ShellSettings{MaxConcurrent: config.DefaultMaxConcurrentShells, PostprocessingMode: "builtin"},
		CacheWarningMode:                 "default",
		ModelContextWindow:               272000,
		ContextCompactionThresholdTokens: 258400,
		PreSubmitCompactionLeadTokens:    textutil.Value(35000),
		PreventSleep:                     config.SleepPreventionModeNever,
		EnabledTools: map[toolspec.ID]bool{
			toolspec.ToolPatch: true,
			toolspec.ToolEdit:  false,
		},
	})
}

func containsTool(ids []toolspec.ID, target toolspec.ID) bool {
	for _, id := range ids {
		if id == target {
			return true
		}
	}
	return false
}
