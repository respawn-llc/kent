package launch

import (
	"context"
	"core/internal/testharness/testsetup"
	"core/server/llm"
	"core/server/metadata"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/shared/clientui"
	"core/shared/config"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/textutil"
	"core/shared/toolspec"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSessionConnectionResumeBindingAndReplacement(t *testing.T) {
	persistence := sessiontest.NewMemoryPersistence(session.EventLogVersionV2)
	store, err := session.Create(t.TempDir(), "workspace", t.TempDir(), sessioncontract.SessionCategoryMain, persistence.Options()...)
	if err != nil {
		t.Fatal(err)
	}
	selected := config.ConnectionID("work")
	settings := config.DefaultOnboardingSettings()
	settings.Connection = config.SingleConnection(selected)
	settings.ConnectionOrder = []config.ConnectionID{"work", "local"}
	settings.Connections = map[config.ConnectionID]config.ProviderConnection{
		"work":  {Protocol: config.ConnectionChatGPT},
		"local": {Protocol: config.ConnectionResponses, Endpoint: textutil.Value("http://localhost:1234")},
	}
	source := config.SourceReport{Sources: map[string]config.Origin{
		"connection": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "connection"}},
	}}
	scope := config.ConnectionScope{Selection: settings.Connection}
	projected, notice, err := ResolveSessionConnection(settings, source, scope, nil)
	if err != nil || projected != "work" || notice != nil || store.Meta().ConnectionID != nil {
		t.Fatalf("unbound read projection = %v, %v, %v", projected, notice, err)
	}
	bind := func() (*config.ConnectionReplacement, error) {
		return (*ConnectionRotation)(nil).BindPreparedSessionConnection(t.Context(), store, &settings, source.Sources, scope)
	}
	if _, err := bind(); err != nil {
		t.Fatal(err)
	}
	selected = "local"
	settings.Connection = config.SingleConnection(selected)
	scope.Selection = settings.Connection
	id, notice, err := ResolveSessionConnection(settings, source, scope, store.Meta().ConnectionID)
	if err != nil || id != "work" || notice != nil {
		t.Fatalf("resume followed changed default: %v, %v, %v", id, notice, err)
	}
	delete(settings.Connections, "work")
	notice, err = bind()
	if err != nil || notice == nil || notice.Previous != "work" || notice.Current != "local" || *store.Meta().ConnectionID != "local" {
		t.Fatalf("replacement = %+v, %v", notice, err)
	}
	if err := store.SetConnectionID("work"); err != nil {
		t.Fatal(err)
	}
	settings.Connection = config.SingleConnection("work")
	scope.Selection = settings.Connection
	notice, err = bind()
	if err != nil || notice == nil || notice.Previous != "work" || notice.Current != "local" || *store.Meta().ConnectionID != "local" {
		t.Fatalf("replacement from removed default = %+v, %v", notice, err)
	}
	if !reflect.DeepEqual(scope.Selection, config.SingleConnection("work")) {
		t.Fatalf("removed default selector changed to %v", scope.Selection)
	}
	delete(settings.Connections, "local")
	if _, err := bind(); err == nil || *store.Meta().ConnectionID != "local" {
		t.Fatal("missing replacement must fail without changing the binding")
	}
}

func TestGrokSessionDefaultsPreserveSavedModel(t *testing.T) {
	for _, authored := range []bool{false, true} {
		t.Run(map[bool]string{false: "omitted", true: "authored empty"}[authored], func(t *testing.T) {
			testGrokSessionDefaultsPreserveSavedModel(t, authored)
		})
	}
}

func testGrokSessionDefaultsPreserveSavedModel(t *testing.T, authored bool) {
	root, workspace := t.TempDir(), t.TempDir()
	source := `
connection = "grok"
[connections.grok]
protocol = "grok-cli-proxy"
`
	if authored {
		source = "thinking_level = \"\"\n" + source
	}
	if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	app, err := config.Load(workspace, workspace, config.LoadOptions{ConfigRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	for _, locked := range []*session.LockedContract{nil, {Model: "grok-future"}} {
		if authored && locked != nil {
			continue
		}
		result, err := ResolveReadOnlySessionContextSettings(app, session.Meta{Locked: locked}, false)
		if authored && locked == nil {
			if !errors.Is(err, llm.ErrInvalidRequest) {
				t.Fatalf("authored empty Thinking became %q: %v", result.Settings.ThinkingLevel, err)
			}
			result, err = ResolveReadOnlySessionContextSettings(app, session.Meta{ChatSettings: &session.ChatSettingsOverrides{Thinking: textutil.Value("low")}}, false)
			if err != nil || result.Settings.ThinkingLevel != "low" {
				t.Fatalf("Session override did not win: %q, %v", result.Settings.ThinkingLevel, err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		wantModel := "grok-4.7"
		if locked != nil {
			wantModel = locked.Model
		}
		if result.Settings.Model != wantModel || result.Settings.ThinkingLevel != "high" || result.Settings.Reviewer.Model != wantModel {
			t.Fatalf("resolved model/thinking/Supervisor = %s/%s/%s", result.Settings.Model, result.Settings.ThinkingLevel, result.Settings.Reviewer.Model)
		}
		if locked == nil && result.Settings.ModelContextWindow != 256_000 {
			t.Fatalf("window = %d", result.Settings.ModelContextWindow)
		}
	}
}

type failingUpdateMetadataExecutionTargetStore struct {
	base             *metadata.Store
	updateErr        error
	updatedSessionID string
}

func (s *failingUpdateMetadataExecutionTargetStore) ResolveSessionExecutionTarget(ctx context.Context, sessionID string) (*worktreepb.SessionExecutionTarget, error) {
	return s.base.ResolveSessionExecutionTarget(ctx, sessionID)
}

func (s *failingUpdateMetadataExecutionTargetStore) UpdateSessionExecutionTarget(_ context.Context, update metadata.SessionExecutionTargetUpdate) error {
	s.updatedSessionID = update.SessionID
	return s.updateErr
}

func (s *failingUpdateMetadataExecutionTargetStore) Close() error {
	return nil
}

func TestPlannerHeadlessCreatesNewSessionAndAppliesContinuationContext(t *testing.T) {
	for _, test := range []struct {
		name    string
		nanoOff bool
	}{
		{name: "Nano absent"},
		{name: "Nano naming disabled", nanoOff: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			workspace := t.TempDir()
			configLines := []string{"[subagents.coder--low_v2]"}
			if test.nanoOff {
				configLines = append(configLines,
					`[nano]`, `connection = "test"`, `model = "gpt-6-sol"`,
					`[nano.features]`, `session_naming = false`,
				)
			}
			app := loadLaunchConfig(t, workspace, configLines...)
			planner := newSQLiteBackedTestPlanner(t, app)
			role := "coder--low_v2"

			plan, _, err := planNewTestSessionWithOverrides(context.Background(), planner, SessionRequest{
				Mode: ModeHeadless,
				Intent: serverapi.CreateNewSessionLaunchIntent(
					serverapi.IndependentSessionCreateOrigin(),
				),
			}, serverapi.RunPromptOverrides{AgentRole: &role})
			if err != nil {
				t.Fatalf("plan session: %v", err)
			}
			store := testStoreForPlannerPlan(t, planner, plan)
			meta := store.Meta()
			if meta.SessionID == "" {
				t.Fatal("expected session id")
			}
			identity := store.Identity()
			if identity.ShortID == nil {
				t.Fatal("expected first insert to assign a Short ID")
			}
			wantName := "Coder Low V2: " + identity.ShortID.String()
			if meta.Name == nil || *meta.Name != wantName {
				t.Fatalf("saved headless name = %v, want %q", meta.Name, wantName)
			}
			if plan.SessionName == nil || *plan.SessionName != wantName {
				t.Fatalf("launch name = %v, want %q", plan.SessionName, wantName)
			}
			if plan.WorkspaceRoot != workspace {
				t.Fatalf("workspace root = %q, want %q", plan.WorkspaceRoot, workspace)
			}
		})
	}
}

func TestPlannerInteractiveCreationSavesFormattedNameAndPreservesDraftName(t *testing.T) {
	for _, test := range []struct {
		name       string
		draftName  *string
		wantNameFn func(*session.Store) string
	}{
		{name: "formatted name", wantNameFn: func(store *session.Store) string {
			return "Default: " + store.Identity().ShortID.String()
		}},
		{name: "explicit draft name wins", draftName: textutil.Value("Incident triage"), wantNameFn: func(*session.Store) string {
			return "Incident triage"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			workspace := t.TempDir()
			app := loadLaunchConfig(t, workspace,
				`[nano]`, `connection = "test"`, `model = "gpt-6-sol"`,
				`[nano.features]`, `session_naming = false`,
			)
			planner := newSQLiteBackedTestPlanner(t, app)
			request := SessionRequest{
				Mode:   ModeInteractive,
				Intent: serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin()),
				InitialChat: &session.ChatDraftState{
					Name: test.draftName, Agent: config.DefaultSubagentRole,
					Settings: &session.ChatSettingsOverrides{
						Thinking: textutil.Value("high"), Supervisor: textutil.Value("off"),
						Fast: textutil.Value(false), Questions: textutil.Value(true),
						AutoCompaction: textutil.Value(true),
					},
				},
			}
			plan, err := planNewTestSession(context.Background(), planner, request)
			if err != nil {
				t.Fatalf("plan session: %v", err)
			}
			store := testStoreForPlannerPlan(t, planner, plan)
			wantName := test.wantNameFn(store)
			meta := store.Meta()
			if meta.Name == nil || *meta.Name != wantName {
				t.Fatalf("saved interactive name = %v, want %q", meta.Name, wantName)
			}
			if plan.SessionName == nil || *plan.SessionName != wantName {
				t.Fatalf("launch name = %v, want %q", plan.SessionName, wantName)
			}
		})
	}
}

func TestPlannerPreviousSessionChildUsesLockedAgentForName(t *testing.T) {
	workspace := t.TempDir()
	app := loadLaunchConfig(t, workspace,
		`[subagents.coder_low]`,
		`[nano]`, `connection = "test"`, `model = "gpt-6-sol"`,
		`[nano.features]`, `session_naming = false`,
	)
	planner := newSQLiteBackedTestPlanner(t, app)

	parentPlan, err := planNewTestSession(context.Background(), planner, SessionRequest{
		Mode:   ModeInteractive,
		Intent: serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin()),
		InitialChat: &session.ChatDraftState{
			Agent: "coder_low",
			Settings: &session.ChatSettingsOverrides{
				Thinking: textutil.Value("high"), Supervisor: textutil.Value("off"),
				Fast: textutil.Value(false), Questions: textutil.Value(true),
				AutoCompaction: textutil.Value(true),
			},
		},
	})
	if err != nil {
		t.Fatalf("plan parent Session: %v", err)
	}
	parent := testStoreForPlannerPlan(t, planner, parentPlan)
	if err := parent.MarkModelDispatchLocked(session.LockedContract{Model: "gpt-6-sol"}); err != nil {
		t.Fatalf("lock parent Agent: %v", err)
	}
	parentID := parent.Identity().ID

	requestedRole := "fast"
	childPlan, _, err := planNewTestSessionWithOverrides(context.Background(), planner, SessionRequest{
		Mode:   ModeInteractive,
		Intent: serverapi.CreateNewSessionLaunchIntent(serverapi.PreviousSessionCreateOrigin(parentID)),
	}, serverapi.RunPromptOverrides{AgentRole: &requestedRole})
	if err != nil {
		t.Fatalf("plan child Session: %v", err)
	}
	child := testStoreForPlannerPlan(t, planner, childPlan)
	wantName := "Coder Low: " + child.Identity().ShortID.String()
	if got := child.Meta().Name; got == nil || *got != wantName {
		t.Fatalf("saved child name = %v, want %q", got, wantName)
	}
	if selected := session.ContinuationAgentRole(child.Meta()); selected == nil || *selected != "coder_low" {
		t.Fatalf("saved child Agent role = %v, want inherited coder_low", selected)
	}
	if childPlan.SessionName == nil || *childPlan.SessionName != wantName {
		t.Fatalf("child launch name = %v, want %q", childPlan.SessionName, wantName)
	}
}

func TestPlannerPreviousSessionChildWithHistoricalSeparatorOnlyAgentRemainsUnnamed(t *testing.T) {
	workspace := t.TempDir()
	app := loadLaunchConfig(t, workspace,
		`[nano]`, `connection = "test"`, `model = "gpt-6-sol"`,
		`[nano.features]`, `session_naming = false`,
	)
	app.Settings.Subagents["--_"] = config.SubagentRole{}
	planner := newSQLiteBackedTestPlanner(t, app)

	parentPlan, err := planNewTestSession(context.Background(), planner, SessionRequest{
		Mode:   ModeInteractive,
		Intent: serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin()),
		InitialChat: &session.ChatDraftState{
			Agent: "--_",
			Settings: &session.ChatSettingsOverrides{
				Thinking: textutil.Value("high"), Supervisor: textutil.Value("off"),
				Fast: textutil.Value(false), Questions: textutil.Value(true),
				AutoCompaction: textutil.Value(true),
			},
		},
	})
	if err != nil {
		t.Fatalf("plan parent Session: %v", err)
	}
	parent := testStoreForPlannerPlan(t, planner, parentPlan)
	if err := parent.MarkModelDispatchLocked(session.LockedContract{Model: "gpt-6-sol"}); err != nil {
		t.Fatalf("lock parent Agent: %v", err)
	}

	childPlan, _, err := planNewTestSessionWithOverrides(context.Background(), planner, SessionRequest{
		Mode: ModeInteractive,
		Intent: serverapi.CreateNewSessionLaunchIntent(
			serverapi.PreviousSessionCreateOrigin(parent.Identity().ID),
		),
	}, serverapi.RunPromptOverrides{})
	if err != nil {
		t.Fatalf("plan child Session: %v", err)
	}
	child := testStoreForPlannerPlan(t, planner, childPlan)
	if got := session.ContinuationAgentRole(child.Meta()); got == nil || *got != "--_" {
		t.Fatalf("saved child Agent role = %v, want preserved historical role --_", got)
	}
	if child.Meta().Name != nil || childPlan.SessionName != nil {
		t.Fatalf("historical separator-only role produced a title: saved=%v launch=%v", child.Meta().Name, childPlan.SessionName)
	}
}

func TestPlannerPreviousSessionHeadlessSubagentRemainsUnnamedWithoutNano(t *testing.T) {
	workspace := t.TempDir()
	app := loadLaunchConfig(t, workspace,
		`[subagents.coder_low]`,
		`[subagents.worker]`,
		`[nano]`, `connection = "test"`, `model = "gpt-6-sol"`,
		`[nano.features]`, `session_naming = false`,
	)
	planner := newSQLiteBackedTestPlanner(t, app)
	parentPlan, err := planNewTestSession(context.Background(), planner, SessionRequest{
		Mode:   ModeInteractive,
		Intent: serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin()),
		InitialChat: &session.ChatDraftState{
			Agent: "coder_low",
			Settings: &session.ChatSettingsOverrides{
				Thinking: textutil.Value("high"), Supervisor: textutil.Value("off"),
				Fast: textutil.Value(false), Questions: textutil.Value(true),
				AutoCompaction: textutil.Value(true),
			},
		},
	})
	if err != nil {
		t.Fatalf("plan parent Session: %v", err)
	}
	parent := testStoreForPlannerPlan(t, planner, parentPlan)

	role := "worker"
	subagentPlan, _, err := planNewTestSessionWithOverrides(context.Background(), planner, SessionRequest{
		Mode: ModeHeadless,
		Intent: serverapi.CreateNewSessionLaunchIntent(
			serverapi.ParentAgentSessionCreateOrigin(parent.Identity().ID),
		),
	}, serverapi.RunPromptOverrides{AgentRole: &role})
	if err != nil {
		t.Fatalf("plan model-spawned subagent: %v", err)
	}
	subagent := testStoreForPlannerPlan(t, planner, subagentPlan)
	if subagent.Meta().ParentAgentSessionID == nil {
		t.Fatal("model-spawned subagent has no parent-Agent ancestry")
	}

	childPlan, _, err := planNewTestSessionWithOverrides(context.Background(), planner, SessionRequest{
		Mode: ModeHeadless,
		Intent: serverapi.CreateNewSessionLaunchIntent(
			serverapi.PreviousSessionCreateOrigin(subagent.Identity().ID),
		),
	}, serverapi.RunPromptOverrides{})
	if err != nil {
		t.Fatalf("plan headless previous-Session child: %v", err)
	}
	child := testStoreForPlannerPlan(t, planner, childPlan)
	meta := child.Meta()
	if meta.Name != nil {
		t.Fatalf("headless subagent child name = %q, want unnamed", *meta.Name)
	}
	if meta.EffectiveCategory() != sessioncontract.SessionCategorySubagent || meta.ParentAgentSessionID == nil {
		t.Fatalf("headless child ancestry/category = (%v, %v), want a model-spawned subagent", meta.EffectiveCategory(), meta.ParentAgentSessionID)
	}
}

