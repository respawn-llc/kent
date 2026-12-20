package launch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"core/internal/testharness/testsetup"
	"core/server/sessionstore"
	"core/shared/config"
	"core/shared/serverapi"
	"core/shared/textutil"
	"core/shared/toolspec"
)

func TestSupportedChatThinkingValuesUsesKnownModelContract(t *testing.T) {
	got := supportedChatThinkingValues("gpt-6-sol", "ultra")
	if slices.Contains(got, "ultra") {
		t.Fatalf("supported thinking values = %v, unexpectedly included configured value outside the known model contract", got)
	}
}

func TestChatAgentChoicesProjectEffectiveFastMode(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			app := loadLaunchConfig(t, t.TempDir(),
				`connection = "work"`,
				`model = "gpt-6-sol"`,
				fmt.Sprintf("priority_request_mode = %t", enabled),
				`[connections.work]`,
				`protocol = "chatgpt-codex"`,
			)
			catalog, err := PrepareChatAgentCatalog(app, true, serverapi.RunPromptOverrides{})
			if err != nil {
				t.Fatal(err)
			}
			entry, ok := catalog.Lookup("default")
			if !ok || entry.Choice.Fast == nil || entry.Choice.GetFast() != enabled {
				t.Fatalf("fast mode not projected: %+v", entry.Choice)
			}
		})
	}
}

func TestChatAgentCatalogDistinguishesConnectionSets(t *testing.T) {
	app := loadLaunchConfig(t, t.TempDir(),
		`connection = ["a", "b"]`,
		`[connections.a]`,
		`protocol = "chatgpt-codex"`,
		`[connections.b]`,
		`protocol = "chatgpt-codex"`,
		`[connections.c]`,
		`protocol = "chatgpt-codex"`,
		`[subagents.distinct]`,
		`connection = ["a", "c"]`,
		`[subagents.equivalent]`,
		`connection = ["b", "a"]`,
	)
	catalog, err := PrepareChatAgentCatalog(app, false, serverapi.RunPromptOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if _, present := catalog.Lookup("distinct"); !present {
		t.Fatal("Agent with a distinct effective set was omitted")
	}
	if _, present := catalog.Lookup("equivalent"); !present {
		t.Fatal("Agent with an equivalent effective set was omitted")
	}
}

func TestSessionChatAgentCatalogPreservesWorkerMatchingHeadlessDefault(t *testing.T) {
	app := loadLaunchConfig(t, t.TempDir(),
		`connection = "work"`,
		`model = "gpt-6-astra"`,
		`[connections.work]`,
		`protocol = "responses"`,
		`endpoint = "http://127.0.0.1:1/v1"`,
		`[subagents.default]`,
		`model = "gpt-6-sol"`,
		`[subagents.worker]`,
		`model = "gpt-6-sol"`,
	)
	for _, headless := range []bool{false, true} {
		meta := session.Meta{ConnectionID: textutil.Value(config.ConnectionID("work"))}
		model := "gpt-6-astra"
		if headless {
			meta.Continuation = &session.ContinuationContext{AgentRole: textutil.Value(config.DefaultSubagentRole)}
			model = "gpt-6-sol"
		}
		catalog, err := PrepareSessionChatAgentCatalog(t.Context(), app, meta, nil)
		if err != nil {
			t.Fatal(err)
		}
		defaultCount := 0
		for _, choice := range catalog.Choices() {
			if choice.Role == config.DefaultSubagentRole {
				defaultCount++
				if choice.GetModel() != model {
					t.Fatalf("headless %v: default model = %q, want %q", headless, choice.GetModel(), model)
				}
			}
		}
		worker, available := catalog.Lookup("worker")
		if defaultCount != 1 || !available || worker.Choice.GetModel() != "gpt-6-sol" {
			t.Fatalf("headless %v: default count = %d, worker = %+v", headless, defaultCount, worker)
		}
	}
}

func TestSessionAgentChoicesPreserveOnlyKnownRoleFacts(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		authored    bool
		environment bool
	}{
		{name: "inherited"},
		{name: "role", authored: true},
		{name: "environment", environment: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root, workspace := t.TempDir(), t.TempDir()
			declarations := ""
			if scenario.authored {
				declarations = "model = \"gpt-6-luna\"\nthinking_level = \"high\""
			}
			if scenario.environment {
				t.Setenv("KENT_MODEL", "gpt-6-luna")
				t.Setenv("KENT_THINKING_LEVEL", "high")
			}
			if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte(fmt.Sprintf(`
connection = "work"
model = "gpt-6-sol"
thinking_level = "medium"
[connections.work]
protocol = "responses"
endpoint = "http://127.0.0.1:1/v1"
[subagents.worker]
connection = "missing"
%s
[subagents.fast]
connection = "missing"
%s
`, declarations, declarations)), 0o600); err != nil {
				t.Fatal(err)
			}
			app, err := config.Load(workspace, workspace, config.LoadOptions{ConfigRoot: root})
			if err != nil {
				t.Fatal(err)
			}
			meta := session.Meta{ConnectionID: textutil.Value(config.ConnectionID("work"))}
			for _, available := range []bool{false, true} {
				if available {
					app.Settings.Connections["missing"] = app.Settings.Connections["work"]
				}
				catalog, err := PrepareSessionChatAgentCatalog(t.Context(), app, meta, nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"worker", "fast"} {
					entry, ok := catalog.Lookup(name)
					if !ok {
						t.Fatalf("choice %s absent", name)
					}
					if available != (entry.SelectionError == nil) || available != (entry.Settings != nil) {
						t.Fatalf("choice %s availability: %+v", name, entry)
					}
					model, thinking := "gpt-6-sol", "medium"
					if scenario.authored || scenario.environment {
						model, thinking = "gpt-6-luna", "high"
					} else if name == "fast" && !available {
						if entry.Choice.Model != nil || entry.Choice.Thinking != nil {
							t.Fatalf("unresolved built-in defaults became facts: %+v", entry.Choice)
						}
						continue
					}
					if entry.Choice.GetModel() != model || entry.Choice.GetThinking() != thinking {
						t.Fatalf("choice %s lost authoritative facts: %+v", name, entry.Choice)
					}
				}
			}
		})
	}
}

