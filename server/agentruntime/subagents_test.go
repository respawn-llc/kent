package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"core/internal/testharness/testsetup"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/skillcatalog"
	"core/server/tools"
	"core/shared/config"
	"core/shared/sessioncontract"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

func TestRuntimeRoleProjectionUsesEnvironmentModelAboveDeclaration(t *testing.T) {
	root, workspace := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte("[subagents.worker]\nmodel = \"file-model\"\nthinking_level = \"high\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KENT_MODEL", "environment-model")
	app, err := config.Load(workspace, workspace, config.LoadOptions{ConfigRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	builder := newMetaContextBuilder(workspace, app.Settings.Model, app.Settings.ThinkingLevel, config.SkillPolicy{}, time.Now()).
		withSubagents(app, []toolspec.ID{toolspec.ToolExecCommand})
	roles, err := builder.renderableSubagentRoles(config.SubagentInvocationContextOrdinary)
	if err != nil {
		t.Fatal(err)
	}
	worker := renderedRole(roles, "worker")
	if worker == nil || worker.Settings.Model != "environment-model" || worker.Settings.ThinkingLevel != "high" {
		t.Fatalf("runtime effective role projection = %+v", roles)
	}
	app.Source = config.SourceReport{}
	_, err = builder.withSubagents(app, []toolspec.ID{toolspec.ToolExecCommand}).Build(metaContextBuildOptions{IncludeSubagents: true})
	if err == nil {
		t.Fatal("runtime accepted missing declaration evidence")
	}
}

func TestSubagentCatalogPreservesEquivalentCallableRoles(t *testing.T) {
	t.Parallel()
	settings := config.Settings{
		Model:         "gpt-6-sol",
		ThinkingLevel: "medium",
		EnabledTools: map[toolspec.ID]bool{
			toolspec.ToolExecCommand: true,
			toolspec.ToolPatch:       true,
		},
		Subagents: map[string]config.SubagentRole{
			"research": {
				Settings: config.Settings{
					Model:         "gpt-6-luna",
					ThinkingLevel: "high",
					EnabledTools: map[toolspec.ID]bool{
						toolspec.ToolExecCommand: true,
						toolspec.ToolPatch:       false,
					},
				},
				Sources:     map[string]config.Origin{"model": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model"}}, "thinking_level": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}, "tools.patch": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "tools.patch"}}},
				Description: "Repo research specialist.",
			},
			"placebo": {
				Settings:    config.Settings{Model: "gpt-6-sol"},
				Sources:     map[string]config.Origin{"model": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model"}}},
				Description: "Sounds useful, but no behavior differs.",
			},
			"blocked": {
				Settings:      config.Settings{Model: "gpt-6-luna"},
				Sources:       map[string]config.Origin{"model": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model"}}, "agent_callable": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "agent_callable"}}},
				AgentCallable: false,
			},
			config.BuiltInSubagentRoleFast: {
				Description: "ignored for now",
			},
		},
	}
	builder := newMetaContextBuilder("/tmp/work", "gpt-6-sol", "medium", config.SkillPolicy{}, time.Unix(0, 0)).
		withSubagents(testsetup.ProgrammaticConfig(t, settings, testsetup.OmitReviewerContextWindow), []toolspec.ID{toolspec.ToolExecCommand})
	roles, err := builder.renderableSubagentRoles(config.SubagentInvocationContextOrdinary)
	if err != nil {
		t.Fatal(err)
	}
	placebo := renderedRole(roles, "placebo")
	if renderedRole(roles, "research") == nil || placebo == nil || placebo.Settings.Model != settings.Model || placebo.Settings.ThinkingLevel != settings.ThinkingLevel {
		t.Fatalf("equivalent role lost inherited settings: %+v", placebo)
	}
}

func TestSubagentsMetaMessageUsesFallbackAndRequiresCallerShell(t *testing.T) {
	t.Parallel()
	settings := config.Settings{
		MaxSubagentDepth:    2,
		Model:               "gpt-6-sol",
		ThinkingLevel:       "medium",
		PriorityRequestMode: true,
		EnabledTools: map[toolspec.ID]bool{
			toolspec.ToolExecCommand: true,
			toolspec.ToolPatch:       false,
		},
		Subagents: map[string]config.SubagentRole{
			"worker": {
				Settings: config.Settings{
					Model:               "gpt-6-luna",
					ThinkingLevel:       "high",
					PriorityRequestMode: true,
					EnabledTools: map[toolspec.ID]bool{
						toolspec.ToolExecCommand: true,
						toolspec.ToolPatch:       true,
					},
				},
				Sources: map[string]config.Origin{"model": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model"}}, "thinking_level": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}, "priority_request_mode": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "priority_request_mode"}}, "tools.patch": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "tools.patch"}}},
			},
		},
	}
	withShell := newMetaContextBuilder("/tmp/work", "gpt-6-sol", "medium", config.SkillPolicy{}, time.Unix(0, 0)).
		withSubagents(testsetup.ProgrammaticConfig(t, settings, testsetup.OmitReviewerContextWindow), []toolspec.ID{toolspec.ToolExecCommand})
	result, err := withShell.Build(metaContextBuildOptions{
		IncludeSubagents:          true,
		SubagentInvocationContext: config.SubagentInvocationContextOrdinary,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(result.Subagents) != 1 || !strings.Contains(messageContent(result.Subagents[0]), "- `worker`: gpt-6-luna, thinking high, fast mode on, can edit, can call shell") {
		t.Fatalf("unexpected fallback content: %+v", result.Subagents)
	}

	withoutShell := newMetaContextBuilder("/tmp/work", "gpt-6-sol", "medium", config.SkillPolicy{}, time.Unix(0, 0)).
		withSubagents(testsetup.ProgrammaticConfig(t, settings, testsetup.OmitReviewerContextWindow), []toolspec.ID{toolspec.ToolPatch})
	result, err = withoutShell.Build(metaContextBuildOptions{
		IncludeSubagents:          true,
		SubagentInvocationContext: config.SubagentInvocationContextOrdinary,
	})
	if err != nil {
		t.Fatalf("Build without shell: %v", err)
	}
	if len(result.Subagents) != 0 {
		t.Fatalf("expected no subagent context without caller shell, got %+v", result.Subagents)
	}
}

func TestSubagentsMetaMessageCurrentNonCallableRoleDoesNotDisableOtherRoles(t *testing.T) {
	t.Parallel()
	settings := config.Settings{
		MaxSubagentDepth: 2,
		Model:            "gpt-6-sol",
		ThinkingLevel:    "medium",
		EnabledTools: map[toolspec.ID]bool{
			toolspec.ToolExecCommand: true,
		},
		Subagents: map[string]config.SubagentRole{
			"current": {
				Settings:      config.Settings{Model: "gpt-6-luna"},
				Sources:       map[string]config.Origin{"model": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model"}}, "agent_callable": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "agent_callable"}}},
				AgentCallable: false,
			},
			"worker": {
				Settings:    config.Settings{ThinkingLevel: "high"},
				Sources:     map[string]config.Origin{"thinking_level": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}},
				Description: "Callable helper.",
			},
		},
	}
	builder := newMetaContextBuilder("/tmp/work", "gpt-6-sol", "medium", config.SkillPolicy{}, time.Unix(0, 0)).
		withSubagents(testsetup.ProgrammaticConfig(t, settings, testsetup.OmitReviewerContextWindow), []toolspec.ID{toolspec.ToolExecCommand})
	result, err := builder.Build(metaContextBuildOptions{
		IncludeSubagents:          true,
		SubagentInvocationContext: config.SubagentInvocationContextOrdinary,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(result.Subagents) != 1 {
		t.Fatalf("subagent messages = %d, want 1", len(result.Subagents))
	}
	roles, err := builder.renderableSubagentRoles(config.SubagentInvocationContextOrdinary)
	if err != nil {
		t.Fatal(err)
	}
	if renderedRole(roles, "worker") == nil || renderedRole(roles, "current") != nil {
		t.Fatalf("renderable roles = %+v, want worker visible and current hidden", roles)
	}
}

func TestSubagentCatalogAppliesInvocationContextPolicy(t *testing.T) {
	t.Parallel()
	baseSettings := func(globalEnabled bool, roleDisabled bool) config.Settings {
		sources := map[string]config.Origin{"thinking_level": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}}
		if roleDisabled {
			sources["workflow_subagent"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "workflow_subagent"}}
		}
		return config.Settings{
			Model:         "gpt-6-astra",
			ThinkingLevel: "medium",
			Workflow:      config.WorkflowSettings{Subagents: globalEnabled},
			Subagents: map[string]config.SubagentRole{
				"worker": {
					Settings:         config.Settings{ThinkingLevel: "high"},
					Sources:          sources,
					Description:      "Worker.",
					WorkflowSubagent: !roleDisabled,
				},
				"blocked": {
					Settings:    config.Settings{ThinkingLevel: "high"},
					Sources:     map[string]config.Origin{"thinking_level": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}, "agent_callable": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "agent_callable"}}},
					Description: "Blocked.",
				},
				config.BuiltInSubagentRoleFast: {Description: "Fast."},
			},
		}
	}
	tests := []struct {
		name          string
		context       config.SubagentInvocationContext
		settings      config.Settings
		workerVisible bool
	}{
		{name: "ordinary ignores disabled workflow policy", context: config.SubagentInvocationContextOrdinary, settings: baseSettings(false, true), workerVisible: true},
		{name: "workflow defaults to disabled", context: config.SubagentInvocationContextWorkflow, settings: baseSettings(false, false)},
		{name: "workflow global enablement restores custom role", context: config.SubagentInvocationContextWorkflow, settings: baseSettings(true, false), workerVisible: true},
		{name: "workflow per role false suppresses custom role", context: config.SubagentInvocationContextWorkflow, settings: baseSettings(true, true)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := newMetaContextBuilder("/tmp/work", "gpt-6-astra", "medium", config.SkillPolicy{}, time.Unix(0, 0)).
				withSubagents(testsetup.ProgrammaticConfig(t, tt.settings, testsetup.OmitReviewerContextWindow), []toolspec.ID{toolspec.ToolExecCommand})
			result, err := builder.Build(metaContextBuildOptions{
				IncludeSubagents:          true,
				SubagentInvocationContext: tt.context,
			})
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			roles, err := builder.renderableSubagentRoles(tt.context)
			if err != nil {
				t.Fatal(err)
			}
			if got := renderedRole(roles, "worker") != nil; got != tt.workerVisible {
				t.Fatalf("worker visibility = %t, want %t; messages=%+v", got, tt.workerVisible, result.Subagents)
			}
			if renderedRole(roles, "blocked") != nil {
				t.Fatalf("agent_callable=false role was rendered")
			}
			if got := renderedRole(roles, config.BuiltInSubagentRoleFast) != nil; got != (tt.context == config.SubagentInvocationContextOrdinary || tt.settings.Workflow.Subagents) {
				t.Fatalf("unexpected fast role visibility: %+v", roles)
			}
		})
	}
}

func TestSubagentCatalogUsesSamePolicyOnBaseInjectionAndCompaction(t *testing.T) {
	t.Parallel()
	settings := func(globalEnabled bool, roleDisabled bool) config.Settings {
		sources := map[string]config.Origin{"thinking_level": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}}
		if roleDisabled {
			sources["workflow_subagent"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "workflow_subagent"}}
		}
		return config.Settings{
			MaxSubagentDepth: 2,
			Model:            "gpt-6-astra",
			ThinkingLevel:    "medium",
			Workflow:         config.WorkflowSettings{Subagents: globalEnabled},
			Subagents: map[string]config.SubagentRole{
				"worker": {
					Settings:         config.Settings{ThinkingLevel: "high"},
					Sources:          sources,
					Description:      "Worker.",
					WorkflowSubagent: !roleDisabled,
				},
			},
		}
	}
	fastOnly := settings(true, true)
	fastOnly.Subagents[config.DefaultSubagentRole] = config.SubagentRole{
		Sources: map[string]config.Origin{"agent_callable": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "agent_callable"}}},
	}
	tests := []struct {
		name          string
		workflow      bool
		settings      config.Settings
		workerVisible bool
	}{
		{name: "ordinary", settings: settings(false, false), workerVisible: true},
		{name: "only fast callable", workflow: true, settings: fastOnly, workerVisible: false},
		{name: "workflow delegation disabled", workflow: true, settings: settings(false, false), workerVisible: false},
		{name: "workflow globally enabled", workflow: true, settings: settings(true, false), workerVisible: true},
		{name: "workflow default-only catalog with role disabled", workflow: true, settings: settings(true, true), workerVisible: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := mustCreateFileTestSession(t)
			cfg := Config{
				Model:           "gpt-6-astra",
				ThinkingLevel:   "medium",
				EnabledTools:    []toolspec.ID{toolspec.ToolExecCommand},
				SubagentCatalog: testsetup.ProgrammaticConfig(t, tt.settings, testsetup.OmitReviewerContextWindow),
			}
			eng := mustNewExecTestEngine(t, store, &fakeClient{}, cfg)
			if tt.workflow {
				publishTestWorkflowExecution(t, eng, testWorkflowConfig(nil, config.WorkflowCompletionModeTool))
			}
			if err := withActiveTestRun(t, eng, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
				return eng.steerBaseMetaContextIfNeeded(stepID)
			}); err != nil {
				t.Fatalf("steer base meta context: %v", err)
			}
			if got := hasSubagentMetaMessage(eng.transcriptRuntimeState().SnapshotMessages()); got != tt.workerVisible {
				t.Fatalf("base worker visibility = %t, want %t", got, tt.workerVisible)
			}
			projection, err := eng.generationMetaContextProjection(context.Background(), workflowTaskPromptTriggerCompaction)
			if err != nil {
				t.Fatalf("compaction reinjection: %v", err)
			}
			compacted := projection.Messages()
			if got := hasSubagentMetaMessage(compacted); got != tt.workerVisible {
				t.Fatalf("compaction worker visibility = %t, want %t", got, tt.workerVisible)
			}
		})
	}
}

