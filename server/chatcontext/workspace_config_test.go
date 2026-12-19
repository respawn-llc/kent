package chatcontext_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"core/internal/testharness/testsetup"
	"core/server/authservice"
	"core/server/chatcontext"
	"core/server/metadata"
	"core/shared/config"

	"github.com/google/uuid"
	"github.com/pelletier/go-toml/v2"
)

func TestResolveMainWorkspaceRootWithoutDatabaseDoesNotCreateStorage(t *testing.T) {
	root, workspace := t.TempDir(), t.TempDir()
	want, err := config.CanonicalWorkspaceRoot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	got, err := chatcontext.ResolveMainWorkspaceRoot(root, workspace)
	if err != nil || got != want {
		t.Fatalf("workspace root = %q, error = %v, want %q", got, err, want)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("read-only workspace resolution created storage: %+v", entries)
	}
}

func TestFixedRootWorkspaceResolverLoadsWorkspaceAttachedToSeveralProjects(t *testing.T) {
	root, workspace := t.TempDir(), t.TempDir()
	store := testsetup.OpenStore(t, root)
	for _, name := range []string{"First", "Second"} {
		if _, err := store.CreateProjectForWorkspaceWithKey(t.Context(), workspace, name, ""); err != nil {
			t.Fatal(err)
		}
	}
	app, err := chatcontext.NewFixedRootWorkspaceResolver(store, "", config.LoadOptions{}, authservice.NewConnectionResolver(root, nil, nil, config.Loaders{}).LoadWorkspace).Resolve(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if app.WorkspaceRoot != workspace {
		t.Fatalf("workspace = %q, want %q", app.WorkspaceRoot, workspace)
	}
}

func TestWorkspaceNanoUnknownContextRejectedBeforeUse(t *testing.T) {
	root, workspace := t.TempDir(), t.TempDir()
	store := testsetup.OpenStore(t, root)
	if _, err := store.RegisterWorkspaceBinding(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	global := "[connections.local]\nprotocol = \"responses\"\nendpoint = \"http://localhost:1234/v1\"\n"
	if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte(global), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspace, ".kent"), 0o700); err != nil {
		t.Fatal(err)
	}
	body := "[nano]\nconnection = \"local\"\nmodel = \"unknown-local\"\n[nano.features]\nsession_naming = false\n"
	path := filepath.Join(workspace, ".kent", "config.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	resolver := chatcontext.NewFixedRootWorkspaceResolver(store, "", config.LoadOptions{}, authservice.NewConnectionResolver(root, nil, nil, config.Loaders{}).LoadWorkspace)
	if _, err := resolver.Resolve(workspace); err == nil {
		t.Fatal("unknown nano context accepted with naming disabled")
	}
	body = "[nano]\nconnection = \"local\"\nmodel = \"unknown-local\"\nmodel_context_window = 2500\n[nano.features]\nsession_naming = false\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.Resolve(workspace); err != nil {
		t.Fatal(err)
	}
}

