package core

import (
	"context"
	"core/internal/testharness/requestfixture"
	"core/internal/testharness/testsetup"
	"core/shared/textutil"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"core/server/authmanager"
	serverbootstrap "core/server/bootstrap"
	"core/server/launch"
	"core/server/metadata"
	"core/server/sessionlaunch"
	"core/server/sessionstore"
	"core/shared/clientui"
	brand "core/shared/config"
	"core/shared/protoapi"
	capabilitypb "core/shared/protoapi/gen/kent/api/capability"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	promptcommandpb "core/shared/protoapi/gen/kent/api/prompt_command"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
)

func TestNewBuildsReusableServerCore(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("HOME", home)

	resolved, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspace})
	if err != nil {
		t.Fatalf("ResolveConfig: %v", err)
	}
	metadataStore := testsetup.OpenStore(t, resolved.Config.PersistenceRoot)
	if _, err := metadataStore.RegisterWorkspaceBinding(context.Background(), resolved.Config.WorkspaceRoot); err != nil {
		t.Fatalf("RegisterBinding: %v", err)
	}
	appCore := newCoreTestAppWithOptions(t, resolved.Config, auth.EmptyState(), Options{MetadataStore: metadataStore})

	if appCore.Config().WorkspaceRoot == "" {
		t.Fatal("expected workspace root")
	}
	if appCore.ProjectID() == "" {
		t.Fatal("expected project id")
	}
	if appCore.AuthManager() == nil {
		t.Fatal("expected auth manager")
	}
	if appCore.Background() == nil {
		t.Fatal("expected background manager")
	}
	if appCore.ProjectViewClient() == nil || appCore.ProcessViewClient() == nil || appCore.ProcessControlClient() == nil || appCore.SessionLaunchClient() == nil || appCore.SessionViewClient() == nil || appCore.SessionLifecycleClient() == nil || appCore.SessionTranscriptClient() == nil || appCore.RunPromptClient() == nil {
		t.Fatal("expected core clients to be wired")
	}
	if appCore.CapabilityFactsClient() == nil {
		t.Fatal("expected capability facts client to be wired")
	}
	if _, err := appCore.ProjectViewClient().ListProjects(context.Background(), &projectpb.ProjectListRequest{Limit: 20}); err != nil {
		t.Fatalf("ListProjects via core client: %v", err)
	}
	facts, err := appCore.CapabilityFactsClient().GetFacts(context.Background(), &capabilitypb.GetFactsRequest{})
	if err != nil {
		t.Fatalf("GetFacts via core client: %v", err)
	}
	if facts.Defaults.PrimaryModelId == "" {
		t.Fatalf("capability facts missing defaults: %+v", facts)
	}
}

func TestCapabilityFactsClientReportsAbsenceForUnconfiguredCore(t *testing.T) {
	var zeroCore Core
	if client := zeroCore.CapabilityFactsClient(); client != nil {
		t.Fatalf("zero Core capability facts client = %T, want nil", client)
	}

	var nilCore *Core
	if client := nilCore.CapabilityFactsClient(); client != nil {
		t.Fatalf("nil Core capability facts client = %T, want nil", client)
	}
}

func TestProcessClientsReportAbsenceForUnconfiguredCore(t *testing.T) {
	var zeroCore Core
	if client := zeroCore.ProcessViewClient(); client != nil {
		t.Fatalf("zero Core process view client = %T, want nil", client)
	}
	if client := zeroCore.ProcessControlClient(); client != nil {
		t.Fatalf("zero Core process control client = %T, want nil", client)
	}

	var nilCore *Core
	if client := nilCore.ProcessViewClient(); client != nil {
		t.Fatalf("nil Core process view client = %T, want nil", client)
	}
	if client := nilCore.ProcessControlClient(); client != nil {
		t.Fatalf("nil Core process control client = %T, want nil", client)
	}
}

func TestPromptCommandCatalogUsesRequestedWorkspaceRoot(t *testing.T) {
	home := t.TempDir()
	workspaceA := t.TempDir()
	workspaceB := t.TempDir()
	t.Setenv("HOME", home)

	resolved, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspaceA})
	if err != nil {
		t.Fatalf("ResolveConfig: %v", err)
	}
	metadataStore := testsetup.OpenStore(t, resolved.Config.PersistenceRoot)
	bindingA, err := metadataStore.RegisterWorkspaceBinding(context.Background(), workspaceA)
	if err != nil {
		t.Fatalf("RegisterBinding A: %v", err)
	}
	bindingB, err := metadataStore.RegisterWorkspaceBinding(context.Background(), workspaceB)
	if err != nil {
		t.Fatalf("RegisterBinding B: %v", err)
	}
	writeCorePromptFixture(t, workspaceA, "only-a", "A")
	writeCorePromptFixture(t, workspaceB, "only_b", "B")
	appCore := newCoreTestAppWithOptions(t, resolved.Config, auth.EmptyState(), Options{MetadataStore: metadataStore})

	client, err := appCore.PromptCommandCatalogClientForProjectWorkspace(context.Background(), bindingB.ProjectID, workspaceB)
	if err != nil {
		t.Fatalf("PromptCommandCatalogClientForProjectWorkspace: %v", err)
	}
	response, err := client.GetPromptCommandCatalog(context.Background(), &promptcommandpb.GetCatalogRequest{})
	if err != nil {
		t.Fatalf("GetPromptCommandCatalog: %v", err)
	}
	foundWorkspaceB := false
	for _, command := range response.Commands {
		if command.Name == "prompt:only_b" && command.Preview == "B" {
			foundWorkspaceB = true
			break
		}
	}
	if !foundWorkspaceB {
		t.Fatalf("workspace B catalog = %+v, want prompt:only_b from B (A binding %q, B binding %q)", response.Commands, bindingA.ProjectID, bindingB.ProjectID)
	}
}

