package workflowstore

import (
	"bytes"
	"core/server/metadata"
	"core/server/metadata/sqlitegen"
	"core/server/workflowfile"
	"core/shared/runtimeids"
	"crypto/sha256"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func TestFileApplyRevisions(t *testing.T) {
	ctx, s, b := newTestStoreContext(t)
	id := runtimeids.NewWorkflowID()
	doc := workflowfile.Definition{SchemaVersion: 1, Revision: 3, ID: id, Name: "File", Nodes: map[workflowfile.Key]workflowfile.Node{"start": {Kind: "start"}, "done": {Kind: "terminal"}}, Transitions: map[workflowfile.Key]workflowfile.Transition{"finish": {Source: "start", Name: new("Finish"), Branches: map[workflowfile.Key]workflowfile.Branch{"done": {Target: "done"}}}}}
	req := FileApplyRequest{Definition: doc, Path: filepath.Join(b.CanonicalRoot, "demo.kwf"), Hash: sha256.Sum256([]byte("first"))}
	apply := func(want ApplyOutcome) {
		t.Helper()
		r, err := s.ApplyWorkflowFile(ctx, req)
		if err != nil || r.Outcome != want {
			t.Fatalf("outcome %s want %s; blockers=%+v err=%v", r.Outcome, want, r.Graph.Blockers, err)
		}
	}
	apply(FileApplied)
	apply(FileAlreadyApplied)
	req.Hash = sha256.Sum256([]byte("different"))
	apply(FileIneligible)
	req.Definition.Revision = 2
	apply(FileIneligible)
	req.Definition.Revision = 9
	apply(FileApplied)
	_, record, err := s.GetDefinition(ctx, id)
	if err != nil || record.Version != 9 {
		t.Fatal(record, err)
	}
	req.Definition.Revision = 10
	tr := req.Definition.Transitions["finish"]
	tr.Name = nil
	req.Definition.Transitions["finish"] = tr
	apply(FileBlocked)
	if _, err = s.db.ExecContext(ctx, `UPDATE workflow_transition_groups SET display_name = '' WHERE source_node_id IN (SELECT id FROM workflow_nodes WHERE workflow_id = ?)`, id); err != nil {
		t.Fatal(err)
	}
	apply(FileBlocked)
	source, err := s.metadata.ResolveWorkflowSource(ctx, id, req.Path, nil)
	if err != nil || source.Applied.Version != 9 || !bytes.Equal(source.AppliedHash, req.Hash[:]) {
		t.Fatal(source, err)
	}
}

func TestFileApplyChecksBothSourceOwnersAtCommit(t *testing.T) {
	ctx, s, b := newTestStoreContext(t)
	d := workflowfile.Definition{ID: runtimeids.NewWorkflowID(), Name: "A", Revision: 1, Nodes: map[workflowfile.Key]workflowfile.Node{"start": {Kind: "start"}, "end": {Kind: "terminal"}}}
	f := FileApplyRequest{Definition: d, Path: filepath.Join(b.CanonicalRoot, "shared.kwf"), WorkspaceID: &b.WorkspaceID, Hash: sha256.Sum256([]byte("one"))}
	r, p, first, err := s.prepareFileApply(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	other := f
	other.Definition.ID = runtimeids.NewWorkflowID()
	res, err := s.ApplyWorkflowFile(ctx, other)
	if err != nil || res.Outcome != FileApplied {
		t.Fatal(res, err)
	}
	// The established source is now expressed as an absolute path.
	if err := s.queries.SetWorkflowAbsoluteSource(ctx, sqlitegen.SetWorkflowAbsoluteSourceParams{WorkflowID: other.Definition.ID, Path: f.Path}); err != nil {
		t.Fatal(err)
	}
	var conflict metadata.WorkflowSourceConflict
	if _, err := s.publishGraph(ctx, r, p, &f, first); !errors.As(err, &conflict) {
		t.Fatal(err)
	}
	if _, err := s.queries.GetWorkflow(ctx, d.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	other.Definition.Revision++
	r, p, first, err = s.prepareFileApply(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.queries.SetWorkflowAbsoluteSource(ctx, sqlitegen.SetWorkflowAbsoluteSourceParams{WorkflowID: other.Definition.ID, Path: f.Path + ".moved"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.publishGraph(ctx, r, p, &other, first); !errors.As(err, &conflict) {
		t.Fatal(err)
	}
	row, err := s.queries.GetWorkflow(ctx, other.Definition.ID)
	if err != nil || row.Version != 1 {
		t.Fatal(row, err)
	}
}
