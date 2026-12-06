package taskimport

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"core/internal/testharness/testsetup"
	"core/server/metadata"
	worktree "core/server/worktreeservice"
	taskimportpb "core/shared/protoapi/gen/kent/api/task_import"
	"core/shared/serverapi"
	"google.golang.org/protobuf/proto"
)

func TestDestinationFromNestedWorkspaceAndExplicitProject(t *testing.T) {
	store := testsetup.OpenStore(t, t.TempDir())
	root := t.TempDir()
	binding, err := store.CreateProjectForWorkspaceWithKey(t.Context(), root, "Import", "IMP")
	if err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(root, "nested")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	keyCollision := filepath.Join(child, binding.ProjectKey)
	if err := os.Mkdir(keyCollision, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateProjectForWorkspaceWithKey(t.Context(), keyCollision, "Other", "OTHER"); err != nil {
		t.Fatal(err)
	}
	for _, request := range []*taskimportpb.Request{
		{Cwd: child},
		{Cwd: t.TempDir(), Project: proto.String(binding.ProjectID)},
		{Cwd: t.TempDir(), Project: proto.String(root)},
		{Cwd: child, Project: proto.String(binding.ProjectKey)},
		{Cwd: root, Project: proto.String("nested")},
	} {
		destination, err := resolveDestination(t.Context(), store, request)
		if err != nil {
			t.Fatal(err)
		}
		if destination != binding.ProjectID {
			t.Fatalf("got %q, want %q", destination, binding.ProjectID)
		}
	}
}

func TestImportReportsMissingProjectKey(t *testing.T) {
	store := testsetup.OpenStore(t, t.TempDir())
	service := New(store, nil, nil, nil, nil)
	const missingKey = "ABSENT"
	_, err := service.ImportTasks(t.Context(), &taskimportpb.Request{
		Cwd: t.TempDir(), Project: proto.String(missingKey),
	}, nil)
	var failure *serverapi.TaskImportError
	if !errors.As(err, &failure) ||
		failure.Detail.GetPhase() != taskimportpb.FailurePhase_FAILURE_PHASE_RESOLUTION ||
		failure.Detail.GetCode() != taskimportpb.FailureCode_FAILURE_CODE_UNAVAILABLE ||
		failure.Detail.GetProjectKeyNotFound().GetProjectKey() != missingKey {
		t.Fatalf("missing Project key %q returned %v", missingKey, err)
	}
}

func TestDestinationUsesBareUppercaseWorkspacePathWhenProjectKeyIsAbsent(t *testing.T) {
	store := testsetup.OpenStore(t, t.TempDir())
	cwd := t.TempDir()
	const name = "CHECKOUT"
	root := filepath.Join(cwd, name)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	binding, err := store.CreateProjectForWorkspaceWithKey(t.Context(), root, "Import", "IMP")
	if err != nil {
		t.Fatal(err)
	}
	destination, err := resolveDestination(t.Context(), store, &taskimportpb.Request{
		Cwd: cwd, Project: proto.String(name),
	})
	if err != nil || destination != binding.ProjectID {
		t.Fatalf("bare Workspace path resolved to %q with error %v, want %q", destination, err, binding.ProjectID)
	}
}

func TestMissingProjectKeyDoesNotSelectAnAncestorOfABarePath(t *testing.T) {
	store := testsetup.OpenStore(t, t.TempDir())
	cwd := t.TempDir()
	const name = "CHECKOUT"
	binding, err := store.CreateProjectForWorkspaceWithKey(t.Context(), cwd, "Import", "IMP")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(cwd, name), 0700); err != nil {
		t.Fatal(err)
	}
	request := &taskimportpb.Request{Cwd: cwd, Project: proto.String(name)}
	_, err = resolveDestination(t.Context(), store, request)
	var missing serverapi.ProjectKeyNotFoundError
	if !errors.As(err, &missing) || missing.ProjectKey != name {
		t.Fatalf("bare selector returned %v, want missing Project key %q", err, name)
	}

	request.Project = proto.String("." + string(filepath.Separator) + name)
	destination, err := resolveDestination(t.Context(), store, request)
	if err != nil || destination != binding.ProjectID {
		t.Fatalf("explicit Workspace path resolved to %q with error %v, want %q", destination, err, binding.ProjectID)
	}
}