func TestPromptCommandCatalogUsesRegisteredWorktreeRoot(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	worktree := filepath.Join(t.TempDir(), "feature")
	t.Setenv("HOME", home)

	resolved, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspace})
	if err != nil {
		t.Fatalf("ResolveConfig: %v", err)
	}
	metadataStore := testsetup.OpenStore(t, resolved.Config.PersistenceRoot)
	binding, err := metadataStore.RegisterWorkspaceBinding(context.Background(), workspace)
	if err != nil {
		t.Fatalf("RegisterBinding: %v", err)
	}
	appCore := newCoreTestAppWithOptions(t, resolved.Config, auth.EmptyState(), Options{MetadataStore: metadataStore})
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatalf("MkdirAll worktree: %v", err)
	}
	if err := appCore.MetadataStore().UpsertWorktreeRecord(context.Background(), metadata.WorktreeRecord{
		ID:            "worktree-catalog-test",
		WorkspaceID:   binding.WorkspaceID,
		CanonicalRoot: worktree,
	}); err != nil {
		t.Fatalf("UpsertWorktreeRecord: %v", err)
	}
	writeCorePromptFixture(t, worktree, "only_worktree", "worktree")

	client, err := appCore.PromptCommandCatalogClientForProjectWorkspace(context.Background(), binding.ProjectID, worktree)
	if err != nil {
		t.Fatalf("PromptCommandCatalogClientForProjectWorkspace: %v", err)
	}
	response, err := client.GetPromptCommandCatalog(context.Background(), &promptcommandpb.GetCatalogRequest{})
	if err != nil {
		t.Fatalf("GetPromptCommandCatalog: %v", err)
	}
	for _, command := range response.Commands {
		if command.Name == "prompt:only_worktree" && command.Preview == "worktree" {
			return
		}
	}
	t.Fatalf("worktree catalog = %+v, want prompt:only_worktree", response.Commands)
}

func TestPromptCommandEffectiveWorkspaceResolverUsesSuppliedWorkspace(t *testing.T) {
	persistenceRoot := t.TempDir()
	workspace := t.TempDir()
	writeCorePromptFixture(t, workspace, "pre_session", "effective workspace body")

	resolver := promptCommandEffectiveWorkspaceResolver{persistenceRoot: persistenceRoot}
	got, err := resolver.ResolvePromptCommandForWorkspace(context.Background(), workspace, "prompt:pre_session", "")
	if err != nil {
		t.Fatalf("ResolvePromptCommandForWorkspace: %v", err)
	}
	if got.Text != "effective workspace body" {
		t.Fatalf("resolved body = %q, want effective workspace body", got)
	}
}

func TestPromptCommandWorkspaceRootUsesCurrentWorktree(t *testing.T) {
	target := &worktreepb.SessionExecutionTarget{
		Worktree: &worktreepb.SessionExecutionWorktreeTarget{Root: "/worktrees/feature"},
	}
	got, err := clientui.SessionExecutionWorkspaceRoot(target, "/workspace/main")
	if err != nil {
		t.Fatalf("SessionExecutionWorkspaceRoot: %v", err)
	}
	if got != "/worktrees/feature" {
		t.Fatalf("workspace root = %q, want current worktree root", got)
	}
}

func TestPromptCommandCatalogRedactsFilesystemCauseAtClientBoundary(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("HOME", home)
	resolved, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspace})
	if err != nil {
		t.Fatalf("ResolveConfig: %v", err)
	}
	metadataStore := testsetup.OpenStore(t, resolved.Config.PersistenceRoot)
	binding, err := metadataStore.RegisterWorkspaceBinding(context.Background(), workspace)
	if err != nil {
		t.Fatalf("RegisterBinding: %v", err)
	}
	promptRoot := filepath.Join(workspace, ".kent", "prompts")
	if err := os.MkdirAll(promptRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	missingTarget := filepath.Join(promptRoot, "missing-target.md")
	if err := os.Symlink(missingTarget, filepath.Join(promptRoot, "broken.md")); err != nil {
		t.Fatal(err)
	}
	appCore := newCoreTestAppWithOptions(t, resolved.Config, auth.EmptyState(), Options{MetadataStore: metadataStore})
	client, err := appCore.PromptCommandCatalogClientForProjectWorkspace(context.Background(), binding.ProjectID, workspace)
	if err != nil {
		t.Fatalf("PromptCommandCatalogClientForProjectWorkspace: %v", err)
	}
	response, err := client.GetPromptCommandCatalog(context.Background(), &promptcommandpb.GetCatalogRequest{})
	if err != nil {
		t.Fatalf("catalog broken symlink: %v", err)
	}
	for _, entry := range response.Commands {
		if entry.Name == "prompt:broken" {
			t.Fatalf("catalog included broken symlink: %+v", response.Commands)
		}
	}
}