func TestPlannerInteractiveRequiresExplicitOpenOrCreateIntent(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "projects", "project-a", "sessions")
	createTestSessionInContainer(t, containerDir, "workspace-a", "/tmp/workspace-a")
	planner := newTestPlanner(config.App{
		WorkspaceRoot:   "/tmp/workspace-a",
		PersistenceRoot: root,
		Settings:        config.Settings{},
	}, containerDir)

	prepared, err := PrepareRunPromptOverridesWithContext(t.Context(), loadLaunchConfig(t, t.TempDir()), serverapi.RunPromptOverrides{}, RunPromptPreparationContext{Mode: ModeInteractive})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = planner.PlanNewSessionWithPreparedOverrides(t.Context(), SessionRequest{Mode: ModeInteractive}, prepared)
	if err == nil {
		t.Fatal("missing launch intent was accepted")
	}
}

func TestPlannerReappliesPersistedSubagentRoleSettingsOnResume(t *testing.T) {
	root := t.TempDir()
	workspace := t.TempDir()
	containerDir := filepath.Join(root, "projects", "project-a", "sessions")
	persistence := sessiontest.NewMemoryPersistence(session.EventLogVersionV2)
	store := createTestSessionInContainer(t, containerDir, "workspace-a", workspace, persistence.Options()...)
	if err := store.SetContinuationContext(session.ContinuationContext{AgentRole: sessiontest.AgentRole("smart_reviewer")}); err != nil {
		t.Fatalf("SetContinuationContext: %v", err)
	}
	loaded := loadLaunchConfig(t, workspace)
	settings := loaded.Settings
	settings.ThinkingLevel = "medium"
	settings.EnabledTools = map[toolspec.ID]bool{
		toolspec.ToolExecCommand: true,
		toolspec.ToolPatch:       true,
	}
	roleSettings := settings
	roleSettings.ThinkingLevel = "xhigh"
	roleSettings.EnabledTools = map[toolspec.ID]bool{
		toolspec.ToolExecCommand: true,
		toolspec.ToolPatch:       false,
	}
	settings.Subagents = map[string]config.SubagentRole{
		"smart_reviewer": {
			Settings: roleSettings,
			Sources:  map[string]config.Origin{"thinking_level": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}, "tools.patch": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "tools.patch"}}},
		},
	}
	planner := newPersistenceBackedTestPlanner(config.App{
		WorkspaceRoot:   workspace,
		PersistenceRoot: root,
		Settings:        settings,
		Source:          loaded.Source,
	}, containerDir, persistence)

	plan, err := planExistingTestSession(context.Background(), planner, SessionRequest{Mode: ModeInteractive, Intent: serverapi.OpenExistingSessionLaunchIntent(mustTypedIntentSessionID(t, store.Meta().SessionID))})
	if err != nil {
		t.Fatalf("plan resumed Session: %v", err)
	}
	if plan.ActiveSettings.ThinkingLevel != "xhigh" {
		t.Fatalf("thinking level = %q, want persisted subagent role xhigh", plan.ActiveSettings.ThinkingLevel)
	}
	if plan.ActiveSettings.EnabledTools[toolspec.ToolPatch] {
		t.Fatalf("patch tool should be disabled by persisted role: %+v", plan.ActiveSettings.EnabledTools)
	}
	if plan.Source.Sources["thinking_level"].Kind != config.SourceInput || plan.Source.Sources["tools.patch"].Kind != config.SourceInput {
		t.Fatalf("source report did not mark role overrides as subagent: %+v", plan.Source.Sources)
	}
	if got := plan.Continuation; got == nil || !textutil.EqualOptional(got.AgentRole, sessiontest.AgentRole("smart_reviewer")) {
		t.Fatalf("continuation = %+v, want smart_reviewer preserved", got)
	}
}