func TestSubagentCatalogEnforcesCallerDepth(t *testing.T) {
	t.Parallel()
	settings := config.Settings{
		Model:            "gpt-6-astra",
		ThinkingLevel:    "medium",
		MaxSubagentDepth: 0,
		EnabledTools: map[toolspec.ID]bool{
			toolspec.ToolExecCommand: true,
		},
		Subagents: map[string]config.SubagentRole{
			"worker": {
				Settings:    config.Settings{ThinkingLevel: "high"},
				Sources:     map[string]config.Origin{"thinking_level": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}},
				Description: "Worker.",
			},
		},
	}
	for _, tc := range []struct {
		path    string
		limit   int
		visible bool
	}{
		{"independent", 0, false},
		{"independent", 1, true},
		{"parent-agent", 2, false},
		{"parent-agent", 3, true},
		{"new", 1, true},
		{"rollback-fork", 1, true},
		{"workflow-fan-out-clone", 1, false},
		{"resumed", 1, false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()
			settings := settings
			settings.MaxSubagentDepth = tc.limit
			store := runtimeCatalogStoreForPath(t, tc.path)
			eng := mustNewExecTestEngine(t, store, &fakeClient{}, Config{
				Model:           "gpt-6-astra",
				ThinkingLevel:   "medium",
				EnabledTools:    []toolspec.ID{toolspec.ToolExecCommand},
				SubagentCatalog: testsetup.ProgrammaticConfig(t, settings, testsetup.OmitReviewerContextWindow),
			})
			if err := withActiveTestRun(t, eng, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
				return eng.steerBaseMetaContextIfNeeded(stepID)
			}); err != nil {
				t.Fatalf("steer base meta context: %v", err)
			}
			if hasSubagentMetaMessage(eng.transcriptRuntimeState().SnapshotMessages()) != tc.visible {
				t.Fatalf("base catalog visibility: want %t at limit %d", tc.visible, tc.limit)
			}
			projection, err := eng.generationMetaContextProjection(context.Background(), workflowTaskPromptTriggerCompaction)
			if err != nil {
				t.Fatalf("compaction reinjection: %v", err)
			}
			compacted := projection.Messages()
			if hasSubagentMetaMessage(compacted) != tc.visible {
				t.Fatalf("compaction catalog visibility: want %t at limit %d", tc.visible, tc.limit)
			}
		})
	}
}