func writeCorePromptFixture(t *testing.T, workspace, name, content string) {
	t.Helper()
	root := filepath.Join(workspace, ".kent", "prompts")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, name+".md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestNewProvidesRegistrationSafeClientsForUnregisteredWorkspace(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("HOME", home)

	resolved, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspace})
	if err != nil {
		t.Fatalf("ResolveConfig: %v", err)
	}
	appCore := newCoreTestApp(t, resolved.Config, auth.EmptyState())

	if got := appCore.ProjectID(); got != "" {
		t.Fatalf("project id = %q, want empty for unregistered workspace", got)
	}
	if appCore.SessionLaunchClient() == nil {
		t.Fatal("expected session launch client stub")
	}
	if appCore.RunPromptClient() == nil {
		t.Fatal("expected run prompt client stub")
	}
	intent, err := protoapi.SessionLaunchRequestIntentToProto(serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin()))
	if err != nil {
		t.Fatal(err)
	}
	_, err = appCore.SessionLaunchClient().PlanSession(context.Background(), &sessionlaunchpb.SessionPlanRequest{Intent: intent})
	if !errors.Is(err, serverapi.ErrWorkspaceNotRegistered) {
		t.Fatalf("PlanSession error = %v, want ErrWorkspaceNotRegistered", err)
	}
	_, err = appCore.RunPromptClient().RunPrompt(context.Background(), requestfixture.RunPrompt(t, serverapi.RunPromptRequest{
		Intent: serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin()),
	}), nil)
	if !errors.Is(err, serverapi.ErrWorkspaceNotRegistered) {
		t.Fatalf("RunPrompt error = %v, want ErrWorkspaceNotRegistered", err)
	}
	if _, err := appCore.ProjectViewClient().ListProjects(context.Background(), &projectpb.ProjectListRequest{Limit: 20}); err != nil {
		t.Fatalf("ListProjects via core client: %v", err)
	}
}

func TestNewRejectsSecondCoreForSamePersistenceRoot(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("HOME", home)

	resolved, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspace})
	if err != nil {
		t.Fatalf("ResolveConfig: %v", err)
	}
	newCoreTestApp(t, resolved.Config, auth.EmptyState())

	authSupportB, err := serverbootstrap.BuildAuthSupport(t.Context(), resolved.Config.PersistenceRoot, auth.NewMemoryStore(auth.EmptyState()), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("BuildAuthSupport B: %v", err)
	}
	backgroundB, err := serverbootstrap.BuildShellManager(resolved.Config)
	if err != nil {
		t.Fatalf("BuildShellManager B: %v", err)
	}
	t.Cleanup(func() { _ = backgroundB.Close() })

	_, err = NewWithContextOptions(t.Context(), resolved.Config, authSupportB, backgroundB, Options{
		MetadataStore: testsetup.OpenStore(t, resolved.Config.PersistenceRoot),
	})
	if !errors.Is(err, ErrPersistenceRootBusy) {
		t.Fatalf("New second error = %v, want ErrPersistenceRootBusy", err)
	}
}

func TestSessionLaunchClientForProjectWorkspaceRejectsMissingProject(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("HOME", home)

	resolved, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspace})
	if err != nil {
		t.Fatalf("ResolveConfig: %v", err)
	}
	appCore := newCoreTestApp(t, resolved.Config, auth.EmptyState())

	_, err = appCore.SessionLaunchClientForProjectWorkspace(context.Background(), "project-missing", workspace)
	if !errors.Is(err, serverapi.ErrProjectNotFound) {
		t.Fatalf("SessionLaunchClientForProjectWorkspace error = %v, want ErrProjectNotFound", err)
	}
}

func TestSessionLaunchClientForProjectWorkspaceRejectsUnavailableProjectRoot(t *testing.T) {
	home := t.TempDir()
	workspaceA := t.TempDir()
	workspaceB := t.TempDir()
	t.Setenv("HOME", home)

	resolvedA, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspaceA})
	if err != nil {
		t.Fatalf("ResolveConfig A: %v", err)
	}
	metadataStore := testsetup.OpenStore(t, resolvedA.Config.PersistenceRoot)
	binding, err := metadataStore.RegisterWorkspaceBinding(context.Background(), resolvedA.Config.WorkspaceRoot)
	if err != nil {
		t.Fatalf("RegisterBinding: %v", err)
	}
	missingRoot := filepath.Join(t.TempDir(), "workspace-moved")
	if err := os.Rename(workspaceA, missingRoot); err != nil {
		t.Fatalf("Rename workspaceA: %v", err)
	}

	resolvedB, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspaceB})
	if err != nil {
		t.Fatalf("ResolveConfig B: %v", err)
	}
	appCore := newCoreTestAppWithOptions(t, resolvedB.Config, auth.EmptyState(), Options{MetadataStore: metadataStore})

	_, err = appCore.SessionLaunchClientForProjectWorkspace(context.Background(), binding.ProjectID, workspaceB)
	if !errors.Is(err, serverapi.ErrProjectUnavailable) {
		t.Fatalf("SessionLaunchClientForProjectWorkspace error = %v, want ErrProjectUnavailable", err)
	}
	unavailable, ok := serverapi.AsProjectUnavailable(err)
	if !ok {
		t.Fatalf("expected ProjectUnavailableError, got %v", err)
	}
	if unavailable.ProjectID != binding.ProjectID || unavailable.Availability != clientui.ProjectAvailabilityMissing {
		t.Fatalf("unexpected unavailable project: %+v", unavailable)
	}
}