func TestResumedSessionUsesActiveProviderIdentifierWithoutPersistingIt(t *testing.T) {
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace)
	persistence := sessiontest.NewPersistence()
	containerDir := filepath.Join(t.TempDir(), "projects", testProjectID, "sessions")
	store := createTestSessionInContainer(t, containerDir, testWorkspaceContainer, workspace, persistence.Options()...)
	if err := store.MarkModelDispatchLocked(session.LockedContract{
		Model:           loaded.Settings.Model,
		EnabledTools:    []string{string(toolspec.ToolExecCommand)},
		HasEnabledTools: true,
		WebSearchMode:   loaded.Settings.WebSearch,
	}); err != nil {
		t.Fatalf("MarkModelDispatchLocked: %v", err)
	}

	reopened, err := session.Open(store.Dir(), persistence.Options()...)
	if err != nil {
		t.Fatalf("reopen session: %v", err)
	}
	loaded.Settings.ProviderIdentifier = "restarted-agent"
	plan, err := ResolvePromptFacingSnapshotPlan(loaded, reopened, false)
	if err != nil {
		t.Fatalf("ResolvePromptFacingSnapshotPlan: %v", err)
	}
	if plan.ActiveSettings.ProviderIdentifier != "restarted-agent" {
		t.Fatalf("provider identifier = %q, want restarted-agent", plan.ActiveSettings.ProviderIdentifier)
	}

	encoded, err := json.Marshal(reopened.Meta().Locked)
	if err != nil {
		t.Fatalf("marshal locked contract: %v", err)
	}
	var persisted map[string]any
	if err := json.Unmarshal(encoded, &persisted); err != nil {
		t.Fatalf("decode locked contract: %v", err)
	}
	if _, exists := persisted["provider_identifier"]; exists {
		t.Fatalf("locked contract persisted provider_identifier: %+v", persisted)
	}
}

func TestResolvePromptFacingSnapshotPlanIncludesEffectiveSessionChatSettings(t *testing.T) {
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace, `thinking_level = "medium"`)
	persistence := sessiontest.NewMemoryPersistence(session.EventLogVersionV2)
	containerDir := filepath.Join(t.TempDir(), "projects", testProjectID, "sessions")
	store := createTestSessionInContainer(t, containerDir, testWorkspaceContainer, workspace, persistence.Options()...)
	sessiontest.CommitChatSettingsTestState(t, store, func(settings *session.ChatSettingsOverrides) {
		settings.Supervisor, settings.Thinking, settings.Fast, settings.Questions, settings.AutoCompaction = textutil.Value("all"), textutil.Value("high"), textutil.Value(true), textutil.Value(true), textutil.Value(true)
	})

	plan, err := ResolvePromptFacingSnapshotPlan(loaded, store, false)
	if err != nil {
		t.Fatalf("ResolvePromptFacingSnapshotPlan: %v", err)
	}
	if plan.ActiveSettings.Reviewer.Frequency != "all" ||
		plan.ActiveSettings.ThinkingLevel != "high" ||
		!plan.ActiveSettings.PriorityRequestMode ||
		!plan.QuestionsEnabled ||
		!plan.AutoCompactionEnabled {
		t.Fatalf("snapshot effective Chat settings = %+v questions=%t auto_compaction=%t", plan.ActiveSettings, plan.QuestionsEnabled, plan.AutoCompactionEnabled)
	}
	reloaded, err := ResolvePromptFacingSnapshotConfig(loaded, store, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ConfiguredThinking != "medium" || reloaded.Settings.ThinkingLevel != "high" {
		t.Fatalf("reload Thinking: configured %q, effective %q", reloaded.ConfiguredThinking, reloaded.Settings.ThinkingLevel)
	}
}

func TestPlannerIgnoresMissingPersistedSubagentRoleOnResume(t *testing.T) {
	root := t.TempDir()
	workspace := t.TempDir()
	containerDir := filepath.Join(root, "projects", "project-a", "sessions")
	persistence := sessiontest.NewMemoryPersistence(session.EventLogVersionV2)
	store := createTestSessionInContainer(t, containerDir, "workspace-a", workspace, persistence.Options()...)
	if err := store.SetContinuationContext(session.ContinuationContext{AgentRole: sessiontest.AgentRole("deleted_role")}); err != nil {
		t.Fatalf("SetContinuationContext: %v", err)
	}
	app := loadLaunchConfig(t, workspace, `model = "gpt-6-sol"`, `thinking_level = "medium"`,
		`connection = ["a", "b"]`, `[connections.a]`, `protocol = "chatgpt-codex"`,
		`[connections.b]`, `protocol = "chatgpt-codex"`)
	app.PersistenceRoot = root
	planner := newPersistenceBackedTestPlanner(app, containerDir, persistence)
	planner.Rotation = NewConnectionRotation(testsetup.OpenStore(t, t.TempDir()), 0)

	plan, err := planExistingTestSession(context.Background(), planner, SessionRequest{Mode: ModeInteractive, Intent: serverapi.OpenExistingSessionLaunchIntent(mustTypedIntentSessionID(t, store.Meta().SessionID))})
	if err != nil {
		t.Fatalf("plan resumed Session: %v", err)
	}
	if plan.ActiveSettings.ThinkingLevel != "medium" {
		t.Fatalf("thinking level = %q, want base config when role is missing", plan.ActiveSettings.ThinkingLevel)
	}
	if got := plan.Continuation; got == nil || !textutil.EqualOptional(got.AgentRole, sessiontest.AgentRole("deleted_role")) {
		t.Fatalf("continuation = %+v, want missing role preserved", got)
	}
	if next, err := planner.Rotation.Prepare(t.Context(), app.Settings, true); err != nil || next != "b" {
		t.Fatalf("next assignment after resume = %q, %v; want b", next, err)
	}
}

func TestApplyRunPromptOverridesPreservesAgentRoleForLockedSession(t *testing.T) {
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace,
		"[subagents.old_role]",
		"model = \"gpt-6-sol\"",
		"",
		"[subagents.worker]",
		"model = \"gpt-6-luna\"",
	)

	tests := []struct {
		name      string
		persisted *string
		override  string
	}{
		{
			name:      "different role",
			persisted: sessiontest.AgentRole("old_role"),
			override:  "worker",
		},
		{
			name:      "default on a locked role",
			persisted: sessiontest.AgentRole("old_role"),
			override:  config.DefaultSubagentRole,
		},
		{
			name:      "same role",
			persisted: sessiontest.AgentRole("worker"),
			override:  "worker",
		},
		{
			name:     "named role on a locked base session",
			override: "worker",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, store := newLockedRoleOverridePlan(t, workspace, loaded.Settings, loaded.Source, tt.persisted, session.LockedContract{
				Model:        "locked-model",
				EnabledTools: []string{"shell"},
			})
			updated, _, err := applyTestRunPromptOverrides(t.Context(), plan, store, serverapi.RunPromptOverrides{AgentRole: launchTestStringPtr(tt.override)}, RunPromptOverrideOptions{})
			if err != nil {
				t.Fatalf("ApplyRunPromptOverrides: %v", err)
			}
			got := updated.Continuation
			if tt.persisted == nil {
				if got != nil && got.AgentRole != nil {
					t.Fatalf("continuation = %+v, want preserved default role", got)
				}
			} else if got == nil || !textutil.EqualOptional(got.AgentRole, tt.persisted) {
				t.Fatalf("continuation = %+v, want preserved role %q", got, *tt.persisted)
			}
			if updated.ActiveSettings.Model != "locked-model" {
				t.Fatalf("model = %q, want locked-model", updated.ActiveSettings.Model)
			}
			if got := session.ContinuationAgentRole(store.Meta()); !textutil.EqualOptional(got, tt.persisted) {
				t.Fatalf("saved continuation = %v, want %v", got, tt.persisted)
			}
		})
	}
}

func TestApplyRunPromptOverridesWithOptionsPreservesAgentRoleForLockedSession(t *testing.T) {
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace,
		"[subagents.worker]",
		"model = \"gpt-6-luna\"",
	)
	workerRole := loaded.Settings.Subagents["worker"]
	workerRole.Settings.EnabledTools = map[toolspec.ID]bool{toolspec.ToolEdit: true}
	workerRole.Sources = map[string]config.Origin{
		"model": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model"}},

		"tools.shell": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "tools.shell"}},

		"tools.patch": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "tools.patch"}},

		"tools.edit": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "tools.edit"}},
	}
	loaded.Settings.Subagents["worker"] = workerRole
	plan, store := newLockedRoleOverridePlan(t, workspace, loaded.Settings, loaded.Source, sessiontest.AgentRole("old_role"), session.LockedContract{
		Model:           "locked-model",
		EnabledTools:    []string{"shell"},
		HasEnabledTools: true,
	})
	updated, _, err := applyTestRunPromptOverrides(t.Context(), plan,
		store,
		serverapi.RunPromptOverrides{AgentRole: launchTestStringPtr("worker")},

		RunPromptOverrideOptions{})

	if err != nil {
		t.Fatalf("ApplyRunPromptOverridesWithOptions: %v", err)
	}
	if got := updated.Continuation; got == nil || !textutil.EqualOptional(got.AgentRole, sessiontest.AgentRole("old_role")) {
		t.Fatalf("continuation = %+v, want preserved old_role", got)
	}
	if updated.ActiveSettings.Model != "locked-model" {
		t.Fatalf("model = %q, want locked-model", updated.ActiveSettings.Model)
	}
	if !containsTool(updated.EnabledTools, toolspec.ToolExecCommand) || containsTool(updated.EnabledTools, toolspec.ToolEdit) {
		t.Fatalf("enabled tools = %+v, want preserved locked shell contract", updated.EnabledTools)
	}
}

