package launch

import (
	"context"
	"core/internal/testharness/testsetup"
	"core/server/metadata"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/textutil"
	"core/shared/toolspec"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestApplyRunPromptOverridesCLIModelOverridePreservesExplicitThreshold(t *testing.T) {
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace,
		"model = \"gpt-6-sol\"",
		"context_compaction_threshold_tokens = 221000",
	)
	store := createTestSession(t, workspace)
	plan := sessionPlanWithSnapshot(SessionPlan{
		ActiveSettings:      loaded.Settings,
		EnabledTools:        []toolspec.ID{toolspec.ToolExecCommand},
		ConfiguredModelName: loaded.Settings.Model,
		WorkspaceRoot:       workspace,
		Source:              loaded.Source,
	}, store)

	updated := applyRunPromptOverridesNoWarnings(t, plan, serverapi.RunPromptOverrides{Model: "gpt-6-luna"})
	if updated.ActiveSettings.Model != "gpt-6-luna" {
		t.Fatalf("model = %q, want gpt-6-luna", updated.ActiveSettings.Model)
	}
	if updated.ActiveSettings.ModelContextWindow != 272_000 {
		t.Fatalf("context window = %d, want 272000", updated.ActiveSettings.ModelContextWindow)
	}
	if updated.ActiveSettings.ContextCompactionThresholdTokens != 221_000 {
		t.Fatalf("compaction threshold = %d, want 221000", updated.ActiveSettings.ContextCompactionThresholdTokens)
	}
}

func TestApplyRunPromptOverridesRejectsDerivedContextWindowBelowMinimum(t *testing.T) {
	workspace := t.TempDir()
	loaded := loadLaunchConfig(t, workspace)
	plan := newLoadedConfigPlan(t, workspace, loaded)
	applier := func(settings *config.Settings, explicitSources map[string]config.Origin, originalModel string, allowModelOverride bool) error {
		settings.ModelContextWindow = 39_999
		settings.ContextCompactionThresholdTokens = 38_000
		settings.PreSubmitCompactionLeadTokens = textutil.Value(1_000)
		return nil
	}

	_, _, err := applyRunPromptOverridesWithBudgetApplier(plan, serverapi.RunPromptOverrides{Model: "local-model"}, RunPromptOverrideOptions{}, applier)
	if err == nil {
		t.Fatal("expected derived context window below minimum to fail")
	}
}

func TestPlannerInteractiveReopensSelectedSessionWithinActiveContainer(t *testing.T) {
	root := t.TempDir()
	containerA := filepath.Join(root, "projects", "project-a", "sessions")
	containerB := filepath.Join(root, "projects", "project-b", "sessions")
	persistence := sessiontest.NewPersistence()
	selected := createTestSessionInContainer(t, containerA, "sessions", "/tmp/workspace-a", persistence.Options()...)
	if err := selected.SetName(textutil.Value("selected")); err != nil {
		t.Fatalf("persist selected session meta: %v", err)
	}
	writeSessionEventArtifact(t, filepath.Join(containerB, selected.Meta().SessionID))
	planner := newPersistenceBackedTestPlanner(
		config.App{WorkspaceRoot: "/tmp/workspace-a", PersistenceRoot: root, Settings: config.Settings{}},
		containerA,
		persistence,
	)

	plan, err := planner.PlanSession(context.Background(), SessionRequest{Mode: ModeInteractive, Intent: serverapi.OpenExistingSessionLaunchIntent(mustTypedIntentSessionID(t, selected.Meta().SessionID))})
	if err != nil {
		t.Fatalf("plan session: %v", err)
	}
	opened := testStoreForPlannerPlan(t, planner, plan)
	requireSameSessionDir(t, opened.Dir(), selected.Dir())
	if opened.Meta().WorkspaceRoot != "/tmp/workspace-a" {
		t.Fatalf("opened workspace root = %q, want /tmp/workspace-a", opened.Meta().WorkspaceRoot)
	}
}