func TestMissingProjectKeyReportsAmbiguousExactWorkspace(t *testing.T) {
	store := testsetup.OpenStore(t, t.TempDir())
	cwd := t.TempDir()
	const name = "SHARED"
	root := filepath.Join(cwd, name)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateProjectForWorkspaceWithKey(t.Context(), root, "One", "ONE"); err != nil {
		t.Fatal(err)
	}
	second, err := store.CreateProjectForWorkspaceWithKey(t.Context(), t.TempDir(), "Two", "TWO")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AttachWorkspaceToProject(t.Context(), second.ProjectID, root); err != nil {
		t.Fatal(err)
	}
	_, err = resolveDestination(t.Context(), store, &taskimportpb.Request{
		Cwd: cwd, Project: proto.String(name),
	})
	var ambiguous serverapi.WorkspaceBindingAmbiguousError
	if !errors.As(err, &ambiguous) || len(ambiguous.ProjectIDs) != 2 {
		t.Fatalf("shared Workspace returned %v, want two candidate Projects", err)
	}
}

func TestRepositorySelection(t *testing.T) {
	store := testsetup.OpenStore(t, t.TempDir())
	main := t.TempDir()
	cwd := t.TempDir()
	git := func(root string, args ...string) {
		t.Helper()
		if output, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%s %v", output, err)
		}
	}
	git(main, "init")
	git(main, "remote", "add", "origin", "https://github.com/main/repo.git")
	binding, err := store.CreateProjectForWorkspaceWithKey(t.Context(), main, "Main", "MAIN")
	if err != nil {
		t.Fatal(err)
	}
	inspector := worktree.NewGitInspector(nil)
	request := &taskimportpb.Request{Cwd: cwd}
	check := func(owner string) {
		t.Helper()
		repo, err := resolveRepository(t.Context(), store, inspector, request, binding.ProjectID)
		if err != nil || repo.Owner != owner {
			t.Fatalf("%+v %v", repo, err)
		}
	}
	check("main")
	git(cwd, "init")
	check("main")
	git(cwd, "remote", "add", "origin", "git@github.com:cwd/repo.git")
	check("cwd")
	git(cwd, "remote", "add", "another", "https://github.com/other/repo.git")
	if _, err := resolveRepository(t.Context(), store, inspector, request, binding.ProjectID); err == nil {
		t.Fatal("ambiguous remotes accepted")
	}
	request.Repository = proto.String("explicit/repo")
	check("explicit")
}

func TestDestinationRequiresResolutionForSharedWorkspace(t *testing.T) {
	store := testsetup.OpenStore(t, t.TempDir())
	root := t.TempDir()
	first, err := store.CreateProjectForWorkspaceWithKey(t.Context(), root, "One", "ONE")
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.CreateProjectForWorkspaceWithKey(t.Context(), t.TempDir(), "Two", "TWO")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AttachWorkspaceToProject(t.Context(), second.ProjectID, root); err != nil {
		t.Fatal(err)
	}
	_, err = resolveDestination(t.Context(), store, &taskimportpb.Request{Cwd: root})
	var ambiguous serverapi.WorkspaceBindingAmbiguousError
	if !errors.As(err, &ambiguous) {
		t.Fatalf("expected ambiguity, got %v", err)
	}
	destination, err := resolveDestination(t.Context(), store, &taskimportpb.Request{Cwd: root, Project: proto.String(first.ProjectID)})
	if err != nil || destination != first.ProjectID {
		t.Fatalf("%s %v", destination, err)
	}
}

func TestDestinationFromManagedWorktree(t *testing.T) {
	store := testsetup.OpenStore(t, t.TempDir())
	binding, err := store.CreateProjectForWorkspaceWithKey(t.Context(), t.TempDir(), "Managed", "MAN")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	err = store.UpsertWorktreeRecord(t.Context(), metadata.WorktreeRecord{
		ID: "managed-worktree", WorkspaceID: binding.WorkspaceID, CanonicalRoot: root, GitMetadataJSON: "{}",
	})
	if err != nil {
		t.Fatal(err)
	}
	destination, err := resolveDestination(t.Context(), store, &taskimportpb.Request{Cwd: root})
	if err != nil || destination != binding.ProjectID {
		t.Fatalf("%s %v", destination, err)
	}
}