func TestSubagentCatalogIgnoresPersistedCallerTargetPolicyInBaseAndCompaction(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	current := "current"
	if err := store.SetContinuationContext(session.ContinuationContext{AgentRole: &current}); err != nil {
		t.Fatalf("SetContinuationContext: %v", err)
	}
	settings := config.Settings{
		MaxSubagentDepth: 2,
		Model:            "gpt-6-astra",
		EnabledTools: map[toolspec.ID]bool{
			toolspec.ToolExecCommand: true,
		},
		Subagents: map[string]config.SubagentRole{
			"current": {
				Settings:      config.Settings{Model: "gpt-6-luna"},
				Sources:       map[string]config.Origin{"model": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model"}}, "agent_callable": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "agent_callable"}}},
				AgentCallable: false,
			},
			"worker": {
				Settings:    config.Settings{ThinkingLevel: "high"},
				Sources:     map[string]config.Origin{"thinking_level": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}},
				Description: "Callable helper.",
			},
		},
	}
	eng := mustNewExecTestEngine(t, store, &fakeClient{}, Config{
		Model:           "gpt-6-astra",
		EnabledTools:    []toolspec.ID{toolspec.ToolExecCommand},
		SubagentCatalog: testsetup.ProgrammaticConfig(t, settings, testsetup.OmitReviewerContextWindow),
	})
	if err := withActiveTestRun(t, eng, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
		return eng.steerBaseMetaContextIfNeeded(stepID)
	}); err != nil {
		t.Fatalf("steer base meta context: %v", err)
	}
	if !hasSubagentMetaMessage(eng.transcriptRuntimeState().SnapshotMessages()) {
		t.Fatal("base catalog must advertise eligible targets regardless of persisted caller callability")
	}
	projection, err := eng.generationMetaContextProjection(context.Background(), workflowTaskPromptTriggerCompaction)
	if err != nil {
		t.Fatalf("compaction reinjection: %v", err)
	}
	compacted := projection.Messages()
	if !hasSubagentMetaMessage(compacted) {
		t.Fatal("compaction catalog must advertise eligible targets regardless of persisted caller callability")
	}
}