func TestScopedLaunchRequiresReplanningAfterCrossProjectRebind(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db := testsetup.OpenStore(t, root)
	source, err := db.RegisterWorkspaceBinding(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target, err := db.RegisterWorkspaceBinding(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	container := filepath.Join(root, "projects", source.ProjectID, "sessions")
	oldContainer := filepath.Join(root, "projects", "project-"+source.ProjectID, "sessions")
	store := createTestSessionInContainer(t, oldContainer, "sessions", source.CanonicalRoot, db.ProjectSessionStoreOptions(source.ProjectID)...)
	id := mustTypedIntentSessionID(t, store.Meta().SessionID)
	cfg := loadLaunchConfig(t, source.CanonicalRoot)
	cfg.PersistenceRoot = root
	planner := newTestPlanner(cfg, container, db.AuthoritativeSessionStoreOptions()...)
	planner.ProjectScope, planner.PersistedSessions, planner.ExecutionTargets, planner.SessionProjects = &source.ProjectID, db, db, db
	request := SessionRequest{Mode: ModeHeadless, Intent: serverapi.OpenExistingSessionLaunchIntent(id)}
	plan, err := planner.PlanSession(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	requireSameSessionDir(t, testStoreForPlannerPlan(t, planner, plan).Dir(), store.Dir())
	record, err := planner.ResolveExistingSession(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	overrides := serverapi.RunPromptOverrides{ThinkingLevel: "medium"}
	prepared, err := PrepareRunPromptOverridesWithContext(ctx, planner.Config, overrides, RunPromptPreparationContext{Mode: ModeHeadless})
	if err != nil {
		t.Fatal(err)
	}
	withOverrides, _, err := planner.PlanPersistedSessionWithPreparedOverrides(ctx, request, record, overrides, prepared, RunPromptOverrideOptions{})
	if err != nil {
		t.Fatal(err)
	}
	requireSameSessionDir(t, testStoreForPlannerPlan(t, planner, withOverrides).Dir(), store.Dir())

	rebind, err := db.PlanSessionWorkspaceRetarget(ctx, metadata.SessionWorkspaceRetargetRequest{
		SessionID: id.String(), WorkspaceRoot: target.CanonicalRoot, ProjectID: &target.ProjectID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(rebind.TargetSessionDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(rebind.SourceSessionDir, rebind.TargetSessionDir); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CommitSessionWorkspaceRetarget(ctx, rebind, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []SessionPlan{plan, withOverrides} {
		if _, err := session.MaterializeSessionDescriptor(root, stale.Descriptor, planner.StoreOptions...); !errors.Is(err, session.ErrSessionNotFound) {
			t.Fatalf("admit stale launch after cross-Project rebind: %v; want ErrSessionNotFound", err)
		}
	}
	planner.ProjectScope, planner.Config.WorkspaceRoot = &target.ProjectID, target.CanonicalRoot
	fresh, err := planner.PlanSession(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	requireSameSessionDir(t, testStoreForPlannerPlan(t, planner, fresh).Dir(), rebind.TargetSessionDir)
}

func TestPlannerSelectedSessionUsesAuthoritativeMetadata(t *testing.T) {
	root := t.TempDir()
	container := filepath.Join(root, "projects", "project-a", "sessions")
	persistence := sessiontest.NewPersistence()
	selected := createTestSessionInContainer(t, container, "sessions", "/tmp/workspace-old", persistence.Options()...)
	if err := selected.SetName(textutil.Value("selected")); err != nil {
		t.Fatalf("persist selected session meta: %v", err)
	}
	authoritative := selected.Meta()
	authoritative.WorkspaceRoot = "/tmp/workspace-new"
	authoritative.WorkspaceContainer = "workspace-new"
	authoritative.UpdatedAt = authoritative.UpdatedAt.Add(time.Second)
	if _, err := persistence.ObservePersistedStore(context.Background(), session.PersistedStoreSnapshot{
		SessionDir: selected.Dir(),
		Meta: session.Meta{
			SessionID:          authoritative.SessionID,
			Category:           authoritative.Category,
			Name:               authoritative.Name,
			WorkspaceRoot:      authoritative.WorkspaceRoot,
			WorkspaceContainer: authoritative.WorkspaceContainer,
			CreatedAt:          authoritative.CreatedAt,
			UpdatedAt:          authoritative.UpdatedAt,
		},
	}); err != nil {
		t.Fatalf("record authoritative session metadata: %v", err)
	}
	planner := newPersistenceBackedTestPlanner(
		config.App{WorkspaceRoot: authoritative.WorkspaceRoot, PersistenceRoot: root, Settings: config.Settings{}},
		container,
		persistence,
	)

	plan, err := planner.PlanSession(context.Background(), SessionRequest{Mode: ModeInteractive, Intent: serverapi.OpenExistingSessionLaunchIntent(mustTypedIntentSessionID(t, selected.Meta().SessionID))})
	if err != nil {
		t.Fatalf("plan session: %v", err)
	}
	opened := testStoreForPlannerPlan(t, planner, plan)
	if opened.Meta().WorkspaceRoot != authoritative.WorkspaceRoot {
		t.Fatalf("opened workspace root = %q, want authoritative %q", opened.Meta().WorkspaceRoot, authoritative.WorkspaceRoot)
	}
}

func TestPlannerSelectedSessionIDUsesAuthoritativePersistedIdentity(t *testing.T) {
	root := t.TempDir()
	containerA := filepath.Join(root, "projects", "project-a", "sessions")
	containerB := filepath.Join(root, "projects", "project-b", "sessions")
	persistence := sessiontest.NewPersistence()
	selected := createTestSessionInContainer(t, containerA, "sessions", "/tmp/workspace-a", persistence.Options()...)
	if err := selected.SetName(textutil.Value("selected")); err != nil {
		t.Fatalf("persist selected session meta: %v", err)
	}
	writeSessionEventArtifact(t, filepath.Join(containerB, selected.Meta().SessionID))
	planner := newPersistenceBackedTestPlanner(
		config.App{WorkspaceRoot: "/tmp/workspace-a", PersistenceRoot: root, Settings: config.Settings{}},
		containerA,
		persistence,
	)

	plan, err := planner.PlanSession(context.Background(), SessionRequest{Mode: ModeInteractive, Intent: serverapi.OpenExistingSessionLaunchIntent(mustTypedIntentSessionID(t, selected.Meta().SessionID))})
	if err != nil {
		t.Fatalf("plan session: %v", err)
	}
	requireSameSessionDir(t, testStoreForPlannerPlan(t, planner, plan).Dir(), selected.Dir())
}

func TestPlannerSelectedSessionIDDoesNotOpenAcrossProjectContainers(t *testing.T) {
	root := t.TempDir()
	projectContainer := filepath.Join(root, "projects", "project-123", "sessions")
	otherProjectContainer := filepath.Join(root, "projects", "project-456", "sessions")
	if err := os.MkdirAll(projectContainer, 0o755); err != nil {
		t.Fatalf("mkdir project container: %v", err)
	}
	persistence := sessiontest.NewPersistence()
	otherProjectSession := createTestSessionInContainer(t, otherProjectContainer, "sessions", "/tmp/other-project-workspace", persistence.Options()...)
	if err := otherProjectSession.SetName(textutil.Value("other project session")); err != nil {
		t.Fatalf("persist other project session meta: %v", err)
	}
	planner := newPersistenceBackedTestPlanner(
		config.App{WorkspaceRoot: "/tmp/project-workspace", PersistenceRoot: root, Settings: config.Settings{}},
		projectContainer,
		persistence,
	)
	planner.ProjectScope = new("project-123")

	_, err := planner.PlanSession(context.Background(), SessionRequest{Mode: ModeInteractive, Intent: serverapi.OpenExistingSessionLaunchIntent(mustTypedIntentSessionID(t, otherProjectSession.Meta().SessionID))})
	if err == nil || !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("plan session error = %v, want project-scoped ErrSessionNotFound", err)
	}
}

func TestPlannerSelectedSessionIDRejectsSymlinkOutsideActiveContainer(t *testing.T) {
	root := t.TempDir()
	containerA := filepath.Join(root, "projects", "project-a", "sessions")
	containerB := filepath.Join(root, "projects", "project-b", "sessions")
	if err := os.MkdirAll(containerA, 0o755); err != nil {
		t.Fatalf("mkdir container A: %v", err)
	}
	persistence := sessiontest.NewPersistence()
	escaped := createTestSessionInContainer(t, containerB, "sessions", "/tmp/workspace-b", persistence.Options()...)
	escapedID := runtimeids.NewSessionID()
	if err := os.Symlink(escaped.Dir(), filepath.Join(containerA, escapedID.String())); err != nil {
		t.Fatalf("symlink escaped session: %v", err)
	}
	planner := newPersistenceBackedTestPlanner(
		config.App{WorkspaceRoot: "/tmp/workspace-a", PersistenceRoot: root, Settings: config.Settings{}},
		containerA,
		persistence,
	)

	if _, err := planner.PlanSession(context.Background(), SessionRequest{Mode: ModeInteractive, Intent: serverapi.OpenExistingSessionLaunchIntent(escapedID)}); err == nil {
		t.Fatal("expected planner to reject symlinked selected session outside active container")
	}
}