func TestSessionLaunchClientForProjectWorkspaceUsesWorkspaceLocalConfig(t *testing.T) {
	home := t.TempDir()
	workspaceA := t.TempDir()
	workspaceB := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(workspaceB, brand.ConfigDirName), 0o755); err != nil {
		t.Fatalf("create workspace config dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspaceB, brand.ConfigDirName, "config.toml"), []byte("model = \"workspace-b-model\"\nthinking_level = \"high\"\n"), 0o644); err != nil {
		t.Fatalf("write workspace config: %v", err)
	}

	resolvedA, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspaceA})
	if err != nil {
		t.Fatalf("ResolveConfig A: %v", err)
	}
	resolvedB, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspaceB})
	if err != nil {
		t.Fatalf("ResolveConfig B: %v", err)
	}
	metadataStore := testsetup.OpenStore(t, resolvedA.Config.PersistenceRoot)
	bindingB, err := metadataStore.RegisterWorkspaceBinding(context.Background(), resolvedB.Config.WorkspaceRoot)
	if err != nil {
		t.Fatalf("RegisterBinding B: %v", err)
	}
	appCore := newCoreTestAppWithOptions(t, resolvedA.Config, auth.EmptyState(), Options{MetadataStore: metadataStore})

	client, err := appCore.SessionLaunchClientForProjectWorkspace(context.Background(), bindingB.ProjectID, workspaceB)
	if err != nil {
		t.Fatalf("SessionLaunchClientForProjectWorkspace: %v", err)
	}
	intent, err := protoapi.SessionLaunchRequestIntentToProto(
		serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin()),
	)
	if err != nil {
		t.Fatalf("convert Session launch intent: %v", err)
	}
	plan, err := client.PlanSession(context.Background(), &sessionlaunchpb.SessionPlanRequest{
		Mode:   sessionlaunchpb.SessionLaunchMode_SESSION_LAUNCH_MODE_INTERACTIVE,
		Intent: intent,
	})
	if err != nil {
		t.Fatalf("PlanSession: %v", err)
	}
	if plan.Plan.ActiveSettings.Model != "workspace-b-model" || plan.Plan.ActiveSettings.ThinkingLevel != "high" {
		t.Fatalf("unexpected active settings: %+v", plan.Plan.ActiveSettings)
	}
}

func TestSessionLaunchClientForProjectWorkspaceSelectsSharedWorkspaceByProject(t *testing.T) {
	home := t.TempDir()
	workspaceA := t.TempDir()
	sharedWorkspace := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(sharedWorkspace, brand.ConfigDirName), 0o755); err != nil {
		t.Fatalf("create shared Workspace config dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sharedWorkspace, brand.ConfigDirName, "config.toml"), []byte("model = \"shared-workspace-model\"\n"), 0o644); err != nil {
		t.Fatalf("write shared Workspace config: %v", err)
	}

	resolvedA, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspaceA})
	if err != nil {
		t.Fatalf("ResolveConfig A: %v", err)
	}
	metadataStore := testsetup.OpenStore(t, resolvedA.Config.PersistenceRoot)
	bindingA, err := metadataStore.RegisterWorkspaceBinding(t.Context(), resolvedA.Config.WorkspaceRoot)
	if err != nil {
		t.Fatalf("RegisterWorkspaceBinding A: %v", err)
	}
	sharedA, err := metadataStore.AttachWorkspaceToProject(t.Context(), bindingA.ProjectID, sharedWorkspace)
	if err != nil {
		t.Fatalf("AttachWorkspaceToProject A: %v", err)
	}
	if _, err := metadataStore.CreateProjectForWorkspaceWithKey(t.Context(), sharedWorkspace, "Shared workspace", ""); err != nil {
		t.Fatalf("CreateProjectForWorkspace B: %v", err)
	}
	appCore := newCoreTestAppWithOptions(t, resolvedA.Config, auth.EmptyState(), Options{MetadataStore: metadataStore})

	launch, err := appCore.SessionLaunchClientForProjectWorkspace(t.Context(), bindingA.ProjectID, sharedWorkspace)
	if err != nil {
		t.Fatalf("SessionLaunchClientForProjectWorkspace: %v", err)
	}
	intent, err := protoapi.SessionLaunchRequestIntentToProto(
		serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin()),
	)
	if err != nil {
		t.Fatalf("convert Session launch intent: %v", err)
	}
	plan, err := launch.PlanSession(t.Context(), &sessionlaunchpb.SessionPlanRequest{
		Mode:   sessionlaunchpb.SessionLaunchMode_SESSION_LAUNCH_MODE_INTERACTIVE,
		Intent: intent,
	})
	if err != nil {
		t.Fatalf("PlanSession: %v", err)
	}
	if plan.Plan.ActiveSettings.Model != "shared-workspace-model" {
		t.Fatalf("active model = %q, want settings from Workspace %s", plan.Plan.ActiveSettings.Model, sharedA.CanonicalRoot)
	}
}