func TestApplyRunPromptOverridesLockedSessionPreservesSnapshotSources(t *testing.T) {
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace)
	baseSettings := loaded.Settings
	baseSettings.Model = "locked-model"
	workerSettings := baseSettings.CloneForAgent()
	workerSettings.Model = "gpt-6-luna"
	workerSettings.ThinkingLevel = "high"
	baseSettings.Subagents = map[string]config.SubagentRole{
		"worker": {
			Settings: workerSettings,
			Sources:  map[string]config.Origin{"model": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model"}}, "thinking_level": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}},
		},
	}
	baseSource := loaded.Source
	baseSource.Sources = cloneMapOrEmpty(loaded.Source.Sources)
	baseSource.Sources["model"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model"}}

	baseSource.Sources["thinking_level"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}

	plan, store := newLockedRoleOverridePlan(t, workspace, baseSettings, baseSource, sessiontest.AgentRole("worker"), session.LockedContract{
		Model:        "locked-model",
		EnabledTools: []string{"shell"},
	})
	updated := applyRunPromptOverridesNoWarnings(t, plan, store, serverapi.RunPromptOverrides{AgentRole: launchTestStringPtr("worker")})
	if updated.ActiveSettings.Model != "locked-model" {
		t.Fatalf("model = %q, want locked-model", updated.ActiveSettings.Model)
	}
	if updated.Source.Sources["model"].Kind != config.SourceInput {
		t.Fatalf("model source = %+v, want original file source under lock", updated.Source.Sources["model"])
	}
	if updated.Source.Sources["thinking_level"].Kind != config.SourceInput {
		t.Fatalf("thinking source = %+v, want original file source under lock", updated.Source.Sources["thinking_level"])
	}
}

func newLockedRoleOverridePlan(t *testing.T, workspace string, settings config.Settings, source config.SourceReport, persistedRole *string, locked session.LockedContract) (SessionPlan, *session.Store) {
	t.Helper()
	settings = testsetup.ProviderSettings(settings)
	store := createTestSession(t, workspace)
	if persistedRole != nil {
		if err := store.SetContinuationContext(session.ContinuationContext{AgentRole: persistedRole}); err != nil {
			t.Fatalf("SetContinuationContext: %v", err)
		}
	}
	if err := store.MarkModelDispatchLocked(locked); err != nil {
		t.Fatalf("MarkModelDispatchLocked: %v", err)
	}
	effective := EffectiveSettings(settings, store.Meta().Locked)
	return sessionPlanWithSnapshot(SessionPlan{
		BaseSettings:        effective,
		ConfiguredModelName: locked.Model,
		WorkspaceRoot:       workspace,
		BaseSource:          source,
		RuntimeSettings: RuntimeSettings{
			ActiveSettings: effective,
			EnabledTools:   []toolspec.ID{toolspec.ToolExecCommand},
			Source:         source,
		},
	}, store), store
}

func TestPlannerNewChildSessionPreservesParentWorktreeContext(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	cfg := loadLaunchConfig(t, workspace)
	metadataStore := testsetup.OpenStore(t, cfg.PersistenceRoot)
	binding := testsetup.ProjectForWorkspace(t, metadataStore, cfg.WorkspaceRoot)

	siblingWorkspace := t.TempDir()
	canonicalSiblingWorkspace, err := config.CanonicalWorkspaceRoot(siblingWorkspace)
	if err != nil {
		t.Fatalf("CanonicalWorkspaceRoot sibling: %v", err)
	}
	if _, err := metadataStore.AttachWorkspaceToProject(ctx, binding.ProjectID, canonicalSiblingWorkspace); err != nil {
		t.Fatalf("AttachWorkspaceToProject sibling: %v", err)
	}
	containerDir := filepath.Join(filepath.Join(cfg.PersistenceRoot, "projects"), binding.ProjectID, "sessions")
	parent := createTestSessionInContainer(t, containerDir, filepath.Base(containerDir), cfg.WorkspaceRoot, metadataStore.AuthoritativeSessionStoreOptions()...)
	if err := parent.EnsureDurable(); err != nil {
		t.Fatalf("EnsureDurable parent: %v", err)
	}
	if err := parent.SetConnectionID("test"); err != nil {
		t.Fatalf("SetContinuationContext parent: %v", err)
	}
	if err := parent.MarkModelDispatchLocked(session.LockedContract{
		Model:             "locked-parent-model",
		EnabledTools:      []string{"shell"},
		SystemPrompt:      "parent interactive system prompt",
		HasSystemPrompt:   true,
		ReviewerPrompt:    "parent interactive reviewer prompt",
		HasReviewerPrompt: true,
	}); err != nil {
		t.Fatalf("MarkModelDispatchLocked parent: %v", err)
	}
	worktreeRoot := filepath.Join(cfg.WorkspaceRoot, "wt-review")
	if err := os.MkdirAll(filepath.Join(worktreeRoot, "pkg"), 0o755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	canonicalWorktreeRoot, err := config.CanonicalWorkspaceRoot(worktreeRoot)
	if err != nil {
		t.Fatalf("CanonicalWorkspaceRoot: %v", err)
	}
	if err := metadataStore.UpsertWorktreeRecord(ctx, metadata.WorktreeRecord{
		ID:              "worktree-review",
		WorkspaceID:     binding.WorkspaceID,
		CanonicalRoot:   canonicalWorktreeRoot,
		DisplayName:     filepath.Base(canonicalWorktreeRoot),
		Availability:    "available",
		Managed:         true,
		GitMetadataJSON: `{}`,
	}); err != nil {
		t.Fatalf("UpsertWorktreeRecord: %v", err)
	}
	if err := metadataStore.UpdateSessionExecutionTarget(ctx, metadata.SessionExecutionTargetUpdate{SessionID: parent.Meta().SessionID, Workspace: &metadata.SessionExecutionTargetUpdateWorkspace{ID: binding.WorkspaceID}, Worktree: &metadata.SessionExecutionTargetUpdateWorktree{ID: "worktree-review"}, CwdRelpath: "pkg"}); err != nil {
		t.Fatalf("UpdateSessionExecutionTarget parent: %v", err)
	}
	if err := parent.SetWorktreeReminderState(&session.WorktreeReminderState{
		Mode: session.WorktreeReminderModeEnter,
		WorktreeContext: session.WorktreeContext{
			Branch:        session.OptionalWorktreeBranch("feature/review"),
			WorktreePath:  canonicalWorktreeRoot,
			WorkspaceRoot: cfg.WorkspaceRoot,
			EffectiveCwd:  filepath.Join(canonicalWorktreeRoot, "pkg"),
		},
	}); err != nil {
		t.Fatalf("SetWorktreeReminderState parent: %v", err)
	}
	planner := Planner{
		Config:            cfg,
		ContainerDir:      containerDir,
		StoreOptions:      metadataStore.AuthoritativeSessionStoreOptions(),
		PersistedSessions: metadataStore,
		ExecutionTargets:  metadataStore,
		SessionProjects:   metadataStore, ManagedWorktreeRoots: metadataStore,
	}

	req := SessionRequest{
		Mode:   ModeInteractive,
		Intent: createNewTypedIntentWithPreviousSession(t, parent.Meta().SessionID),
	}
	child, err := planner.openStore(ctx, req)
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	plan, err := planner.planSessionWithStore(ctx, req, child)
	if err != nil {
		t.Fatalf("plan child: %v", err)
	}
	childMeta := testStoreForPlannerPlan(t, planner, plan).Meta()
	parentID, err := runtimeids.ParseSessionID(parent.Meta().SessionID)
	if err != nil {
		t.Fatalf("ParseSessionID parent: %v", err)
	}
	if childMeta.PreviousSessionID == nil || *childMeta.PreviousSessionID != parentID {
		t.Fatalf("child previous session id = %v, want %q", childMeta.PreviousSessionID, parent.Meta().SessionID)
	}
	if childMeta.Locked == nil || childMeta.Locked.Model != "locked-parent-model" {
		t.Fatalf("child locked contract = %+v, want parent model lock", childMeta.Locked)
	}
	if childMeta.Locked.SystemPrompt != "parent interactive system prompt" || !childMeta.Locked.HasSystemPrompt {
		t.Fatalf("child system prompt lock = %+v, want parent interactive prompt", childMeta.Locked)
	}
	if childMeta.Locked.ReviewerPrompt != "parent interactive reviewer prompt" || !childMeta.Locked.HasReviewerPrompt {
		t.Fatalf("child reviewer prompt lock = %+v, want parent interactive reviewer prompt", childMeta.Locked)
	}
	if childMeta.ConnectionID == nil || *childMeta.ConnectionID != "test" || plan.ActiveSettings.Connection == nil || !reflect.DeepEqual(plan.ActiveSettings.Connection, config.SingleConnection("test")) {
		t.Fatal("direct continuation did not select the configured connection")
	}
	if plan.ActiveSettings.Model != "locked-parent-model" {
		t.Fatalf("plan model = %q, want locked-parent-model", plan.ActiveSettings.Model)
	}
	if childMeta.WorktreeReminder == nil {
		t.Fatal("expected child worktree reminder")
	}
	if childMeta.WorktreeReminder.Branch == nil ||
		*childMeta.WorktreeReminder.Branch != "feature/review" ||
		childMeta.WorktreeReminder.WorktreePath != canonicalWorktreeRoot {
		t.Fatalf("child worktree reminder = %+v", childMeta.WorktreeReminder)
	}
	target, err := metadataStore.ResolveSessionExecutionTarget(ctx, childMeta.SessionID)
	if err != nil {
		t.Fatalf("ResolveSessionExecutionTarget child: %v", err)
	}
	if target.Worktree == nil || target.Worktree.Id != "worktree-review" {
		t.Fatalf("child worktree = %+v, want worktree-review", target.Worktree)
	}
	if target.CwdRelpath != "pkg" {
		t.Fatalf("child cwd relpath = %q, want pkg", target.CwdRelpath)
	}
	if target.EffectiveWorkdir != filepath.Join(canonicalWorktreeRoot, "pkg") {
		t.Fatalf("child effective workdir = %q, want %q", target.EffectiveWorkdir, filepath.Join(canonicalWorktreeRoot, "pkg"))
	}
	if !clientui.SessionExecutionTargetsEqual(plan.ExecutionTarget, target) {
		t.Fatalf("new child plan execution target = %+v, want %+v", plan.ExecutionTarget, target)
	}
	if plan.ProjectID != binding.ProjectID {
		t.Fatalf("interactive plan Project = %q, want %q", plan.ProjectID, binding.ProjectID)
	}
	reopenedPlan, err := planExistingTestSession(ctx, planner, SessionRequest{
		Mode:   ModeInteractive,
		Intent: serverapi.OpenExistingSessionLaunchIntent(mustTypedIntentSessionID(t, childMeta.SessionID)),
	})
	if err != nil {
		t.Fatalf("plan existing child: %v", err)
	}
	if !clientui.SessionExecutionTargetsEqual(reopenedPlan.ExecutionTarget, target) {
		t.Fatalf("existing child plan execution target = %+v, want %+v", reopenedPlan.ExecutionTarget, target)
	}
}

func TestPlannerHeadlessChildWithRoleUsesFreshSystemPromptSnapshot(t *testing.T) {
	workspace := t.TempDir()
	cfg := loadLaunchConfig(t, workspace)
	rolePrompt := filepath.Join(workspace, "code-review-system.md")
	if err := os.WriteFile(rolePrompt, []byte("code review system prompt"), 0o644); err != nil {
		t.Fatalf("write role prompt: %v", err)
	}
	cfg.Settings.Subagents = map[string]config.SubagentRole{
		"old_parent_role": {},
		"code_review": {
			Settings: config.Settings{
				Model:            "gpt-6-luna",
				SystemPromptFile: &config.SystemPromptFile{Path: rolePrompt, Scope: config.SystemPromptFileScopeSubagent},
				EnabledTools: map[toolspec.ID]bool{
					toolspec.ToolExecCommand: true,
					toolspec.ToolPatch:       false,
					toolspec.ToolEdit:        true,
				},
			},
			Sources: map[string]config.Origin{
				"model": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model"}},

				"system_prompt_file": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "system_prompt_file"}},

				"tools.patch": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "tools.patch"}},

				"tools.edit": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "tools.edit"}},
			},
		},
	}
	containerDir := filepath.Join(cfg.PersistenceRoot, "projects", "project-a", "sessions")
	persistence := sessiontest.NewMemoryPersistence(session.EventLogVersionV2)
	parent := createTestSessionInContainer(t, containerDir, "workspace-a", workspace, persistence.Options()...)
	if err := parent.MarkModelDispatchLocked(session.LockedContract{
		Model:           "locked-parent-model",
		EnabledTools:    []string{"shell"},
		SystemPrompt:    "parent generic system prompt",
		HasSystemPrompt: true,
	}); err != nil {
		t.Fatalf("MarkModelDispatchLocked parent: %v", err)
	}
	if err := parent.SetContinuationContext(session.ContinuationContext{
		AgentRole: sessiontest.AgentRole("old_parent_role"),
	}); err != nil {
		t.Fatalf("SetContinuationContext parent: %v", err)
	}
	planner := newPersistenceBackedTestPlanner(cfg, containerDir, persistence)
	updated, warnings, err := planNewTestSessionWithOverrides(t.Context(), planner, SessionRequest{
		Mode:   ModeHeadless,
		Intent: serverapi.CreateNewSessionLaunchIntent(serverapi.ParentAgentSessionCreateOrigin(mustTypedIntentSessionID(t, parent.Meta().SessionID))),
	}, serverapi.RunPromptOverrides{AgentRole: launchTestStringPtr("code_review")})
	if err != nil {
		t.Fatalf("plan child: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %+v", warnings)
	}
	if childLocked := updated.Locked; childLocked != nil {
		t.Fatalf("child lock = %+v, want headless child to use its own role contract", childLocked)
	}
	if updated.ActiveSettings.Model != "gpt-6-luna" {
		t.Fatalf("active model = %q, want role model", updated.ActiveSettings.Model)
	}
	if containsTool(updated.EnabledTools, toolspec.ToolPatch) || !containsTool(updated.EnabledTools, toolspec.ToolEdit) {
		t.Fatalf("enabled tools = %+v, want role tools", updated.EnabledTools)
	}
	if updated.ActiveSettings.SystemPromptFile == nil || updated.ActiveSettings.SystemPromptFile.Path != rolePrompt {
		t.Fatalf("active system prompt file = %+v, want role prompt %q", updated.ActiveSettings.SystemPromptFile, rolePrompt)
	}
	if got := updated.Continuation; got == nil || !textutil.EqualOptional(got.AgentRole, sessiontest.AgentRole("code_review")) {
		t.Fatalf("child continuation = %+v, want only selected role persisted", got)
	}
	if got := testStoreForPlannerPlan(t, planner, updated).Meta().Continuation; got == nil || !textutil.EqualOptional(got.AgentRole, sessiontest.AgentRole("code_review")) {
		t.Fatalf("saved child continuation = %+v, want code_review", got)
	}
}

