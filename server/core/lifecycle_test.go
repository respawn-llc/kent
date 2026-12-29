package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"core/internal/testharness/testsetup"
	"core/server/authmanager"
	serverbootstrap "core/server/bootstrap"
	"core/server/operation"
	"core/shared/config"
)

func TestFailedCoreActivationKeepsSuppliedRootLease(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	resolved, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	cfg := resolved.Config
	cfg.Settings = testsetup.WriteProviderSettings(t, cfg.PersistenceRoot, cfg.Settings)
	store := testsetup.OpenStore(t, cfg.PersistenceRoot)
	binding := testsetup.ProjectForWorkspace(t, store, cfg.WorkspaceRoot)
	project := filepath.Join(cfg.PersistenceRoot, "projects", binding.ProjectID)
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "sessions"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	support, err := serverbootstrap.BuildAuthSupport(t.Context(), cfg.PersistenceRoot, auth.NewMemoryStore(auth.EmptyState()), nil, config.Loaders{})
	if err != nil {
		t.Fatal(err)
	}
	background, err := serverbootstrap.BuildShellManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = background.Close() })
	lease, err := AcquireRootLock(cfg.PersistenceRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })
	app, err := NewWithContextOptions(t.Context(), cfg, support, background, Options{
		RootLease: lease, MetadataStore: store, OpenRunLog: testsetup.OpenMemoryRunLog,
	})
	if err == nil {
		_ = app.Close()
		t.Fatal("activated Core with a file blocking the Session directory")
	}
	var blocked *os.PathError
	if !errors.As(err, &blocked) || blocked.Path != filepath.Join(project, "sessions") {
		t.Fatalf("expected activation to fail creating the Session directory: %v", err)
	}
	if other, err := AcquireRootLock(cfg.PersistenceRoot); !errors.Is(err, ErrPersistenceRootBusy) {
		_ = other.Close()
		t.Fatalf("second server acquired the caller's root during failed activation: %v", err)
	}
}

func TestCoreShutdownJoinsServerOperationsBeforeClosingPersistence(t *testing.T) {
	cfg := config.App{
		PersistenceRoot: t.TempDir(),
		Settings: config.Settings{
			Shell: config.ShellSettings{MaxConcurrent: config.DefaultMaxConcurrentShells, PostprocessingMode: config.ShellPostprocessingModeBuiltin},
		},
	}
	store := testsetup.OpenStore(t, cfg.PersistenceRoot)
	background, err := serverbootstrap.BuildShellManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = background.Close() })
	owner := operation.NewOperationOwner()
	appCore := &Core{cfg: cfg, metadataStore: store, background: background, operations: owner}
	started := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	work := make(chan error, 1)
	go func() {
		_, err := operation.Run(t.Context(), owner, func(scope operation.OperationScope) (struct{}, error) {
			close(started)
			<-scope.Context().Done()
			close(canceled)
			<-release
			_, err := store.ListProjects(t.Context())
			return struct{}{}, err
		})
		work <- err
	}()
	<-started
	closed := make(chan error, 1)
	go func() { closed <- appCore.Close() }()
	<-canceled
	if _, err := operation.Run(t.Context(), owner, func(operation.OperationScope) (struct{}, error) { return struct{}{}, nil }); !errors.Is(err, operation.ErrOperationOwnerClosed) {
		t.Fatalf("new operation during shutdown: %v", err)
	}
	select {
	case err := <-closed:
		t.Fatalf("Core closed while work was still running: %v", err)
	default:
	}
	if _, err := store.ListProjects(t.Context()); err != nil {
		t.Fatalf("persistence closed before accepted work joined: %v", err)
	}
	// Release without closing the channel twice if an earlier assertion fails.
	release <- struct{}{}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if err := <-work; err != nil {
		t.Fatalf("operation lost persistence during shutdown: %v", err)
	}
	if _, err := store.ListProjects(context.Background()); err == nil {
		t.Fatal("Core did not close persistence after joining work")
	}
	if err := appCore.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestNewWithContextNamesMissingAuthBundleResource(t *testing.T) {
	cfg := config.App{
		PersistenceRoot: t.TempDir(),
		Settings: config.Settings{
			Shell: config.ShellSettings{MaxConcurrent: config.DefaultMaxConcurrentShells, PostprocessingMode: config.ShellPostprocessingModeBuiltin},
		},
	}
	metadataStore := testsetup.OpenStore(t, cfg.PersistenceRoot)
	background, err := serverbootstrap.BuildShellManager(cfg)
	if err != nil {
		t.Fatalf("BuildShellManager: %v", err)
	}
	t.Cleanup(func() { _ = background.Close() })

	_, err = NewWithContextOptions(t.Context(), cfg, serverbootstrap.AuthSupport{}, background, Options{
		MetadataStore: metadataStore,
	})
	if err == nil {
		t.Fatal("expected NewWithContext error")
	}
	var missing BundleResourceRequiredError
	if !errors.As(err, &missing) || missing.BundleName != "auth" || missing.ResourceName != "auth manager" {
		t.Fatalf("error = %v, want auth bundle/resource name", err)
	}
}