func runtimeCatalogStoreForPath(t *testing.T, path string) *session.Store {
	t.Helper()
	root := t.TempDir()
	parentAgent := mustCreateFileTestSessionAt(t, root)
	source := mustCreateCatalogDerivedStore(t, root, parentAgent, session.SessionCreationSourceParentAgent)

	switch path {
	case "independent":
		return mustCreateCatalogDerivedStore(t, root, nil, session.SessionCreationSourceIndependent)
	case "parent-agent":
		return mustCreateCatalogDerivedStore(t, root, source, session.SessionCreationSourceParentAgent)
	case "new", "review":
		return mustCreateCatalogDerivedStore(t, root, source, session.SessionCreationSourcePreviousSession)
	case "rollback-fork":
		target := mustAppendTestEvent(t, source, "step", llm.Message{Role: llm.RoleUser, Content: textutil.Value("fork target")})
		forked, _, err := session.ForkAtUserMessage(mustMaterializeTestEventLog(t, source), target.Seq(), "rollback fork", sessioncontract.SessionCategoryMain, session.ForkThinking{Desired: "medium", PreserveNativeUpdates: true})
		if err != nil {
			t.Fatalf("ForkAtUserMessage: %v", err)
		}
		return forked
	case "workflow-fan-out-clone":
		cloned, err := session.CloneSession(mustMaterializeTestEventLog(t, source), new("workflow clone"), sessioncontract.SessionCategorySubagent, session.ForkThinking{Desired: "medium", PreserveNativeUpdates: true})
		if err != nil {
			t.Fatalf("CloneSession: %v", err)
		}
		return cloned
	case "resumed":
		return mustOpenFileTestSession(t, source.Dir())
	default:
		t.Fatalf("unknown catalog path %q", path)
		return nil
	}
}