func TestPlannerNewChildSessionFallsBackWhenParentExecutionTargetIsNotMetadataBacked(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "projects", "project-a", "sessions")
	persistence := sessiontest.NewMemoryPersistence(session.EventLogVersionV2)
	parent := createTestSessionInContainer(t, containerDir, "workspace-a", "/tmp/workspace-a", persistence.Options()...)
	if err := parent.SetWorktreeReminderState(&session.WorktreeReminderState{
		Mode: session.WorktreeReminderModeEnter,
		WorktreeContext: session.WorktreeContext{
			Branch:        session.OptionalWorktreeBranch("feature/file-backed"),
			WorktreePath:  "/tmp/worktree-a",
			WorkspaceRoot: "/tmp/workspace-a",
			EffectiveCwd:  "/tmp/worktree-a/pkg",
		},
	}); err != nil {
		t.Fatalf("SetWorktreeReminderState parent: %v", err)
	}
	planner := newPersistenceBackedTestPlanner(config.App{
		WorkspaceRoot:   "/tmp/workspace-a",
		PersistenceRoot: root,
	}, containerDir, persistence)

	plan, err := planNewTestSession(context.Background(), planner, SessionRequest{
		Mode:   ModeInteractive,
		Intent: createNewTypedIntentWithPreviousSession(t, parent.Meta().SessionID),
	})
	if err != nil {
		t.Fatalf("plan child: %v", err)
	}
	childMeta := testStoreForPlannerPlan(t, planner, plan).Meta()
	parentID, err := runtimeids.ParseSessionID(parent.Meta().SessionID)
	if err != nil {
		t.Fatalf("ParseSessionID parent: %v", err)
	}
	if childMeta.PreviousSessionID == nil || *childMeta.PreviousSessionID != parentID {
		t.Fatalf("previous session id = %v, want %q", childMeta.PreviousSessionID, parent.Meta().SessionID)
	}
	if childMeta.WorktreeReminder == nil ||
		childMeta.WorktreeReminder.Branch == nil ||
		*childMeta.WorktreeReminder.Branch != "feature/file-backed" {
		t.Fatalf("worktree reminder = %+v, want parent reminder copied", childMeta.WorktreeReminder)
	}
}

func TestPlannerNewChildSessionResolvesPreviousSessionAcrossProjectContainers(t *testing.T) {
	root := t.TempDir()
	containerA := filepath.Join(root, "projects", "project-a", "sessions")
	containerB := filepath.Join(root, "projects", "project-b", "sessions")
	persistence := sessiontest.NewMemoryPersistence(session.EventLogVersionV2)
	parent := createTestSessionInContainer(t, containerB, "workspace-b", "/tmp/workspace-b", persistence.Options()...)
	if err := parent.MarkModelDispatchLocked(session.LockedContract{Model: "foreign-parent-model"}); err != nil {
		t.Fatalf("MarkModelDispatchLocked parent: %v", err)
	}
	if err := parent.SetConnectionID("test"); err != nil {
		t.Fatalf("SetContinuationContext parent: %v", err)
	}
	planner := newPersistenceBackedTestPlanner(config.App{
		WorkspaceRoot:   "/tmp/workspace-a",
		PersistenceRoot: root,
	}, containerA, persistence)

	plan, err := planNewTestSession(context.Background(), planner, SessionRequest{
		Mode:   ModeInteractive,
		Intent: createNewTypedIntentWithPreviousSession(t, parent.Meta().SessionID),
	})
	if err != nil {
		t.Fatalf("plan child: %v", err)
	}
	childMeta := testStoreForPlannerPlan(t, planner, plan).Meta()
	parentID, err := runtimeids.ParseSessionID(parent.Meta().SessionID)
	if err != nil {
		t.Fatalf("ParseSessionID parent: %v", err)
	}
	if childMeta.PreviousSessionID == nil || *childMeta.PreviousSessionID != parentID {
		t.Fatalf("previous session id = %v, want %q", childMeta.PreviousSessionID, parent.Meta().SessionID)
	}
	if childMeta.WorkspaceRoot != "/tmp/workspace-b" || childMeta.WorkspaceContainer != "workspace-b" {
		t.Fatalf("child workspace context = root %q container %q, want source session", childMeta.WorkspaceRoot, childMeta.WorkspaceContainer)
	}
	if childMeta.Locked == nil || childMeta.Locked.Model != "foreign-parent-model" {
		t.Fatalf("locked contract = %+v, want source session lock copied", childMeta.Locked)
	}
	if childMeta.ConnectionID == nil || *childMeta.ConnectionID != "test" {
		t.Fatal("child Session did not select the configured connection")
	}
}

