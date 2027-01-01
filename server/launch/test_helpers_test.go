package launch

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"core/internal/testharness/testsetup"
	"core/server/metadata"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/shared/config"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/toolspec"

	"github.com/BurntSushi/toml"
)

const (
	testWorkspaceContainer = "workspace-a"
	testProjectID          = "project-a"
)

func newTestPlanner(cfg config.App, containerDir string, storeOptions ...session.StoreOption) Planner {
	cfg.Settings = testsetup.ProviderSettings(cfg.Settings)
	return Planner{
		Config:          cfg,
		ContainerDir:    containerDir,
		StoreOptions:    storeOptions,
		SessionProjects: testSessionProjectResolver{}, ManagedWorktreeRoots: testSessionProjectResolver{},
	}
}

type testSessionProjectResolver struct{}

func (testSessionProjectResolver) ResolveSessionProjectID(context.Context, string) (string, error) {
	return testProjectID, nil
}

func (testSessionProjectResolver) ListManagedWorktreeRoots(context.Context) ([]string, error) {
	return nil, nil
}

func newPersistenceBackedTestPlanner(cfg config.App, containerDir string, persistence *sessiontest.Persistence) Planner {
	planner := newTestPlanner(cfg, containerDir, persistence.Options()...)
	planner.PersistedSessions = persistence
	return planner
}

func newSQLiteBackedTestPlanner(t *testing.T, cfg config.App) Planner {
	t.Helper()
	metadataStore := testsetup.OpenStore(t, cfg.PersistenceRoot)
	binding := testsetup.ProjectForWorkspace(t, metadataStore, cfg.WorkspaceRoot)
	containerDir := filepath.Join(cfg.PersistenceRoot, "projects", binding.ProjectID, "sessions")
	planner := newTestPlanner(cfg, containerDir, metadataStore.ProjectSessionStoreOptions(binding.ProjectID)...)
	planner.PersistedSessions = metadataStore
	planner.ExecutionTargets = metadataStore
	planner.SessionProjects = metadataStore
	planner.ProjectScope = &binding.ProjectID
	return planner
}

func createTestSession(t *testing.T, workspace string) *session.Store {
	t.Helper()
	return createTestSessionInContainer(t, filepath.Join(t.TempDir(), "projects", testProjectID, "sessions"), testWorkspaceContainer, workspace)
}

func createTestSessionInContainer(t *testing.T, containerDir, workspaceContainer, workspaceRoot string, options ...session.StoreOption) *session.Store {
	t.Helper()
	if len(options) == 0 {
		options = sessiontest.NewPersistence().Options()
	}
	store, err := session.Create(containerDir, workspaceContainer, workspaceRoot, sessioncontract.SessionCategoryMain, options...)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	return store
}

func applyRunPromptOverridesNoWarnings(t *testing.T, plan SessionPlan, store *session.Store, overrides serverapi.RunPromptOverrides) SessionPlan {
	t.Helper()
	updated, warnings, err := applyTestRunPromptOverrides(t.Context(), plan, store, overrides, RunPromptOverrideOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %+v", warnings)
	}
	return updated
}

func applyTestRunPromptOverrides(ctx context.Context, plan SessionPlan, store *session.Store, overrides serverapi.RunPromptOverrides, options RunPromptOverrideOptions) (SessionPlan, []string, error) {
	prepared, err := PrepareRunPromptOverridesWithContext(ctx, baseConfigForPlan(plan), overrides, RunPromptPreparationContext{
		Mode:           ModeInteractive,
		LockedContract: store.Meta().Locked,
		OmittedTarget: &PreparedBaseTarget{
			ConnectionScope: plan.ConnectionScope,
			Settings:        plan.ActiveSettings,
			Source:          plan.Source,
			EnabledTools:    plan.EnabledTools,
		},
	})
	if err != nil {
		return SessionPlan{}, nil, err
	}
	return (Planner{}).ApplyPreparedRunPromptOverridesWithStore(plan, store, prepared, options)
}

func planNewTestSession(ctx context.Context, planner Planner, req SessionRequest) (SessionPlan, error) {
	plan, _, err := planNewTestSessionWithOverrides(ctx, planner, req, serverapi.RunPromptOverrides{})
	return plan, err
}

func planNewTestSessionWithOverrides(ctx context.Context, planner Planner, req SessionRequest, overrides serverapi.RunPromptOverrides) (SessionPlan, []string, error) {
	prepared, err := PrepareRunPromptOverridesWithContext(ctx, planner.Config, overrides, RunPromptPreparationContext{
		Mode: req.Mode, Rotation: planner.Rotation, AllocateConnection: true,
	})
	if err != nil {
		return SessionPlan{}, nil, err
	}
	return planner.PlanNewSessionWithPreparedOverrides(ctx, req, prepared)
}

func planExistingTestSession(ctx context.Context, planner Planner, req SessionRequest) (SessionPlan, error) {
	return planExistingTestSessionWithOverrides(ctx, planner, req, serverapi.RunPromptOverrides{})
}