func mustCreateCatalogDerivedStore(
	t *testing.T,
	root string,
	source *session.Store,
	kind session.SessionCreationSourceKind,
) *session.Store {
	t.Helper()
	store, err := session.NewLazy(
		root,
		"ws",
		root,
		sessioncontract.SessionCategoryMain,
		runtimeTestSessionPersistence.Options()...,
	)
	if err != nil {
		t.Fatalf("create catalog test store: %v", err)
	}
	if err := session.InitializeCreationContext(store, source, kind, session.ChildContextOptions{}); err != nil {
		t.Fatalf("InitializeCreationContext: %v", err)
	}
	if err := store.EnsureDurable(); err != nil {
		t.Fatalf("persist catalog test store: %v", err)
	}
	return store
}

func TestCompactionReinjectsSubagentsMetaContext(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	store := mustCreateNamedFileTestSession(t, "ws", workspace)
	settings := config.Settings{
		MaxSubagentDepth: 2,
		Model:            "gpt-6-sol",
		ThinkingLevel:    "medium",
		EnabledTools: map[toolspec.ID]bool{
			toolspec.ToolExecCommand: true,
		},
		Subagents: map[string]config.SubagentRole{
			"worker": {
				Settings:    config.Settings{ThinkingLevel: "high"},
				Sources:     map[string]config.Origin{"thinking_level": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}},
				Description: "Callable helper.",
			},
		},
	}
	eng := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand}}), Config{
		Model:           "gpt-6-sol",
		ThinkingLevel:   "medium",
		EnabledTools:    []toolspec.ID{toolspec.ToolExecCommand},
		SubagentCatalog: testsetup.ProgrammaticConfig(t, settings, testsetup.OmitReviewerContextWindow),
	})

	projection, err := eng.generationMetaContextProjection(context.Background(), workflowTaskPromptTriggerCompaction)
	if err != nil {
		t.Fatalf("compaction reinjection: %v", err)
	}
	messages := projection.Messages()
	if !hasSubagentMetaMessage(messages) {
		t.Fatalf("expected compaction-reinjected subagent catalog, got %+v", messages)
	}
}