func TestPlannerInitializesChildFromSourceMetadataWithoutOpeningSessionDirectory(t *testing.T) {
	tests := []struct {
		name       string
		mode       Mode
		origin     func(runtimeids.SessionID) serverapi.SessionCreateOrigin
		assertMeta func(*testing.T, session.Meta, runtimeids.SessionID)
	}{
		{
			name: "previous session",
			mode: ModeInteractive,
			origin: func(sourceID runtimeids.SessionID) serverapi.SessionCreateOrigin {
				return serverapi.PreviousSessionCreateOrigin(sourceID)
			},
			assertMeta: func(t *testing.T, meta session.Meta, sourceID runtimeids.SessionID) {
				t.Helper()
				if meta.PreviousSessionID == nil || *meta.PreviousSessionID != sourceID {
					t.Fatalf("previous session id = %v, want %q", meta.PreviousSessionID, sourceID)
				}
				if meta.Locked == nil || meta.Locked.Model != "source-model" {
					t.Fatalf("locked contract = %+v, want source model", meta.Locked)
				}
				if meta.ConnectionID == nil || *meta.ConnectionID != "a" {
					t.Fatalf("fresh child binding = %v, want a", meta.ConnectionID)
				}
			},
		},
		{
			name: "parent agent",
			mode: ModeHeadless,
			origin: func(sourceID runtimeids.SessionID) serverapi.SessionCreateOrigin {
				return serverapi.ParentAgentSessionCreateOrigin(sourceID)
			},
			assertMeta: func(t *testing.T, meta session.Meta, sourceID runtimeids.SessionID) {
				t.Helper()
				if meta.ParentAgentSessionID == nil || *meta.ParentAgentSessionID != sourceID {
					t.Fatalf("parent agent session id = %v, want %q", meta.ParentAgentSessionID, sourceID)
				}
				if meta.Locked != nil {
					t.Fatalf("locked contract = %+v, want fresh parent-agent contract", meta.Locked)
				}
				if got := session.ContinuationAgentRole(meta); got == nil || *got != config.DefaultSubagentRole {
					t.Fatalf("continuation = %v, want headless default role", got)
				}
				if meta.ConnectionID == nil || *meta.ConnectionID != "a" {
					t.Fatalf("fresh child binding = %v, want a", meta.ConnectionID)
				}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			containerDir := filepath.Join(root, "projects", "project-a", "sessions")
			persistence := sessiontest.NewMemoryPersistence(session.EventLogVersionV2)
			source := createTestSessionInContainer(t, containerDir, "source-workspace", "/tmp/source-workspace", persistence.Options()...)
			if err := source.MarkModelDispatchLocked(session.LockedContract{Model: "source-model"}); err != nil {
				t.Fatalf("MarkModelDispatchLocked source: %v", err)
			}
			if err := source.SetConnectionID("test"); err != nil {
				t.Fatalf("SetContinuationContext source: %v", err)
			}
			record, err := persistence.ResolvePersistedSession(context.Background(), source.Meta().SessionID)
			if err != nil {
				t.Fatalf("ResolvePersistedSession source: %v", err)
			}
			record.SessionDir = filepath.Join(t.TempDir(), "must-not-open")
			resolver := &metadataOnlyAncestryResolver{
				base: persistence,
				records: map[string]session.PersistedSessionRecord{
					source.Meta().SessionID: record,
				},
			}
			app := loadLaunchConfig(t, "/tmp/child-workspace", `model = "gpt-6-sol"`, `max_subagent_depth = 2`)
			app.PersistenceRoot = root
			planner := newPersistenceBackedTestPlanner(app, containerDir, persistence)
			planner.PersistedSessions = resolver
			selection := config.ConnectionSelection{"a", "test"}
			planner.Config.Settings.Connection = &selection
			planner.Config.Settings.ConnectionOrder = []config.ConnectionID{"a", "test"}
			planner.Config.Settings.Connections = map[config.ConnectionID]config.ProviderConnection{
				"a":    {Protocol: config.ConnectionChatGPT},
				"test": {Protocol: config.ConnectionChatGPT},
			}
			planner.Rotation = NewConnectionRotation(testsetup.OpenStore(t, t.TempDir()), 0)
			sourceID := mustTypedIntentSessionID(t, source.Meta().SessionID)

			plan, err := planNewTestSession(context.Background(), planner, SessionRequest{
				Mode:   test.mode,
				Intent: serverapi.CreateNewSessionLaunchIntent(test.origin(sourceID)),
			})
			if err != nil {
				t.Fatalf("plan child: %v", err)
			}
			childMeta := testStoreForPlannerPlan(t, planner, plan).Meta()
			if childMeta.WorkspaceRoot != "/tmp/source-workspace" || childMeta.WorkspaceContainer != "source-workspace" {
				t.Fatalf("child workspace = root %q container %q, want source metadata", childMeta.WorkspaceRoot, childMeta.WorkspaceContainer)
			}
			test.assertMeta(t, childMeta, sourceID)
			next, err := planner.Rotation.Prepare(t.Context(), planner.Config.Settings, true)
			want := config.ConnectionID("test")
			if err != nil || next != want {
				t.Fatalf("next allocation = %v, %v; want %v", next, err, want)
			}
		})
	}
}

func TestPlannerNewChildSessionRetainsDurableChildWhenExecutionTargetCopyFails(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	cfg := loadLaunchConfig(t, workspace)
	metadataStore := testsetup.OpenStore(t, cfg.PersistenceRoot)
	binding := testsetup.ProjectForWorkspace(t, metadataStore, cfg.WorkspaceRoot)

	containerDir := filepath.Join(filepath.Join(cfg.PersistenceRoot, "projects"), binding.ProjectID, "sessions")
	parent := createTestSessionInContainer(t, containerDir, filepath.Base(containerDir), cfg.WorkspaceRoot, metadataStore.AuthoritativeSessionStoreOptions()...)
	if err := parent.EnsureDurable(); err != nil {
		t.Fatalf("EnsureDurable parent: %v", err)
	}
	worktreeRoot := filepath.Join(cfg.WorkspaceRoot, "wt-review")
	if err := os.MkdirAll(worktreeRoot, 0o755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	canonicalWorktreeRoot, err := config.CanonicalWorkspaceRoot(worktreeRoot)
	if err != nil {
		t.Fatalf("CanonicalWorkspaceRoot: %v", err)
	}
	if err := metadataStore.UpsertWorktreeRecord(ctx, metadata.WorktreeRecord{
		ID:              "worktree-review",
		WorkspaceID:     binding.WorkspaceID,
		CanonicalRoot:   canonicalWorktreeRoot,
		DisplayName:     filepath.Base(canonicalWorktreeRoot),
		Availability:    "available",
		Managed:         true,
		GitMetadataJSON: `{}`,
	}); err != nil {
		t.Fatalf("UpsertWorktreeRecord: %v", err)
	}
	if err := metadataStore.UpdateSessionExecutionTarget(ctx, metadata.SessionExecutionTargetUpdate{SessionID: parent.Meta().SessionID, Workspace: &metadata.SessionExecutionTargetUpdateWorkspace{ID: binding.WorkspaceID}, Worktree: &metadata.SessionExecutionTargetUpdateWorktree{ID: "worktree-review"}, CwdRelpath: "."}); err != nil {
		t.Fatalf("UpdateSessionExecutionTarget parent: %v", err)
	}
	beforeEntries, err := os.ReadDir(containerDir)
	if err != nil {
		t.Fatalf("read container before plan: %v", err)
	}
	failingStore := &failingUpdateMetadataExecutionTargetStore{base: metadataStore, updateErr: session.ErrSessionNotFound}
	planner := Planner{
		Config:            cfg,
		ContainerDir:      containerDir,
		StoreOptions:      metadataStore.AuthoritativeSessionStoreOptions(),
		PersistedSessions: metadataStore,
		ExecutionTargets:  failingStore,
	}

	_, err = planNewTestSession(context.Background(), planner, SessionRequest{
		Mode:   ModeInteractive,
		Intent: createNewTypedIntentWithPreviousSession(t, parent.Meta().SessionID),
	})
	if !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("launch error = %v, want session not found from metadata target update", err)
	}
	if strings.TrimSpace(failingStore.updatedSessionID) == "" {
		t.Fatal("expected child execution target update to be attempted")
	}
	if _, err := session.ResolvePersistedSessionRecord(ctx, metadataStore, failingStore.updatedSessionID); err != nil {
		t.Fatalf("saved child after target assignment failure: %v", err)
	}
	if _, err := os.Stat(filepath.Join(containerDir, failingStore.updatedSessionID)); err != nil {
		t.Fatalf("child session dir after target assignment failure: %v", err)
	}
	afterEntries, err := os.ReadDir(containerDir)
	if err != nil {
		t.Fatalf("read container after plan: %v", err)
	}
	if len(afterEntries) != len(beforeEntries)+1 {
		t.Fatalf("session dirs after failed plan = %d, want %d", len(afterEntries), len(beforeEntries)+1)
	}
}

func TestPlannerNewSessionHonorsCanceledContextBeforeDurableCreation(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "projects", "project-a", "sessions")
	app := loadLaunchConfig(t, "/tmp/workspace-a")
	app.PersistenceRoot = root
	planner := Planner{Config: app, ContainerDir: containerDir}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := planNewTestSession(ctx, planner, SessionRequest{
		Mode:   ModeInteractive,
		Intent: serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin()),
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("launch error = %v, want context canceled", err)
	}
	if _, err := os.Stat(containerDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("container stat error = %v, want not exist", err)
	}
}

func TestPlannerNewChildSessionHonorsCanceledContextBeforeParentCopy(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "projects", "project-a", "sessions")
	parent := createTestSessionInContainer(t, containerDir, "workspace-a", "/tmp/workspace-a")
	app := loadLaunchConfig(t, "/tmp/workspace-a")
	app.PersistenceRoot = root
	planner := Planner{
		Config:            app,
		ContainerDir:      containerDir,
		PersistedSessions: sessiontest.NewMemoryPersistence(session.EventLogVersionV2),
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := planNewTestSession(ctx, planner, SessionRequest{
		Mode:   ModeInteractive,
		Intent: createNewTypedIntentWithPreviousSession(t, parent.Meta().SessionID),
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("launch error = %v, want context canceled", err)
	}
}

func TestApplyRunPromptOverridesOverridesHeadlessSettingsWithoutMutatingBasePlan(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace)
	settings := loaded.Settings
	settings.Model = "base-model"
	settings.ThinkingLevel = "low"
	settings.Theme = "dark"
	settings.EnabledTools = map[toolspec.ID]bool{toolspec.ToolExecCommand: true}
	settings.Timeouts = config.Timeouts{ModelRequestSeconds: 100}
	loaded.Settings = settings
	plan, store := newLoadedConfigPlan(t, workspace, loaded)

	updated := applyRunPromptOverridesNoWarnings(t, plan, store, serverapi.RunPromptOverrides{
		Model:               "gpt-6-luna",
		ThinkingLevel:       "medium",
		Theme:               "light",
		ModelTimeoutSeconds: 12,
		Tools:               "shell,patch",
	})

	if updated.ActiveSettings.Model != "gpt-6-luna" {
		t.Fatalf("model = %q, want gpt-6-luna", updated.ActiveSettings.Model)
	}
	if updated.ConfiguredModelName != "gpt-6-luna" {
		t.Fatalf("configured model = %q, want gpt-6-luna", updated.ConfiguredModelName)
	}
	if updated.ActiveSettings.ThinkingLevel != "medium" {
		t.Fatalf("thinking level = %q, want medium", updated.ActiveSettings.ThinkingLevel)
	}
	if updated.ActiveSettings.Theme != "light" {
		t.Fatalf("theme = %q, want light", updated.ActiveSettings.Theme)
	}
	if updated.ActiveSettings.Timeouts.ModelRequestSeconds != 12 {
		t.Fatalf("timeouts = %+v, want model_request_seconds=12", updated.ActiveSettings.Timeouts)
	}
	if len(updated.EnabledTools) != 2 || updated.EnabledTools[0] != toolspec.ToolExecCommand || updated.EnabledTools[1] != toolspec.ToolPatch {
		t.Fatalf("enabled tools = %+v, want patch+shell", updated.EnabledTools)
	}
	if plan.ActiveSettings.Model != "base-model" {
		t.Fatalf("base plan mutated: %+v", plan.ActiveSettings)
	}
}