func planExistingTestSessionWithOverrides(ctx context.Context, planner Planner, req SessionRequest, overrides serverapi.RunPromptOverrides) (SessionPlan, error) {
	id, _ := req.Intent.SessionID()
	record, err := planner.ResolveExistingSession(ctx, id)
	if err != nil {
		return SessionPlan{}, err
	}
	prepared, _, err := planner.PrepareExistingSelection(ctx, req.Mode, overrides, *record.Meta)
	if err != nil {
		return SessionPlan{}, err
	}
	plan, _, err := planner.PlanPersistedSessionWithPreparedOverrides(ctx, req, record, prepared, RunPromptOverrideOptions{})
	return plan, err
}

func newLoadedConfigPlan(t *testing.T, workspace string, loaded config.App) (SessionPlan, *session.Store) {
	t.Helper()
	return newSettingsPlanWithSource(t, workspace, loaded.Settings, loaded.Source)
}

func newSettingsPlan(t *testing.T, workspace string, settings config.Settings) (SessionPlan, *session.Store) {
	t.Helper()
	return newSettingsPlanWithSource(t, workspace, settings, config.SourceReport{})
}

func sessionPlanWithSnapshot(plan SessionPlan, store *session.Store) SessionPlan {
	return sessionPlanWithMeta(plan, store.Meta())
}

func newSettingsPlanWithSource(t *testing.T, workspace string, settings config.Settings, source config.SourceReport) (SessionPlan, *session.Store) {
	t.Helper()
	store := createTestSession(t, workspace)
	return sessionPlanWithSnapshot(SessionPlan{
		ConfiguredModelName: settings.Model,
		WorkspaceRoot:       workspace,
		RuntimeSettings: RuntimeSettings{
			ActiveSettings: settings,
			EnabledTools:   []toolspec.ID{toolspec.ToolExecCommand},
			Source:         source,
		},
	}, store), store
}

func testStoreForPlannerPlan(t *testing.T, planner Planner, plan SessionPlan) *session.Store {
	t.Helper()
	store, err := session.MaterializeSessionDescriptor(planner.Config.PersistenceRoot, plan.Descriptor, planner.StoreOptions...)
	if err != nil {
		t.Fatalf("materialize session descriptor: %v", err)
	}
	return store
}

func loadLaunchConfig(t *testing.T, workspace string, configLines ...string) config.App {
	t.Helper()
	cfg, _ := loadLaunchConfigWithHome(t, workspace, configLines...)
	return cfg
}

func loadLaunchConfigWithHome(t *testing.T, workspace string, configLines ...string) (config.App, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(config.PersistenceRootEnvName, filepath.Join(home, config.ConfigDirName))
	writeHomeConfig(t, home, strings.Join(configLines, "\n"))
	cfg, err := config.Load(workspace, workspace, config.LoadOptions{})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg, home
}

func writeHomeConfig(t *testing.T, home, contents string) {
	t.Helper()
	document := make(map[string]any)
	if _, err := toml.Decode(contents, &document); err != nil {
		t.Fatal(err)
	}
	if _, present := document["connection"]; !present {
		document["connection"] = "test"
		connections, _ := document["connections"].(map[string]any)
		if connections == nil {
			connections = make(map[string]any)
		}
		connections["test"] = map[string]any{"protocol": "responses", "endpoint": "https://api.openai.com/v1"}
		document["connections"] = connections
	}
	var encoded bytes.Buffer
	if err := toml.NewEncoder(&encoded).Encode(document); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(home, config.ConfigDirName, "config.toml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	if err := os.WriteFile(configPath, encoded.Bytes(), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func createMetadataBackedSession(
	t *testing.T,
	metadataStore *metadata.Store,
	persistenceRoot string,
	workspaceRoot string,
	continuation session.ContinuationContext,
) *session.Store {
	t.Helper()
	binding := testsetup.ProjectForWorkspace(t, metadataStore, workspaceRoot)

	containerDir := filepath.Join(filepath.Join(config.App{PersistenceRoot: persistenceRoot}.PersistenceRoot, "projects"), binding.ProjectID, "sessions")
	store := createTestSessionInContainer(
		t,
		containerDir,
		filepath.Base(containerDir),
		workspaceRoot,
		metadataStore.AuthoritativeSessionStoreOptions()...,
	)
	if err := store.SetContinuationContext(continuation); err != nil {
		t.Fatalf("set continuation context: %v", err)
	}
	return store
}

func writeSessionEventArtifact(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir session dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), nil, 0o644); err != nil {
		t.Fatalf("write session events: %v", err)
	}
}

func requireSameSessionDir(t *testing.T, got, want string) {
	t.Helper()
	openedDir, err := filepath.EvalSymlinks(got)
	if err != nil {
		t.Fatalf("EvalSymlinks opened dir: %v", err)
	}
	selectedDir, err := filepath.EvalSymlinks(want)
	if err != nil {
		t.Fatalf("EvalSymlinks selected dir: %v", err)
	}
	if openedDir != selectedDir {
		t.Fatalf("opened session dir = %q, want %q", openedDir, selectedDir)
	}
}
