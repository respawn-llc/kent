package metadata

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"core/shared/serverapi"
)

func TestScopedWorkspacePathRetainsMissingWorkspaceOwnershipThroughAlias(t *testing.T) {
	store, _, source := newMetadataTestStore(t)
	other, err := store.CreateProjectForWorkspaceWithKey(t.Context(), t.TempDir(), "Project", "")
	if err != nil {
		t.Fatal(err)
	}
	realParent := t.TempDir()
	root := filepath.Join(realParent, "workspace")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	binding, err := store.AttachWorkspaceToProject(t.Context(), source.ProjectID, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(realParent, alias); err != nil {
		t.Fatal(err)
	}
	result, err := store.ResolveProjectWorkspacePath(t.Context(), other.ProjectID, filepath.Join(alias, "workspace"))
	if err != nil || result.Kind != ProjectWorkspacePathOtherProject || result.CanonicalRoot != binding.CanonicalRoot {
		t.Fatalf("scoped missing Workspace = %+v, error = %v", result, err)
	}
	aliasedRoot := filepath.Join(alias, "workspace")
	third, err := store.CreateProjectForWorkspaceWithKey(t.Context(), t.TempDir(), "Project", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AttachWorkspaceToProject(t.Context(), third.ProjectID, aliasedRoot); err != nil {
		t.Fatal(err)
	}
	preferred, err := store.ResolveWorkspacePathPreferringProject(t.Context(), other.ProjectID, aliasedRoot)
	if err != nil || preferred.Kind != ProjectWorkspacePathWorkspace || preferred.Binding.WorkspaceID != binding.WorkspaceID {
		t.Fatalf("preferred missing Workspace = %+v, error = %v", preferred, err)
	}
	canonical, unscoped, err := store.ResolveWorkspacePath(t.Context(), aliasedRoot)
	if err != nil || unscoped == nil || unscoped.WorkspaceID != binding.WorkspaceID || canonical != binding.CanonicalRoot {
		t.Fatalf("unscoped missing Workspace = %+v at %q, error = %v", unscoped, canonical, err)
	}
	startup, err := store.EnsureWorkspaceBinding(t.Context(), aliasedRoot)
	if err != nil || startup.WorkspaceID != binding.WorkspaceID {
		t.Fatalf("startup missing Workspace = %+v, error = %v", startup, err)
	}
	if _, err := store.AttachWorkspaceToProject(t.Context(), third.ProjectID, binding.CanonicalRoot); err != nil {
		t.Fatal(err)
	}
	_, err = store.ResolveWorkspacePathPreferringProject(t.Context(), other.ProjectID, aliasedRoot)
	if ambiguous, ok := serverapi.AsWorkspaceBindingAmbiguous(err); !ok || len(ambiguous.ProjectIDs) != 2 {
		t.Fatalf("preferred lookup with two canonical attachments = %v", err)
	}
	_, _, err = store.ResolveWorkspacePath(t.Context(), aliasedRoot)
	if ambiguous, ok := serverapi.AsWorkspaceBindingAmbiguous(err); !ok || len(ambiguous.ProjectIDs) != 2 {
		t.Fatalf("unscoped lookup with two canonical attachments = %v", err)
	}
	missingAlias := filepath.Join(alias, "attached-while-missing")
	if _, err := store.AttachWorkspaceToProject(t.Context(), source.ProjectID, missingAlias); err != nil {
		t.Fatal(err)
	}
	result, err = store.ResolveProjectWorkspacePath(t.Context(), other.ProjectID, missingAlias)
	if err != nil || result.Kind != ProjectWorkspacePathOtherProject {
		t.Fatalf("scoped Workspace attached while missing = %+v, error = %v", result, err)
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing-parent"), alias); err != nil {
		t.Fatal(err)
	}
	for _, resolve := range []func() (string, error){
		func() (string, error) {
			_, found, err := store.ResolveWorkspacePath(t.Context(), aliasedRoot)
			if found == nil {
				return "", err
			}
			return found.ProjectID, err
		},
		func() (string, error) {
			found, err := store.ResolveWorkspacePathPreferringProject(t.Context(), other.ProjectID, aliasedRoot)
			return found.Binding.ProjectID, err
		},
		func() (string, error) {
			found, err := store.ResolveProjectWorkspacePath(t.Context(), third.ProjectID, aliasedRoot)
			return found.Binding.ProjectID, err
		},
	} {
		projectID, err := resolve()
		if err != nil || projectID != third.ProjectID {
			t.Fatalf("stored Workspace under dangling parent = %q, error = %v", projectID, err)
		}
	}
}

func TestListProjectWorkspaceCatalogPageOrderingAndFormerLimit(t *testing.T) {
	store, _, source := newMetadataTestStore(t)
	ctx := context.Background()
	var oldest Binding
	const formerLimit = 500
	for index := 0; index < formerLimit; index++ {
		binding, err := store.AttachWorkspaceToProject(ctx, source.ProjectID, t.TempDir())
		if err != nil {
			t.Fatalf("attach %d: %v", index, err)
		}
		if index == 0 {
			oldest = binding
		}
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE workspaces SET created_at_unix_ms = 1 WHERE id = ?", oldest.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	first, err := store.ListProjectWorkspaceCatalogPage(ctx, source.ProjectID, 0, MaxProjectWorkspacePageSize)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Workspaces) != MaxProjectWorkspacePageSize || !first.Workspaces[0].IsDefault ||
		first.NextOffset == nil || *first.NextOffset != MaxProjectWorkspacePageSize {
		t.Fatalf("first page = %+v", first)
	}
	last, err := store.ListProjectWorkspaceCatalogPage(ctx, source.ProjectID, formerLimit, MaxProjectWorkspacePageSize)
	if err != nil {
		t.Fatal(err)
	}
	if len(last.Workspaces) != 1 || last.Workspaces[0].WorkspaceID != oldest.WorkspaceID || last.NextOffset != nil {
		t.Fatalf("last page = %+v", last)
	}
}

func TestListProjectWorkspaceCatalogPageUsesWorkspaceIDForTimestampTies(t *testing.T) {
	store, _, source := newMetadataTestStore(t)
	ctx := context.Background()
	first, err := store.AttachWorkspaceToProject(ctx, source.ProjectID, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.AttachWorkspaceToProject(ctx, source.ProjectID, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE workspaces SET created_at_unix_ms = 1, id = ? WHERE id = ?", "workspace-z-tie", first.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE workspaces SET created_at_unix_ms = 1, id = ? WHERE id = ?", "workspace-a-tie", second.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	page, err := store.ListProjectWorkspaceCatalogPage(ctx, source.ProjectID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got := []string{page.Workspaces[1].WorkspaceID, page.Workspaces[2].WorkspaceID}; got[0] != "workspace-a-tie" || got[1] != "workspace-z-tie" {
		t.Fatalf("tied Workspace order = %v", got)
	}
}

func TestListProjectWorkspaceCatalogPageDistinguishesMissingProjectAndPastEnd(t *testing.T) {
	store, _, source := newMetadataTestStore(t)
	if _, err := store.ListProjectWorkspaceCatalogPage(context.Background(), "missing-project", 0, 10); !errors.Is(err, serverapi.ErrProjectNotFound) {
		t.Fatalf("missing Project error = %v", err)
	}
	page, err := store.ListProjectWorkspaceCatalogPage(context.Background(), source.ProjectID, 10_000, 10)
	if err != nil || len(page.Workspaces) != 0 || page.NextOffset != nil {
		t.Fatalf("past-end page = %+v, error = %v", page, err)
	}
}