func TestSupportedChatThinkingValuesPreservesConfiguredUnknownModelValue(t *testing.T) {
	got := supportedChatThinkingValues("custom-model", "ultra")
	if !slices.Contains(got, "ultra") {
		t.Fatalf("supported thinking values = %v, want configured unknown-model value", got)
	}
}

func TestPrepareChatAgentCatalogProjectsChoicesAndPreservesNamedAgents(t *testing.T) {
	settings := config.DefaultOnboardingSettings()
	settings.Model = "gpt-6-sol"
	settings.ThinkingLevel = "medium"
	settings.EnabledTools = map[toolspec.ID]bool{
		toolspec.ToolExecCommand: true,
		toolspec.ToolViewImage:   true,
	}
	settings.Subagents = map[string]config.SubagentRole{
		"equivalent": {
			Settings: config.Settings{Model: "gpt-6-sol", ThinkingLevel: "medium"},
			Sources:  map[string]config.Origin{"model": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model"}}, "thinking_level": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}},
		},
		"worker": {
			Settings: config.Settings{
				Model:         "worker-model",
				ThinkingLevel: "high",
				SystemPromptFile: &config.SystemPromptFile{
					Path: "/worker.md", Scope: config.SystemPromptFileScopeSubagent,
				},
				EnabledTools: map[toolspec.ID]bool{
					toolspec.ToolExecCommand: true,
					toolspec.ToolViewImage:   true,
				},
				ModelCapabilities: config.ModelCapabilitiesOverride{
					SupportsReasoningEffort: true,
				},
			},
			Sources: map[string]config.Origin{
				"model": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model"}}, "thinking_level": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}, "system_prompt_file": {Kind: config.SourceInput,
					Property: config.PropertyAddress{Key: "system_prompt_file"},
				},

				"model_capabilities.supports_reasoning_effort": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model_capabilities.supports_reasoning_effort"}}, "agent_callable": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "agent_callable"}},
			},

			AgentCallable: false,
		},
	}
	catalog, err := PrepareChatAgentCatalog(testsetup.ProgrammaticConfig(t, settings, testsetup.OmitReviewerContextWindow), true, serverapi.RunPromptOverrides{})
	if err != nil {
		t.Fatalf("PrepareChatAgentCatalog: %v", err)
	}
	choices := catalog.Choices()
	if len(choices) != 4 || choices[0].Role != "default" || choices[1].Role != "fast" || choices[2].Role != "equivalent" || choices[3].Role != "worker" {
		t.Fatalf("choices = %+v", choices)
	}
	worker := choices[3]
	if worker.GetModel() != "worker-model" || worker.GetThinking() != "high" {
		t.Fatalf("worker = %+v", worker)
	}

	settings.Subagents["broken"] = config.SubagentRole{
		Settings: config.Settings{Model: "gpt-6-astra", ThinkingLevel: " "},
		Sources: map[string]config.Origin{
			"model":          {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model"}},
			"thinking_level": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}},
		},
	}
	_, err = PrepareChatAgentCatalog(testsetup.ProgrammaticConfig(t, settings, testsetup.OmitReviewerContextWindow), true, serverapi.RunPromptOverrides{})
	var typed *serverapi.ChatSettingsAgentPreparationError
	if !errors.As(err, &typed) ||
		typed.Agent != "broken" ||
		typed.Category != serverapi.ChatSettingsAgentInvalidConfiguration {
		t.Fatalf("preparation error = %T %v", err, err)
	}
}