func TestNewWithContextNamesMissingRuntimeBundleResource(t *testing.T) {
	cfg := config.App{PersistenceRoot: t.TempDir()}
	metadataStore := testsetup.OpenStore(t, cfg.PersistenceRoot)
	authSupport, err := serverbootstrap.BuildAuthSupport(t.Context(), cfg.PersistenceRoot, auth.NewMemoryStore(auth.EmptyState()), func(string) (string, bool) { return "", false }, config.Loaders{})
	if err != nil {
		t.Fatalf("BuildAuthSupport: %v", err)
	}

	_, err = NewWithContextOptions(t.Context(), cfg, authSupport, nil, Options{
		MetadataStore: metadataStore,
	})
	if err == nil {
		t.Fatal("expected NewWithContext error")
	}
	var missing BundleResourceRequiredError
	if !errors.As(err, &missing) || missing.BundleName != "runtime" || missing.ResourceName != "background manager" {
		t.Fatalf("error = %v, want runtime bundle/resource name", err)
	}
}

func TestNewWithContextRequiresAuthSupportForItsPersistenceRoot(t *testing.T) {
	cfg := config.App{
		PersistenceRoot: t.TempDir(),
		Settings: config.Settings{
			NanoConcurrency: 5,
			Shell:           config.ShellSettings{MaxConcurrent: config.DefaultMaxConcurrentShells, PostprocessingMode: config.ShellPostprocessingModeBuiltin},
			Workflow:        config.WorkflowSettings{Concurrency: 1},
		},
	}
	for _, tc := range []struct {
		name     string
		authRoot string
		wantCore bool
	}{
		{name: "different root", authRoot: t.TempDir()},
		{name: "same normalized root", authRoot: cfg.PersistenceRoot + "/.", wantCore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authSupport, err := serverbootstrap.BuildAuthSupport(t.Context(), tc.authRoot, auth.NewMemoryStore(auth.EmptyState()), nil, config.Loaders{})
			if err != nil {
				t.Fatal(err)
			}
			background, err := serverbootstrap.BuildShellManager(cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = background.Close() })

			appCore, err := NewWithContextOptions(t.Context(), cfg, authSupport, background, Options{
				MetadataStore: testsetup.OpenStore(t, cfg.PersistenceRoot),
			})
			if err == nil {
				t.Cleanup(func() { _ = appCore.Close() })
			}
			if tc.wantCore && err != nil {
				t.Fatalf("Core rejected auth support for its persistence root: %v", err)
			}
			if !tc.wantCore && err == nil {
				t.Fatal("Core accepted auth support from a different persistence root")
			}
		})
	}
}

func TestNewWithContextCleansPersistenceOnAuthBundleFailure(t *testing.T) {
	cfg := config.App{
		PersistenceRoot: t.TempDir(),
		Settings: config.Settings{
			NanoConcurrency: 5,
			Shell:           config.ShellSettings{MaxConcurrent: config.DefaultMaxConcurrentShells, PostprocessingMode: config.ShellPostprocessingModeBuiltin},
			Workflow:        config.WorkflowSettings{Concurrency: 1},
		},
	}
	metadataStore := testsetup.OpenStore(t, cfg.PersistenceRoot)
	background, err := serverbootstrap.BuildShellManager(cfg)
	if err != nil {
		t.Fatalf("BuildShellManager first: %v", err)
	}
	t.Cleanup(func() { _ = background.Close() })

	_, err = NewWithContextOptions(t.Context(), cfg, serverbootstrap.AuthSupport{}, background, Options{
		MetadataStore: metadataStore,
	})
	if err == nil {
		t.Fatal("expected first NewWithContext error")
	}

	authSupport, err := serverbootstrap.BuildAuthSupport(t.Context(), cfg.PersistenceRoot, auth.NewMemoryStore(auth.EmptyState()), func(string) (string, bool) { return "", false }, config.Loaders{})
	if err != nil {
		t.Fatalf("BuildAuthSupport: %v", err)
	}
	backgroundSecond, err := serverbootstrap.BuildShellManager(cfg)
	if err != nil {
		t.Fatalf("BuildShellManager second: %v", err)
	}
	appCore, err := NewWithContextOptions(t.Context(), cfg, authSupport, backgroundSecond, Options{
		MetadataStore: testsetup.OpenStore(t, cfg.PersistenceRoot),
	})
	if err != nil {
		t.Fatalf("NewWithContext after failed construction: %v", err)
	}
	t.Cleanup(func() { _ = appCore.Close() })
}