func TestApplyRunPromptOverridesPreservesExplicitThinkingOverSessionSetting(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace)
	plan, store := newLoadedConfigPlan(t, workspace, loaded)
	sessiontest.CommitChatSettingsTestState(t, store, func(settings *session.ChatSettingsOverrides) { settings.Thinking = textutil.Value("low") })

	updated, warnings, err := applyTestRunPromptOverrides(t.Context(), plan,
		store,
		serverapi.RunPromptOverrides{ThinkingLevel: "high"},

		RunPromptOverrideOptions{})

	if err != nil {
		t.Fatalf("apply prepared overrides: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %+v", warnings)
	}
	if updated.ActiveSettings.ThinkingLevel != "high" {
		t.Fatalf("thinking level = %q, want explicit override high", updated.ActiveSettings.ThinkingLevel)
	}
	if !updated.ThinkingOverrideExplicit {
		t.Fatal("explicit Thinking override marker = false, want true")
	}
}

func TestApplyRunPromptOverridesRejectsPersistedThinkingUnsupportedByModelOverride(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace)
	loaded.Settings.Model = "gpt-6-sol"
	loaded.Settings.ThinkingLevel = "high"
	plan, store := newLoadedConfigPlan(t, workspace, loaded)
	sessiontest.CommitChatSettingsTestState(t, store, func(settings *session.ChatSettingsOverrides) { settings.Thinking = textutil.Value("ultra") })

	_, _, err := applyTestRunPromptOverrides(t.Context(), plan,
		store,
		serverapi.RunPromptOverrides{Model: "gpt-6-sol"},

		RunPromptOverrideOptions{})

	if err == nil {
		t.Fatal("prepared overrides accepted persisted ultra Thinking for gpt-6-sol")
	}
}

func TestApplyRunPromptOverridesValidatesExplicitThinkingInsteadOfPersistedThinking(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace)
	loaded.Settings.Model = "gpt-6-sol"
	loaded.Settings.ThinkingLevel = "high"
	plan, store := newLoadedConfigPlan(t, workspace, loaded)
	sessiontest.CommitChatSettingsTestState(t, store, func(settings *session.ChatSettingsOverrides) { settings.Thinking = textutil.Value("ultra") })

	updated, _, err := applyTestRunPromptOverrides(t.Context(), plan,
		store,
		serverapi.RunPromptOverrides{Model: "gpt-6-sol", ThinkingLevel: "high"},

		RunPromptOverrideOptions{})

	if err != nil {
		t.Fatalf("apply prepared overrides: %v", err)
	}
	if updated.ActiveSettings.ThinkingLevel != "high" {
		t.Fatalf("thinking level = %q, want explicit high", updated.ActiveSettings.ThinkingLevel)
	}
}

func TestApplyPreparedRunPromptOverridesRejectsPersistedFastUnsupportedByActiveProvider(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace,
		"model = \"gpt-6-sol\"",
		"connection = \"custom\"",
		"[connections.custom]",
		"protocol = \"responses\"",
		"endpoint = \"https://example.test/v1\"",
	)
	plan, store := newLoadedConfigPlan(t, workspace, loaded)
	sessiontest.CommitChatSettingsTestState(t, store, func(settings *session.ChatSettingsOverrides) { settings.Fast = textutil.Value(true) })
	prepared, err := PrepareRunPromptOverridesWithContext(t.Context(), loaded, serverapi.RunPromptOverrides{}, RunPromptPreparationContext{Mode: ModeInteractive})
	if err != nil {
		t.Fatalf("prepare run prompt overrides: %v", err)
	}

	_, _, err = (Planner{ContainerDir: filepath.Dir(store.Dir())}).ApplyPreparedRunPromptOverridesWithStore(
		plan,
		store,
		prepared,
		RunPromptOverrideOptions{},
	)
	if err == nil {
		t.Fatal("ApplyPreparedRunPromptOverridesWithStore accepted persisted Fast for third-party provider")
	}
}

func TestApplyPreparedRunPromptOverridesRejectsPersistedThinkingUnsupportedAfterConfigModelChange(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace)
	loaded.Settings.Model = "gpt-6-sol"
	loaded.Settings.ThinkingLevel = "high"
	plan, store := newLoadedConfigPlan(t, workspace, loaded)
	sessiontest.CommitChatSettingsTestState(t, store, func(settings *session.ChatSettingsOverrides) { settings.Thinking = textutil.Value("ultra") })

	reloaded := loaded
	reloaded.Settings.Model = "gpt-6-sol"
	prepared, err := PrepareRunPromptOverridesWithContext(t.Context(), reloaded, serverapi.RunPromptOverrides{}, RunPromptPreparationContext{Mode: ModeInteractive})
	if err != nil {
		t.Fatalf("prepare run prompt overrides: %v", err)
	}
	plan.ActiveSettings = reloaded.Settings
	_, _, err = (Planner{ContainerDir: filepath.Dir(store.Dir())}).ApplyPreparedRunPromptOverridesWithStore(
		plan,
		store,
		prepared,
		RunPromptOverrideOptions{},
	)
	if err == nil {
		t.Fatal("ApplyPreparedRunPromptOverridesWithStore accepted persisted ultra Thinking after config changed to gpt-6-sol")
	}
}

func TestApplyPreparedRunPromptOverridesWithoutRolePreservesConfiguredModelAndContinuation(t *testing.T) {
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace)
	plan, store := newLoadedConfigPlan(t, workspace, loaded)
	overrides := serverapi.RunPromptOverrides{
		Model: "gpt-6-luna",
	}

	updated, _, err := applyTestRunPromptOverrides(t.Context(), plan, store, overrides, RunPromptOverrideOptions{})
	if err != nil {
		t.Fatalf("ApplyPreparedRunPromptOverrides: %v", err)
	}
	if updated.ActiveSettings.Model != "gpt-6-luna" {
		t.Fatalf("model = %q, want gpt-6-luna", updated.ActiveSettings.Model)
	}
	if updated.ConfiguredModelName != "gpt-6-luna" {
		t.Fatalf("configured model = %q, want gpt-6-luna", updated.ConfiguredModelName)
	}
}

func TestApplyRunPromptOverridesRejectsInvalidAgentRole(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	for _, role := range []string{"fast!", "none", "self"} {
		t.Run(role, func(t *testing.T) {
			plan, store := newSettingsPlan(t, workspace, config.Settings{Model: "gpt-6-sol"})
			_, _, err := applyTestRunPromptOverrides(t.Context(), plan, store, serverapi.RunPromptOverrides{AgentRole: launchTestStringPtr(role)}, RunPromptOverrideOptions{})
			if err == nil {
				t.Fatal("expected invalid agent role to fail")
			}
			if !errors.Is(err, errInvalidAgentRole) {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestUnpreparedAgentCannotChangeContinuation(t *testing.T) {
	workspace := t.TempDir()
	plan, store := newLoadedConfigPlan(t, workspace, loadLaunchConfig(t, workspace))
	invalid := PreparedRunPromptOverrides{agentRole: serverapi.RunPromptAgentRoleOverride{Present: true, Role: "worker"}}
	_, _, err := (Planner{}).ApplyPreparedRunPromptOverridesWithStore(plan, store, invalid, RunPromptOverrideOptions{})
	if err == nil || session.ContinuationAgentRole(store.Meta()) != nil {
		t.Fatalf("unprepared Agent changed continuation or succeeded: %+v, %v", store.Meta().Continuation, err)
	}
}

func TestApplyRunPromptOverridesKeepsExplicitToolSourcesWhenOnlyModelOverrides(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace)
	settings := loaded.Settings
	settings.Model = "gpt-6-sol"
	settings.EnabledTools = map[toolspec.ID]bool{toolspec.ToolExecCommand: true}
	source := loaded.Source
	source.Sources = cloneMapOrEmpty(loaded.Source.Sources)
	source.Sources["tools.shell"] = config.Origin{Kind: config.SourceCLI,
		Property: config.PropertyAddress{Key: "tools.shell"}, Option: func() *string {
			value := "--tools.shell"
			return &value
		}()}

	source.Sources["tools.patch"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "tools.patch"}}

	source.Sources["tools.edit"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "tools.edit"}}

	plan, store := newSettingsPlanWithSource(t, workspace, settings, source)

	updated := applyRunPromptOverridesNoWarnings(t, plan, store, serverapi.RunPromptOverrides{Model: "gpt-6-luna"})
	if updated.ActiveSettings.Model != "gpt-6-luna" {
		t.Fatalf("model = %q, want gpt-6-luna", updated.ActiveSettings.Model)
	}
	if len(updated.EnabledTools) != 1 || updated.EnabledTools[0] != toolspec.ToolExecCommand {
		t.Fatalf("enabled tools = %+v, want shell only", updated.EnabledTools)
	}
	if updated.Source.Sources["tools.shell"].Kind != config.SourceCLI {
		t.Fatalf("tool source = %+v, want cli", updated.Source.Sources["tools.shell"])
	}
}

func TestApplyRunPromptOverridesFastRoleWarnsWhenHeuristicDoesNothing(t *testing.T) {
	for _, protocol := range []string{"responses", "grok-cli-proxy", "grok-oauth-api", "grok-api-key"} {
		t.Run(protocol, func(t *testing.T) {
			workspace := t.TempDir()
			lines := []string{
				"model = \"gpt-6-sol\"",
				"connection = \"custom\"",
				"[connections.custom]",
				"protocol = \"" + protocol + "\"",
			}
			if protocol == "responses" {
				lines = append(lines, "endpoint = \"https://example.test/v1\"")
			} else {
				lines[0] = "model = \"grok-4.7\""
				if protocol == "grok-api-key" {
					lines = append(lines, "environment_variable = \"XAI_API_KEY\"")
				}
				lines = append(lines, "[connections.custom.provider_capabilities]", "provider_id = \"openai\"", "supports_responses_api = true")
			}
			loaded := loadLaunchConfig(t, workspace, lines...)
			plan, store := newLoadedConfigPlan(t, workspace, loaded)

			updated, warnings, err := applyTestRunPromptOverrides(t.Context(), plan, store, serverapi.RunPromptOverrides{AgentRole: launchTestStringPtr(config.BuiltInSubagentRoleFast)}, RunPromptOverrideOptions{})
			if err != nil {
				t.Fatalf("ApplyRunPromptOverrides: %v", err)
			}
			if updated.ActiveSettings.Model != loaded.Settings.Model {
				t.Fatalf("model = %q, want %q", updated.ActiveSettings.Model, loaded.Settings.Model)
			}
			if protocol == "responses" && (len(warnings) != 1 || warnings[0] != fastRoleSameAsMainWarning) {
				t.Fatalf("unexpected warnings: %+v", warnings)
			}
		})
	}
}

func TestApplyRunPromptOverridesFastRoleAppliesBuiltInHeuristics(t *testing.T) {
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace)
	plan, store := newLoadedConfigPlan(t, workspace, loaded)

	updated := applyRunPromptOverridesNoWarnings(t, plan, store, serverapi.RunPromptOverrides{AgentRole: launchTestStringPtr(config.BuiltInSubagentRoleFast)})
	if updated.ActiveSettings.Model != "gpt-6-luna" {
		t.Fatalf("model = %q, want gpt-6-luna", updated.ActiveSettings.Model)
	}
	if !updated.ActiveSettings.PriorityRequestMode {
		t.Fatal("expected priority request mode enabled for fast role")
	}
	if updated.ActiveSettings.Reviewer.Model != "gpt-6-luna" {
		t.Fatalf("reviewer model = %q, want gpt-6-luna", updated.ActiveSettings.Reviewer.Model)
	}
	if updated.ActiveSettings.ModelContextWindow != 272_000 {
		t.Fatalf("context window = %d, want 272000", updated.ActiveSettings.ModelContextWindow)
	}
	if updated.ConfiguredModelName != "gpt-6-luna" {
		t.Fatalf("configured model = %q, want gpt-6-luna", updated.ConfiguredModelName)
	}
}

func TestApplyRunPromptOverridesDerivesRoleContextBudgets(t *testing.T) {
	tests := []struct {
		name          string
		configLines   []string
		overrides     serverapi.RunPromptOverrides
		wantModel     string
		wantWindow    int
		wantThreshold int
		wantLead      int
	}{
		{
			name: "role model derives budget while preserving explicit base lead",
			configLines: []string{
				"model = \"gpt-6-sol\"",
				"pre_submit_compaction_lead_tokens = 35000",
				"[subagents.fast]",
				"model = \"gpt-5.6-terra\"",
			},
			overrides:     serverapi.RunPromptOverrides{AgentRole: launchTestStringPtr(config.BuiltInSubagentRoleFast)},
			wantModel:     "gpt-5.6-terra",
			wantWindow:    372_000,
			wantThreshold: 353_400,
			wantLead:      35_000,
		},
		{
			name: "CLI model repairs role-derived window and preserves explicit role threshold",
			configLines: []string{
				"model = \"gpt-6-sol\"",
				"[subagents.worker]",
				"model = \"gpt-5.6-terra\"",
				"context_compaction_threshold_tokens = 201000",
				"pre_submit_compaction_lead_tokens = 1000",
			},
			overrides: serverapi.RunPromptOverrides{
				AgentRole: launchTestStringPtr("worker"),
				Model:     "gpt-6-luna",
			},
			wantModel:     "gpt-6-luna",
			wantWindow:    272_000,
			wantThreshold: 201_000,
			wantLead:      1_000,
		},
		{
			name: "explicit role window derives only the omitted threshold",
			configLines: []string{
				"model = \"gpt-6-sol\"",
				"pre_submit_compaction_lead_tokens = 35000",
				"[subagents.fast]",
				"model = \"gpt-6-astra\"",
				"model_context_window = 100000",
			},
			overrides:     serverapi.RunPromptOverrides{AgentRole: launchTestStringPtr(config.BuiltInSubagentRoleFast)},
			wantModel:     "gpt-6-astra",
			wantWindow:    100_000,
			wantThreshold: 95_000,
			wantLead:      35_000,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workspace := t.TempDir()
			plan, store := newLoadedConfigPlan(t, workspace, loadLaunchConfig(t, workspace, tt.configLines...))
			updated := applyRunPromptOverridesNoWarnings(t, plan, store, tt.overrides)

			if got := updated.ActiveSettings.Model; got != tt.wantModel {
				t.Fatalf("model = %q, want %q", got, tt.wantModel)
			}
			if got := updated.ActiveSettings.ModelContextWindow; got != tt.wantWindow {
				t.Fatalf("context window = %d, want %d", got, tt.wantWindow)
			}
			if got := updated.ActiveSettings.ContextCompactionThresholdTokens; got != tt.wantThreshold {
				t.Fatalf("compaction threshold = %d, want %d", got, tt.wantThreshold)
			}
			if got := config.SpeculativeCompactionTriggerTokens(tt.wantWindow, updated.ActiveSettings.PreSubmitCompactionLeadTokens); got != tt.wantWindow-tt.wantLead {
				t.Fatalf("speculative trigger = %d, want %d", got, tt.wantWindow-tt.wantLead)
			}
		})
	}
}