func TestCompactionReinjectedSkillsFollowCurrentPolicy(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	writeTestSkill(t, filepath.Join(workspace, config.ConfigDirName, "skills", "allowed"), "allowed", "allowed skill")
	writeTestSkill(t, filepath.Join(workspace, config.ConfigDirName, "skills", "blocked"), "blocked", "blocked skill")

	tests := []struct {
		name       string
		policy     config.SkillPolicy
		wantSkills bool
	}{
		{
			name: "all discovered skills disabled omits skills",
			policy: config.ResolveSkillPolicy(config.Settings{SkillToggles: map[string]bool{
				"allowed": false,
				"blocked": false,
			}}),
		},
		{
			name: "per-skill policy retains enabled skills",
			policy: config.ResolveSkillPolicy(config.Settings{
				SkillToggles: map[string]bool{"blocked": false},
			}),
			wantSkills: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := mustCreateNamedFileTestSession(t, "ws", workspace)
			eng := mustNewExecTestEngine(t, store, &fakeClient{}, Config{
				Model:       "gpt-6-sol",
				SkillPolicy: tt.policy,
			})
			projection, err := eng.generationMetaContextProjection(context.Background(), workflowTaskPromptTriggerCompaction)
			if err != nil {
				t.Fatalf("compaction reinjection: %v", err)
			}
			messages := projection.Messages()
			_, found := skillMessageContent(messages)
			if found != tt.wantSkills {
				t.Fatalf("skills message present = %t, want %t; messages=%+v", found, tt.wantSkills, messages)
			}
			inspection, err := skillcatalog.Discover(skillcatalog.Options{
				WorkspaceRoot: workspace,
				Policy:        tt.policy,
			})
			if err != nil {
				t.Fatalf("inspect skills policy: %v", err)
			}
			if tt.wantSkills && (!skillInspectionMatches(inspection.Inspections, "allowed", false) || !skillInspectionMatches(inspection.Inspections, "blocked", true)) {
				t.Fatalf("ordinary toggles not reflected in typed inspection: %+v", inspection.Inspections)
			}
		})
	}
}