func TestScopedSessionLaunchOpensPersistedArtifactsAfterProjectIDMigration(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	cfg, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspace})
	if err != nil {
		t.Fatal(err)
	}
	metadataStore := testsetup.OpenStore(t, cfg.Config.PersistenceRoot)
	binding, err := metadataStore.RegisterWorkspaceBinding(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	other, err := metadataStore.RegisterWorkspaceBinding(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	currentContainer := filepath.Join(cfg.Config.PersistenceRoot, "projects", binding.ProjectID, "sessions")
	oldContainer := filepath.Join(cfg.Config.PersistenceRoot, "projects", "project-"+binding.ProjectID, "sessions")
	retained, err := session.Create(oldContainer, "sessions", workspace, sessioncontract.SessionCategoryMain,
		metadataStore.ProjectSessionStoreOptions(binding.ProjectID)...)
	if err != nil {
		t.Fatal(err)
	}
	id, err := runtimeids.ParseSessionID(retained.Meta().SessionID)
	if err != nil {
		t.Fatal(err)
	}
	appCore := newCoreTestAppWithOptions(t, cfg.Config, auth.EmptyState(), Options{MetadataStore: metadataStore})
	projectCtx, err := appCore.resolveProjectContext(t.Context(), binding.ProjectID, binding.WorkspaceID, "")
	if err != nil {
		t.Fatal(err)
	}
	service := appCore.sessionLaunchServiceForProjectContext(projectCtx)
	req := sessionlaunch.PlanRequest{Mode: launch.ModeInteractive, Intent: serverapi.OpenExistingSessionLaunchIntent(id)}
	planned, err := service.PlanLaunchSession(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	active, err := service.PrepareActiveRun(t.Context(), id, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	authority := appCore.safeBundles().Runtime.runtimeAuthority
	for _, descriptor := range []session.SessionDescriptor{planned.Plan.Descriptor, active.Descriptor} {
		err := authority.WithSessionStore(t.Context(), descriptor, func(_ context.Context, opened *session.Store) error {
			if opened.Dir() != retained.Dir() {
				t.Errorf("opened Session directory = %q, want %q", opened.Dir(), retained.Dir())
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	otherCtx, err := appCore.resolveProjectContext(t.Context(), other.ProjectID, other.WorkspaceID, "")
	if err != nil {
		t.Fatal(err)
	}
	otherService := appCore.sessionLaunchServiceForProjectContext(otherCtx)
	if _, err := otherService.PlanLaunchSession(t.Context(), req); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("launch from another Project: %v, want ErrSessionNotFound", err)
	}
	if _, err := otherService.PrepareActiveRun(t.Context(), id, nil, ""); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("prepare active run from another Project: %v, want ErrSessionNotFound", err)
	}
	created, err := service.PlanLaunchSession(t.Context(), sessionlaunch.PlanRequest{
		Mode: launch.ModeInteractive, Intent: serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin()),
	})
	if err != nil {
		t.Fatal(err)
	}
	createdRecord, err := metadataStore.ResolvePersistedSession(t.Context(), created.Identity.ID.String())
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(createdRecord.SessionDir) != currentContainer {
		t.Fatalf("new Session directory = %q, want a child of %q", createdRecord.SessionDir, currentContainer)
	}
}

func createCoreSettingsSession(
	t *testing.T,
	appCore *Core,
	cfg brand.App,
	projectID string,
) *session.Store {
	t.Helper()
	store, err := session.Create(
		filepath.Join(cfg.PersistenceRoot, "projects", projectID, "sessions"),
		"settings",
		cfg.WorkspaceRoot,
		sessioncontract.SessionCategoryMain,
		appCore.MetadataStore().AuthoritativeSessionStoreOptions()...,
	)
	if err != nil {
		t.Fatalf("session.Create: %v", err)
	}
	if err := store.EnsureDurable(); err != nil {
		t.Fatalf("EnsureDurable: %v", err)
	}
	return store
}

func TestChatSettingsReadUsesAuthoritativePersistenceRoot(t *testing.T) {
	workspace := t.TempDir()
	persistenceRoot := t.TempDir()
	t.Setenv(brand.PersistenceRootEnvName, t.TempDir())
	if err := os.WriteFile(
		filepath.Join(persistenceRoot, "config.toml"),
		[]byte("[subagents.worker]\nthinking_level = \"high\"\n"),
		0o600,
	); err != nil {
		t.Fatalf("write custom-root config: %v", err)
	}
	resolved, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{
		WorkspaceRoot: workspace,
		LoadOptions:   brand.LoadOptions{ConfigRoot: persistenceRoot},
	})
	if err != nil {
		t.Fatalf("ResolveConfig: %v", err)
	}
	metadataStore := testsetup.OpenStore(t, persistenceRoot)
	binding, err := metadataStore.RegisterWorkspaceBinding(t.Context(), workspace)
	if err != nil {
		t.Fatalf("RegisterBinding: %v", err)
	}
	appCore := newCoreTestAppWithOptions(t, resolved.Config, auth.EmptyState(), Options{MetadataStore: metadataStore})
	store := createCoreSettingsSession(t, appCore, resolved.Config, binding.ProjectID)
	if err := store.SetContinuationContext(session.ContinuationContext{
		AgentRole: textutil.Value("worker"),
	}); err != nil {
		t.Fatalf("SetContinuationContext: %v", err)
	}
	response, err := appCore.ChatSettingsClient().ReadChatSettings(t.Context(), &chatsettingspb.ReadRequest{
		Target: &chatsettingspb.ReadRequest_Session{Session: &chatsettingspb.SessionTarget{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}}},
	})
	if err != nil {
		t.Fatalf("ReadChatSettings: %v", err)
	}
	if response.GetSession().Settings.SelectedAgent.Thinking != "high" {
		t.Fatalf("worker Thinking = %q, want custom-root value high", response.GetSession().Settings.SelectedAgent.Thinking)
	}
}

func TestChatSettingsMaterializedReadUsesDetachedSessionSnapshotWithoutRebinding(t *testing.T) {
	cfg := testsetup.ProgrammaticConfig(t, brand.DefaultOnboardingSettings(), testsetup.OmitReviewerContextWindow)
	metadataStore := testsetup.OpenMemoryRecordStore(t, cfg.PersistenceRoot)
	binding, err := metadataStore.RegisterWorkspaceBinding(t.Context(), cfg.WorkspaceRoot)
	if err != nil {
		t.Fatalf("RegisterBinding: %v", err)
	}
	appCore := newCoreTestAppWithOptions(t, cfg, auth.EmptyState(), Options{
		MetadataStore: metadataStore,
		ConfigLoaders: testsetup.StaticConfigLoaders(cfg),
	})
	store, err := session.Create(
		filepath.Join(cfg.PersistenceRoot, "projects", binding.ProjectID, "sessions"),
		"detached",
		cfg.WorkspaceRoot,
		sessioncontract.SessionCategoryMain,
		appCore.MetadataStore().AuthoritativeSessionStoreOptions()...,
	)
	if err != nil {
		t.Fatalf("session.Create: %v", err)
	}
	if err := store.EnsureDurable(); err != nil {
		t.Fatalf("EnsureDurable: %v", err)
	}
	if err := appCore.MetadataStore().UpdateSessionExecutionTarget(
		t.Context(),
		metadata.SessionExecutionTargetUpdate{SessionID: store.Meta().SessionID},
	); err != nil {
		t.Fatalf("detach Session execution target: %v", err)
	}
	sessionID, err := runtimeids.ParseSessionID(store.Meta().SessionID)
	if err != nil {
		t.Fatalf("ParseSessionID: %v", err)
	}

	response, err := appCore.ChatSettingsClient().ReadChatSettings(
		t.Context(),
		&chatsettingspb.ReadRequest{
			Target: &chatsettingspb.ReadRequest_Session{Session: &chatsettingspb.SessionTarget{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: sessionID.String()}}}},
		},
	)
	if err != nil {
		t.Fatalf("ReadChatSettings detached Session: %v", err)
	}
	if response.GetSession() == nil || response.GetSession().Session.SessionId != sessionID.String() {
		t.Fatalf("detached response = %+v", response)
	}
	executionTarget, err := appCore.MetadataStore().ResolveSessionExecutionTarget(
		t.Context(),
		store.Meta().SessionID,
	)
	if err != nil {
		t.Fatalf("ResolveSessionExecutionTarget: %v", err)
	}
	if executionTarget.WorkspaceId != nil {
		t.Fatalf("detached read rebound workspace %q", executionTarget.GetWorkspaceId())
	}
}