func TestPrepareRunPromptOverridesLockedSessionFastRoleUsesLockedModelForProviderHeuristic(t *testing.T) {
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace,
		"model = \"claude-opus-4-6\"",
	)
	locked := &session.LockedContract{Model: "gpt-6-sol", HasEnabledTools: true}

	prepared, err := PrepareRunPromptOverridesWithContext(t.Context(), loaded, serverapi.RunPromptOverrides{
		AgentRole: launchTestStringPtr(config.BuiltInSubagentRoleFast),
		Tools:     "shell",
	}, RunPromptPreparationContext{Mode: ModeInteractive, LockedContract: locked})

	if err != nil {
		t.Fatalf("prepare locked Session run prompt overrides: %v", err)
	}
	if prepared.target.Settings.Model != locked.Model {
		t.Fatalf("model = %q, want locked model %q", prepared.target.Settings.Model, locked.Model)
	}
	if !prepared.target.Settings.PriorityRequestMode {
		t.Fatal("expected fast heuristic priority mode")
	}
	if len(prepared.target.EnabledTools) != 0 {
		t.Fatalf("enabled tools = %v, want explicitly locked empty toolset", prepared.target.EnabledTools)
	}
}

func TestPlannerResumePersistedRoleRejectsContextWindowBelowMinimum(t *testing.T) {
	root := t.TempDir()
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace)
	roleSettings := loaded.Settings
	roleSettings.ModelContextWindow = 39_999
	roleSettings.ContextCompactionThresholdTokens = 38_000
	loaded.Settings.Subagents = map[string]config.SubagentRole{
		"worker": {
			Settings: roleSettings,
			Sources:  map[string]config.Origin{"model_context_window": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model_context_window"}}, "context_compaction_threshold_tokens": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "context_compaction_threshold_tokens"}}},
		},
	}
	containerDir := filepath.Join(root, "projects", "project-a", "sessions")
	persistence := sessiontest.NewMemoryPersistence(session.EventLogVersionV2)
	store := createTestSessionInContainer(t, containerDir, "workspace-a", workspace, persistence.Options()...)
	if err := store.SetContinuationContext(session.ContinuationContext{AgentRole: sessiontest.AgentRole("worker")}); err != nil {
		t.Fatalf("SetContinuationContext: %v", err)
	}
	planner := newPersistenceBackedTestPlanner(config.App{
		WorkspaceRoot:   workspace,
		PersistenceRoot: root,
		Settings:        loaded.Settings,
		Source:          loaded.Source,
	}, containerDir, persistence)

	if _, err := planExistingTestSession(context.Background(), planner, SessionRequest{Mode: ModeInteractive, Intent: serverapi.OpenExistingSessionLaunchIntent(mustTypedIntentSessionID(t, store.Meta().SessionID))}); err == nil {
		t.Fatal("expected persisted subagent role context window below minimum to fail")
	} else if !config.IsModelContextWindowBelowMinimum(err) {
		t.Fatalf("error = %v, want context window minimum failure", err)
	}
}

func TestApplyRunPromptOverridesFailedConfigOverrideDoesNotPersistContinuation(t *testing.T) {
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace,
		"model = \"gpt-6-sol\"",
		"",
		"[subagents.worker]",
		"connection = \"test\"",
	)
	plan, store := newLoadedConfigPlan(t, workspace, loaded)
	if err := store.SetConnectionID("test"); err != nil {
		t.Fatalf("seed continuation: %v", err)
	}

	_, _, err := applyTestRunPromptOverrides(t.Context(), plan, store, serverapi.RunPromptOverrides{
		AgentRole: launchTestStringPtr("worker"),
		Tools:     "not-a-tool",
	}, RunPromptOverrideOptions{})

	if err == nil {
		t.Fatal("expected invalid tools override to fail")
	}
	meta := store.Meta()
	if role := session.ContinuationAgentRole(meta); role != nil {
		t.Fatalf("invalid tools override saved Agent role %q", *role)
	}
	got := meta.ConnectionID
	if got == nil || *got != "test" {
		t.Fatalf("binding = %+v, want unchanged connection", got)
	}
}

func TestApplyRunPromptOverridesRoleOnlyOverridePersistsContinuation(t *testing.T) {
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace,
		"model = \"gpt-6-sol\"",
		"",
		"[subagents.worker]",
		"connection = \"test\"",
	)
	plan, store := newLoadedConfigPlan(t, workspace, loaded)
	updated := applyRunPromptOverridesNoWarnings(t, plan, store, serverapi.RunPromptOverrides{AgentRole: launchTestStringPtr("worker")})
	got := updated.Continuation
	if got == nil || !textutil.EqualOptional(got.AgentRole, sessiontest.AgentRole("worker")) {
		t.Fatalf("continuation = %+v, want worker role", got)
	}
}

func TestApplyRunPromptOverridesCLIModelOverrideRecomputesBudgetAfterFastRole(t *testing.T) {
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace)
	plan, store := newLoadedConfigPlan(t, workspace, loaded)

	updated := applyRunPromptOverridesNoWarnings(t, plan, store, serverapi.RunPromptOverrides{
		AgentRole: launchTestStringPtr(config.BuiltInSubagentRoleFast),
		Model:     "gpt-5.6-terra",
	})

	if updated.ActiveSettings.Model != "gpt-5.6-terra" {
		t.Fatalf("model = %q, want gpt-5.6-terra", updated.ActiveSettings.Model)
	}
	if updated.ConfiguredModelName != "gpt-5.6-terra" {
		t.Fatalf("configured model = %q, want gpt-5.6-terra", updated.ConfiguredModelName)
	}
	if updated.ActiveSettings.ModelContextWindow != 372_000 {
		t.Fatalf("context window = %d, want 372000", updated.ActiveSettings.ModelContextWindow)
	}
	if updated.ActiveSettings.ContextCompactionThresholdTokens != 353_400 {
		t.Fatalf("compaction threshold = %d, want 353400", updated.ActiveSettings.ContextCompactionThresholdTokens)
	}
	if got := config.SpeculativeCompactionTriggerTokens(372_000, updated.ActiveSettings.PreSubmitCompactionLeadTokens); got != 327_360 {
		t.Fatalf("speculative trigger = %d, want 327360", got)
	}
	if !updated.ActiveSettings.PriorityRequestMode {
		t.Fatal("expected fast-role priority mode to stay enabled")
	}
}
