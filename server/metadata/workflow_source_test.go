package metadata

import (
	"bytes"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"core/server/metadata/sqlitegen"
	"core/shared/runtimeids"
)

func TestWorkflowSourceNearestContext(t *testing.T) {
	s, _, owner := newMetadataTestStore(t)
	root := filepath.Join(owner.CanonicalRoot, "nested")
	w, err := s.AttachWorkspaceToProject(t.Context(), owner.ProjectID, root)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(w.CanonicalRoot, "flow.kwf")
	id := runtimeids.NewWorkflowID()
	check := func(path string, root, workspace *string) {
		t.Helper()
		f, err := s.ResolveWorkflowSource(t.Context(), id, path, nil)
		if err != nil {
			t.Fatal(err)
		}
		equal := func(a, b *string) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }
		if !equal(f.ValidationRoot, root) || !equal(f.Location.WorkspaceID, workspace) {
			t.Fatal(f)
		}
	}
	check(path, &w.CanonicalRoot, &w.WorkspaceID)
	other, err := s.CreateProjectForWorkspaceWithKey(t.Context(), t.TempDir(), "Second", "SECOND")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.AttachWorkspaceToProject(t.Context(), other.ProjectID, w.CanonicalRoot); err != nil {
		t.Fatal(err)
	}
	check(path, &w.CanonicalRoot, nil)
	check(filepath.Join(t.TempDir(), "other.kwf"), nil, nil)
	if _, err := s.queries.InsertWorkflow(t.Context(), sqlitegen.InsertWorkflowParams{ID: id, Name: "Shared", Version: 7, ExecutionTargetPolicy: "none", CreatedAtUnixMs: 1, UpdatedAtUnixMs: 1}); err != nil {
		t.Fatal(err)
	}
	hash := make([]byte, 32)
	if err := s.queries.PutWorkflowSource(t.Context(), sqlitegen.PutWorkflowSourceParams{WorkflowID: id, WorkspaceID: sql.NullString{String: w.WorkspaceID, Valid: true}, Path: "flow.kwf", AppliedHash: hash}); err != nil {
		t.Fatal(err)
	}
	check(path, &w.CanonicalRoot, &w.WorkspaceID)
	across, err := s.ResolveWorkflowSource(t.Context(), id, path, &other.WorkspaceID)
	if err != nil || across.Location.WorkspaceID == nil || *across.Location.WorkspaceID != w.WorkspaceID || *across.ValidationRoot != other.CanonicalRoot {
		t.Fatal(across, err)
	}
	for _, tc := range []struct {
		id     runtimeids.WorkflowID
		path   string
		reason SourceConflictReason
	}{{runtimeids.NewWorkflowID(), path, SourceUUIDChanged}, {id, path + ".copy", SourceUUIDAtOtherPath}} {
		root, err := s.WorkflowValidationRoot(t.Context(), tc.path, nil)
		if err != nil || root == nil || *root != w.CanonicalRoot {
			t.Fatal(root, err)
		}
		_, err = s.ResolveWorkflowSource(t.Context(), tc.id, tc.path, nil)
		var conflict WorkflowSourceConflict
		if !errors.As(err, &conflict) || conflict.Reason != tc.reason || conflict.Path != tc.path || conflict.ID != tc.id {
			t.Fatal(err)
		}
	}
	blockers, err := s.UnlinkProjectWorkspaceWithRuntimeBlockers(t.Context(), owner.ProjectID, w.WorkspaceID, nil, nil)
	if err != nil || len(blockers) != 0 {
		t.Fatal(blockers, err)
	}
	check(path, &w.CanonicalRoot, nil)
	saved, err := s.queries.GetWorkflowSource(t.Context(), id)
	if err != nil || saved.Path != path || !bytes.Equal(hash, saved.AppliedHash) {
		t.Fatal(saved, err)
	}
}