func TestSessionChatSettingsPreparationUsesPersistedConnection(t *testing.T) {
	workspace := t.TempDir()
	persistenceRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(persistenceRoot, "config.toml"), []byte(
		"model = \"gpt-6-sol\"\npriority_request_mode = true\n[subagents.worker]\nthinking_level = \"high\"\n",
	), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	resolved, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{
		WorkspaceRoot: workspace,
		LoadOptions:   brand.LoadOptions{ConfigRoot: persistenceRoot},
	})
	if err != nil {
		t.Fatalf("ResolveConfig: %v", err)
	}
	resolved.Config.Settings.Model = "gpt-6-sol"
	resolved.Config.Settings = testsetup.WriteProviderSettings(t, resolved.Config.PersistenceRoot, testsetup.WithResponsesProvider(resolved.Config.Settings, "https://api.openai.com/v1"))
	resolved.Config.Settings.PriorityRequestMode = true
	metadataStore := testsetup.OpenStore(t, persistenceRoot)
	binding, err := metadataStore.RegisterWorkspaceBinding(t.Context(), workspace)
	if err != nil {
		t.Fatalf("RegisterBinding: %v", err)
	}
	appCore := newCoreTestAppWithOptions(t, resolved.Config, auth.EmptyState(), Options{MetadataStore: metadataStore})
	store := createCoreSettingsSession(t, appCore, resolved.Config, binding.ProjectID)
	compatibleID := brand.ConnectionID("compatible")
	endpoint := "http://127.0.0.1:1/v1"
	resolved.Config.Settings.Connections[compatibleID] = brand.ProviderConnection{
		Protocol: brand.ConnectionResponses, Endpoint: &endpoint,
	}
	testsetup.WriteProviderSettings(t, persistenceRoot, resolved.Config.Settings)
	if err := store.SetConnectionID(compatibleID); err != nil {
		t.Fatal(err)
	}

	response, err := appCore.ChatSettingsClient().ReadChatSettings(t.Context(), &chatsettingspb.ReadRequest{
		Target: &chatsettingspb.ReadRequest_Session{Session: &chatsettingspb.SessionTarget{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}}},
	})
	if err != nil {
		t.Fatalf("ReadChatSettings: %v", err)
	}
	if response.GetSession().Settings.Fast != nil {
		t.Fatalf("Fast = %+v, want unavailable for compatible endpoint", response.GetSession().Settings.Fast)
	}
	mutated, err := appCore.ChatSettingsClient().MutateChatSettings(t.Context(), &chatsettingspb.MutationRequest{
		Session: &chatsettingspb.SessionTarget{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}},
		Operation: &chatsettingspb.MutationOperation{
			Operation: &chatsettingspb.MutationOperation_FastEnabled{FastEnabled: true},
		},
	})
	if err != nil {
		t.Fatalf("MutateChatSettings: %v", err)
	}
	if mutated.Result.GetRejected().GetReason() != chatsettingspb.MutationRejectionReason_MUTATION_REJECTION_REASON_FAST_UNAVAILABLE ||
		mutated.Settings.Fast != nil {
		t.Fatalf("Fast mutation = %+v, want unavailable rejection", mutated)
	}
	switched, err := appCore.ChatSettingsClient().MutateChatSettings(t.Context(), &chatsettingspb.MutationRequest{
		Session: &chatsettingspb.SessionTarget{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}},
		Operation: &chatsettingspb.MutationOperation{
			Operation: &chatsettingspb.MutationOperation_AgentRole{AgentRole: "worker"},
		},
	})
	if err != nil {
		t.Fatalf("switch Agent: %v", err)
	}
	if switched.Result.GetApplied() == nil || switched.Settings.SelectedAgent.Role != "worker" ||
		switched.Settings.Fast == nil || !switched.Settings.Fast.Value {
		t.Fatalf("Agent switch = %+v, want configured worker with Fast enabled", switched)
	}
	record, err := appCore.MetadataStore().ResolvePersistedSession(t.Context(), store.Meta().SessionID)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := resolved.Config.Settings.Connection.ConcreteID()
	if err != nil {
		t.Fatal(err)
	}
	if record.Meta.ConnectionID == nil || *record.Meta.ConnectionID != *selected {
		t.Fatalf("explicit Agent selection did not persist its configured connection: %v", record.Meta.ConnectionID)
	}
}