func TestManualCompactionPersistsSubagentCatalogInCanonicalTranscript(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	store := mustCreateNamedFileTestSession(t, "ws", workspace)
	settings := config.Settings{
		MaxSubagentDepth: 2,
		Model:            "gpt-6-sol",
		ThinkingLevel:    "medium",
		EnabledTools: map[toolspec.ID]bool{
			toolspec.ToolExecCommand: true,
		},
		Subagents: map[string]config.SubagentRole{
			"worker": {
				Settings:    config.Settings{ThinkingLevel: "high"},
				Sources:     map[string]config.Origin{"thinking_level": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}},
				Description: "Callable helper.",
			},
		},
	}
	cfg := Config{
		Model:           "gpt-6-sol",
		ThinkingLevel:   "medium",
		CompactionMode:  "local",
		EnabledTools:    []toolspec.ID{toolspec.ToolExecCommand},
		SubagentCatalog: testsetup.ProgrammaticConfig(t, settings, testsetup.OmitReviewerContextWindow),
	}
	client := &fakeCompactionClient{responses: []llm.Response{{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("condensed summary")},
		Usage:     llm.Usage{InputTokens: textutil.Value(1000), OutputTokens: textutil.Value(100), WindowTokens: 200000, ContextUsage: &llm.ContextUsage{Tokens: 1000, MeasurementPoint: llm.ContextMeasurementInput}},
	}}}
	eng := mustNewTestEngine(t, store, client, newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand}}), cfg)
	if err := eng.steerRuntime(steerMessagesWithPersistenceIntent(steeringPriorityNormal, steeringMessageEventDefault, true, []llm.Message{{Role: llm.RoleUser, Content: textutil.Value("seed")}})); err != nil {
		t.Fatalf("append user message: %v", err)
	}

	completeManualEligibilityAgentStep(t, eng)
	scheduleManualCompactionAndWait(t, eng)
	buildActiveTurnRequestForTest(t, eng, nil, true)
	if !hasSubagentMetaMessage(eng.transcriptRuntimeState().SnapshotMessages()) {
		t.Fatalf("expected in-memory canonical transcript to keep subagent catalog, got %+v", eng.transcriptRuntimeState().SnapshotMessages())
	}

	reopenedStore, err := runtimeTestSessionPersistence.Open(store.Dir())
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	restored := mustNewTestEngine(t, reopenedStore, &fakeClient{}, newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand}}), cfg)
	if !hasSubagentMetaMessage(restored.transcriptRuntimeState().SnapshotMessages()) {
		t.Fatalf("expected persisted canonical transcript to keep subagent catalog, got %+v", restored.transcriptRuntimeState().SnapshotMessages())
	}
}

func TestSubagentsMetaContextVisibilityIsDetailOnly(t *testing.T) {
	t.Parallel()
	entry, ok := visibleDeveloperChatEntry(llm.Message{
		Role:        llm.RoleDeveloper,
		MessageType: textutil.Value(llm.MessageTypeSubagents),
		Content:     textutil.Value("Available subagent roles:"),
	})

	if !ok {
		t.Fatal("subagents meta context did not project to transcript entry")
	}
	if entry.Visibility != transcript.EntryVisibilityDetail {
		t.Fatalf("subagents visibility = %q, want %q", entry.Visibility, transcript.EntryVisibilityDetail)
	}
}

func hasSubagentMetaMessage(messages []llm.Message) bool {
	for _, message := range messages {
		if message.MessageType != nil && *message.MessageType == llm.MessageTypeSubagents {
			return true
		}
	}
	return false
}

func skillInspectionMatches(inspections []skillcatalog.Inspection, name string, disabled bool) bool {
	for _, inspection := range inspections {
		if inspection.Name == name {
			return inspection.Loaded() && inspection.Disabled == disabled
		}
	}
	return false
}

func renderedRole(roles []renderedSubagentRole, name string) *renderedSubagentRole {
	for i := range roles {
		if roles[i].Name == name {
			return &roles[i]
		}
	}
	return nil
}

func TestReviewerPromptIncludesSubagentsMetaContext(t *testing.T) {
	t.Parallel()
	messages := []llm.Message{
		{Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeSubagents), Content: textutil.Value("Available subagent roles:\n- worker: specialist")},
		{Role: llm.RoleUser, Content: textutil.Value("request")},
	}
	got, err := buildReviewerRequestItemsWithBuilder(reviewerItemsFromMessages(messages), newMetaContextBuilder(t.TempDir(), "gpt-6-sol", "medium", config.SkillPolicy{}, time.Unix(0, 0)), false)
	if err != nil {
		t.Fatalf("buildReviewerRequestItemsWithBuilder: %v", err)
	}
	if !hasSubagentMetaMessage(llm.MessagesFromItems(got)) {
		t.Fatalf("reviewer messages omitted shared subagent context: %+v", got)
	}
}