func TestWorkflowValidationReadsSettingsWithoutSetup(t *testing.T) {
	root, workspace := t.TempDir(), t.TempDir()
	store := testsetup.OpenStore(t, root)
	if err := os.WriteFile(filepath.Join(root, "unusable"), []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := toml.Marshal(map[string]map[string]string{"worktrees": {"base_dir": filepath.Join(root, "unusable", "child")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "config.toml"), data, 0600); err != nil {
		t.Fatal(err)
	}
	resolver := chatcontext.NewFixedRootWorkspaceResolver(store, "", config.LoadOptions{}, authservice.NewConnectionResolver(root, nil, nil, config.Loaders{}).LoadWorkspace)
	for _, contextRoot := range []*string{nil, &workspace} {
		app, err := resolver.ReadSettings(contextRoot)
		if err != nil {
			t.Fatal(err)
		}
		if contextRoot != nil && app.WorkspaceRoot != workspace {
			t.Fatal(app.WorkspaceRoot)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "rg.conf")); !os.IsNotExist(err) {
		t.Fatalf("unexpected rg config: %v", err)
	}
}

func TestFixedRootWorkspaceResolverUsesMainWorkspacePrivateConfigForManagedWorktree(t *testing.T) {
	root, main, worktree := t.TempDir(), t.TempDir(), t.TempDir()
	store := testsetup.OpenStore(t, root)
	binding, err := store.RegisterWorkspaceBinding(context.Background(), main)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertWorktreeRecord(context.Background(), metadata.WorktreeRecord{
		ID: uuid.NewString(), WorkspaceID: binding.WorkspaceID, CanonicalRoot: worktree, Managed: true, GitMetadataJSON: "{}",
	}); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{main, worktree} {
		if err := os.MkdirAll(filepath.Join(dir, ".kent"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, contents := range map[string]string{
		filepath.Join(root, "config.toml"):                    "[connections.local]\nprotocol = \"responses\"\nendpoint = \"http://localhost:1234\"\n",
		filepath.Join(main, ".kent", "config.local.toml"):     "model = \"private-main\"\n[nano]\nconnection = \"local\"\nmodel = \"gpt-6-luna\"\n",
		filepath.Join(worktree, ".kent", "config.toml"):       "thinking_level = \"high\"\n[nano.features]\nsession_naming = false\n",
		filepath.Join(worktree, ".kent", "config.local.toml"): "this file must not be decoded",
	} {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	app, err := chatcontext.NewFixedRootWorkspaceResolver(store, main, config.LoadOptions{}, authservice.NewConnectionResolver(root, nil, nil, config.Loaders{}).LoadWorkspace).Resolve(worktree)
	if err != nil {
		t.Fatal(err)
	}
	if app.Settings.Model != "private-main" || app.Settings.ThinkingLevel != "high" {
		t.Fatalf("workspace private/shared selection = %s / %s", app.Settings.Model, app.Settings.ThinkingLevel)
	}
	if app.Settings.Nano == nil || app.Settings.Nano.SessionNaming {
		t.Fatal("worktree nano opt-out did not override main private configuration")
	}
	private := app.Source.File(config.FilePrivate)
	if private == nil || private.Path != filepath.Join(binding.CanonicalRoot, ".kent", "config.local.toml") {
		t.Fatalf("private source = %+v", private)
	}
}

func TestFixedRootWorkspaceResolverRetainsStartupOverridesAcrossFreshLoads(t *testing.T) {
	configRoot := t.TempDir()
	workspace := t.TempDir()
	secondary := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(configRoot, "config.toml"),
		[]byte("model = \"file-model\"\n"),
		0o600,
	); err != nil {
		t.Fatalf("write startup config: %v", err)
	}
	resolver := chatcontext.NewFixedRootWorkspaceResolver(testsetup.OpenStore(t, configRoot), workspace, config.LoadOptions{
		Model: "cli-model",
	}, authservice.NewConnectionResolver(configRoot, nil, nil, config.Loaders{}).LoadWorkspace)

	if err := os.MkdirAll(filepath.Join(workspace, ".kent"), 0o755); err != nil {
		t.Fatalf("create workspace config dir: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(workspace, ".kent", "config.toml"),
		[]byte("model_context_window = 80000\ncontext_compaction_threshold_tokens = 60000\npre_submit_compaction_lead_tokens = 10000\n"),
		0o600,
	); err != nil {
		t.Fatalf("write workspace config: %v", err)
	}

	resolved, err := resolver.Resolve(workspace)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if resolved.Settings.Model != "cli-model" {
		t.Fatalf("startup overrides were not retained: %+v", resolved.Settings)
	}
	if resolved.Settings.ModelContextWindow != 80_000 {
		t.Fatalf("fresh workspace context window = %d, want 80000", resolved.Settings.ModelContextWindow)
	}
	secondaryResolved, err := resolver.Resolve(secondary)
	if err != nil {
		t.Fatalf("Resolve secondary: %v", err)
	}
	if secondaryResolved.Settings.Model != "file-model" {
		t.Fatalf("startup overrides leaked into secondary workspace: %+v", secondaryResolved.Settings)
	}
}

func TestFixedRootWorkspaceResolverReportsLoadFailure(t *testing.T) {
	configRoot := t.TempDir()
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(configRoot, "config.toml"), []byte("invalid = ["), 0o600); err != nil {
		t.Fatalf("write invalid config: %v", err)
	}

	if _, err := chatcontext.NewFixedRootWorkspaceResolver(testsetup.OpenStore(t, configRoot), workspace, config.LoadOptions{}, authservice.NewConnectionResolver(configRoot, nil, nil, config.Loaders{}).LoadWorkspace).Resolve(workspace); err == nil {
		t.Fatal("Resolve succeeded with invalid fixed-root config")
	}
}