func TestChatSettingsReadUsesLockedPromptFacingModelCapabilities(t *testing.T) {
	cfg := testsetup.ProgrammaticConfig(t, brand.DefaultOnboardingSettings(), testsetup.OmitReviewerContextWindow)
	cfg.Settings.Model = "gpt-6-sol"
	metadataStore := testsetup.OpenMemoryRecordStore(t, cfg.PersistenceRoot)
	binding, err := metadataStore.RegisterWorkspaceBinding(t.Context(), cfg.WorkspaceRoot)
	if err != nil {
		t.Fatalf("RegisterBinding: %v", err)
	}
	appCore := newCoreTestAppWithOptions(t, cfg, auth.EmptyState(), Options{
		MetadataStore: metadataStore,
		ConfigLoaders: testsetup.StaticConfigLoaders(cfg),
	})
	store := createCoreSettingsSession(t, appCore, cfg, binding.ProjectID)
	if err := store.MarkModelDispatchLocked(session.LockedContract{
		Model: "gpt-6-sol",
		ProviderContract: session.LockedProviderCapabilities{
			ProviderID: "openai", SupportsResponsesAPI: true, IsOpenAIFirstParty: true,
		},
	}); err != nil {
		t.Fatalf("MarkModelDispatchLocked: %v", err)
	}

	response, err := appCore.ChatSettingsClient().ReadChatSettings(t.Context(), &chatsettingspb.ReadRequest{
		Target: &chatsettingspb.ReadRequest_Session{Session: &chatsettingspb.SessionTarget{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}}},
	})
	if err != nil {
		t.Fatalf("ReadChatSettings: %v", err)
	}
	settings := response.GetSession().Settings
	if settings.SelectedAgent.Model != "gpt-6-sol" || settings.Thinking == nil || slices.Contains(settings.Thinking.Values, "ultra") {
		t.Fatalf("locked gpt-6-sol settings = %+v, want locked model Thinking values without ultra", settings)
	}
}

func TestSessionLaunchClientForProjectWorkspaceRejectsInaccessibleProjectRoot(t *testing.T) {
	home := t.TempDir()
	parent := filepath.Join(t.TempDir(), "blocked-parent")
	workspaceA := filepath.Join(parent, "workspace-a")
	workspaceB := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(workspaceA, 0o755); err != nil {
		t.Fatalf("create workspace A: %v", err)
	}

	resolvedA, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspaceA})
	if err != nil {
		t.Fatalf("ResolveConfig A: %v", err)
	}
	metadataStore := testsetup.OpenStore(t, resolvedA.Config.PersistenceRoot)
	binding, err := metadataStore.RegisterWorkspaceBinding(context.Background(), resolvedA.Config.WorkspaceRoot)
	if err != nil {
		t.Fatalf("RegisterBinding: %v", err)
	}
	if err := os.Chmod(parent, 0); err != nil {
		t.Fatalf("make workspace parent inaccessible: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(parent, 0o755); err != nil {
			t.Fatalf("restore workspace parent permissions: %v", err)
		}
	})
	if _, err := os.Stat(workspaceA); err == nil {
		t.Skip("filesystem permissions do not prevent stat for current user")
	}
	workspace, err := metadataStore.ResolveProjectSourceWorkspace(context.Background(), binding.ProjectID)
	if err != nil {
		t.Fatalf("ResolveProjectSourceWorkspace: %v", err)
	}
	if workspace.CanonicalRootPath != binding.CanonicalRoot || metadata.PathAvailability(workspace.CanonicalRootPath) != clientui.ProjectAvailabilityInaccessible {
		t.Fatalf("workspace = %+v, want inaccessible root %q", workspace, binding.CanonicalRoot)
	}

	resolvedB, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspaceB})
	if err != nil {
		t.Fatalf("ResolveConfig B: %v", err)
	}
	appCore := newCoreTestAppWithOptions(t, resolvedB.Config, auth.EmptyState(), Options{MetadataStore: metadataStore})

	_, err = appCore.SessionLaunchClientForProjectWorkspace(context.Background(), binding.ProjectID, workspaceB)
	if !errors.Is(err, serverapi.ErrProjectUnavailable) {
		t.Fatalf("SessionLaunchClientForProjectWorkspace error = %v, want ErrProjectUnavailable", err)
	}
	unavailable, ok := serverapi.AsProjectUnavailable(err)
	if !ok {
		t.Fatalf("expected ProjectUnavailableError, got %v", err)
	}
	if unavailable.ProjectID != binding.ProjectID || unavailable.Availability != clientui.ProjectAvailabilityInaccessible {
		t.Fatalf("unexpected unavailable project: %+v", unavailable)
	}
}

func newCoreTestApp(t *testing.T, cfg brand.App, state auth.State) *Core {
	return newCoreTestAppWithLoadOptions(t, cfg, state, brand.LoadOptions{})
}

func newCoreTestAppWithLoadOptions(t *testing.T, cfg brand.App, state auth.State, loadOptions brand.LoadOptions) *Core {
	t.Helper()
	return newCoreTestAppWithOptions(t, cfg, state, Options{WorkspaceConfigLoadOptions: loadOptions})
}

func newCoreTestAppWithOptions(t *testing.T, cfg brand.App, state auth.State, options Options) *Core {
	t.Helper()
	store := options.MetadataStore
	if store == nil {
		store = testsetup.OpenStore(t, cfg.PersistenceRoot)
	}
	if options.ConfigLoaders.Workspace == nil {
		cfg.Settings = testsetup.WriteProviderSettings(t, cfg.PersistenceRoot, cfg.Settings)
	}
	authSupport, err := serverbootstrap.BuildAuthSupport(t.Context(), cfg.PersistenceRoot, auth.NewMemoryStore(state), nil)
	if err != nil {
		t.Fatalf("BuildAuthSupport: %v", err)
	}
	background, err := serverbootstrap.BuildShellManager(cfg)
	if err != nil {
		t.Fatalf("BuildShellManager: %v", err)
	}
	t.Cleanup(func() { _ = background.Close() })
	appCore, err := NewWithContextOptions(t.Context(), cfg, authSupport, background, Options{
		MetadataStore: store, RuntimeClientFactory: options.RuntimeClientFactory,
		RootLease: options.RootLease, WorkspaceConfigLoadOptions: options.WorkspaceConfigLoadOptions,
		ConfigLoaders: options.ConfigLoaders, GitInspector: options.GitInspector,
		OpenRunLog: testsetup.OpenMemoryRunLog,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = appCore.Close() })
	return appCore
}
