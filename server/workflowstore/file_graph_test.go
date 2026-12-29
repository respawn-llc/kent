package workflowstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"core/server/metadata/sqlitegen"
	"core/server/workflow"
	"core/server/workflowfile"
	"core/shared/runtimeids"
)

func TestFileGraphMatchesScopedRenamesBeforeKeys(t *testing.T) {
	f := newGraphSaveFixture(t, createValidWorkflow)
	var doc workflowfile.Definition
	doc.ID = f.workflowID
	doc.Nodes = map[workflowfile.Key]workflowfile.Node{}
	for _, n := range f.def.Nodes {
		doc.Nodes[workflowfile.Key(workflow.NodeKey(n))] = workflowfile.Node{Kind: n.Kind()}
	}
	doc.Transitions = map[workflowfile.Key]workflowfile.Transition{
		"launch": {Source: workflowfile.Key(workflow.NodeKey(nodeByKind(t, f.def, workflow.NodeKindStart))), Branches: map[workflowfile.Key]workflowfile.Branch{"done": {Target: "agent"}}},
		"done":   {Source: "agent", Branches: map[workflowfile.Key]workflowfile.Branch{"done": {Target: workflowfile.Key(workflow.NodeKey(nodeByKind(t, f.def, workflow.NodeKindTerminal)))}}},
	}
	r := workflow.KeyPairs{Transitions: map[workflow.ModelKey]workflow.ModelKey{"start": "launch"}, Branches: map[workflow.BranchKey]workflow.BranchKey{{Transition: "start", Branch: "start"}: {Transition: "launch", Branch: "done"}}}
	def, _, err := resolveFileGraph(doc, f.def, r)
	if err != nil {
		t.Fatal(err)
	}
	if len(def.Edges) != len(f.def.Edges) {
		t.Fatal(def.Edges)
	}
	for i, e := range def.Edges {
		if e.ID != f.def.Edges[i].ID || e.Key != "done" {
			t.Fatal(e)
		}
	}
	// Reusing the old parent's spelling does not give its new branch the
	// identity of a branch deleted beneath the renamed logical parent.
	delete(doc.Transitions["launch"].Branches, "done")
	doc.Transitions["start"] = workflowfile.Transition{Source: "agent", Branches: map[workflowfile.Key]workflowfile.Branch{"start": {Target: "agent"}}}
	r.Branches = nil
	changed, _, err := resolveFileGraph(doc, f.def, r)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range changed.Edges {
		if e.Key == "start" && slices.ContainsFunc(f.def.Edges, func(old workflow.Edge) bool { return e.ID == old.ID }) {
			t.Fatal("new parent's branch reused a removed branch identity")
		}
	}
	result, err := f.store.PreviewWorkflowGraphSave(f.ctx, NewWorkflowGraphSaveRequest(changed, f.record.Version))
	if err != nil || !result.ConfirmationRequired || result.Impact.RemovedEdgeCount != 1 {
		t.Fatal(result, err)
	}
}

func saveEditedDefinition(t *testing.T, opened *workflowfile.Document, next workflowfile.Definition, renamed workflow.KeyPairs) ([]byte, *workflowfile.Document, *workflowfile.SavedEdit) {
	t.Helper()
	match, err := workflow.MatchAppliedGraphKeys(opened.GraphKeys(), next.GraphKeys(), renamed)
	if err != nil {
		t.Fatal(err)
	}
	data, saved, evidence, err := opened.Render(next, workflowfile.Edit{Retained: match.Retained}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return data, saved, evidence
}

func TestFileApplyDocumentOnlyRenames(t *testing.T) {
	ctx, s, b := newTestStoreContext(t)
	s.db.SetMaxOpenConns(1)
	d, err := workflowfile.Decode([]byte(fmt.Sprintf(`schema_version: 1
revision: 1
id: %s
name: Review
nodes:
  start: {kind: start}
  review: {kind: terminal, x-owner: original}
transitions: {}
`, runtimeids.NewWorkflowID())))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []workflowfile.Key{"review", "extra"} {
		if key == "extra" {
			next := d.Definition
			next.Nodes = maps.Clone(d.Nodes)
			next.Revision++
			next.Nodes[key] = workflowfile.Node{Kind: workflow.NodeKindAgent, Assignee: new("coder")}
			_, d, _ = saveEditedDefinition(t, d, next, workflow.KeyPairs{})
		}
		dest := key + "_v2"
		next := d.Definition
		next.Nodes = maps.Clone(d.Nodes)
		next.Nodes[dest] = d.Nodes[key]
		delete(next.Nodes, key)
		raw, saved, edit := saveEditedDefinition(t, d, next, workflow.KeyPairs{Nodes: map[workflow.ModelKey]workflow.ModelKey{workflow.ModelKey(key): workflow.ModelKey(dest)}})
		d = saved
		req := FileApplyRequest{Definition: d.Definition, Path: filepath.Join(b.CanonicalRoot, "renames.kwf"), Hash: sha256.Sum256(raw), SavedEdit: edit}
		req.ReadRoles = func(*string) (workflow.RoleResolver, error) {
			read, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			_, err := s.queries.GetWorkspaceByID(read, b.WorkspaceID)
			return nil, err
		}
		result, err := s.ApplyWorkflowFile(ctx, req)
		if err != nil || result.Outcome != FileApplied || !slices.ContainsFunc(result.Graph.Definition.Nodes, func(n workflow.Node) bool { return workflow.NodeKey(n) == workflow.ModelKey(dest) }) {
			t.Fatal(result, err)
		}
	}
}

func TestFileGraphProtectsArrivedBranchAndFanoutIdentity(t *testing.T) {
	ctx, s, b := newTestStoreContext(t)
	id := runtimeids.NewWorkflowID()
	observe := func(revision int, fanout, key string, reportOn *workflowfile.Key) FileApplyRequest {
		report := func(join workflowfile.Key) string {
			if reportOn != nil && *reportOn == join {
				return ", parameters: [{key: report, description: Review result}]"
			}
			return ""
		}
		raw := []byte(fmt.Sprintf(`schema_version: 1
revision: %d
id: %s
name: Shared
nodes:
  start: {kind: start}
  plan: &agent {kind: agent, subagent_role: coder}
  left: *agent
  right: *agent
  check: *agent
  join: {kind: join}
  finish: *agent
  done: {kind: terminal}
transitions:
  start: {name: Start, from: start, branches: {next: {to: plan, prompt: {text: Plan}}}}
  %s: {name: Split, from: plan, branches: {%s: {to: left, prompt: {text: Review}}, split_b: {to: right, prompt: {text: Work}}}}
  check: {name: Check, from: right, branches: {next: {to: check, prompt: {text: Check}}}}
  join_a: {name: Join, from: left, branches: {next: {to: join%s}}}
  join_b: {name: Join, from: check, branches: {next: {to: join%s}}}
  finish: {name: Finish, from: join, branches: {next: {to: finish, prompt: {text: Finish}}}}
  done: {name: Done, from: finish, branches: {next: {to: done}}}
`, revision, id, fanout, key, report("join_a"), report("join_b")))
		doc, err := workflowfile.Decode(raw)
		if err != nil {
			t.Fatal(err)
		}
		return FileApplyRequest{Definition: doc.Definition, Path: filepath.Join(b.CanonicalRoot, "flow.kwf"), Hash: sha256.Sum256(raw)}
	}
	initial := observe(1, "split", "review", nil)
	res, err := s.ApplyWorkflowFile(ctx, initial)
	if err != nil || res.Outcome != FileApplied {
		t.Fatal(res, err)
	}
	linkWorkflow(t, ctx, s, b.ProjectID, id, true)
	task := createDefaultTask(t, ctx, s, b.ProjectID)
	start := startTask(t, ctx, s, task.ID).Mutation.Created[0]
	complete := func(ref workflow.CurrentNodeReference, tr string, vals map[string]string) CurrentNodeCompletionOutcome {
		t.Helper()
		out, err := completeCurrentNode(t, s, ctx, CurrentNodeCompletionRequest{Source: ref, TransitionID: tr, OutputValues: vals})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	split := complete(start.Reference, "split", nil)
	var sibling workflow.CurrentNodeReference
	for _, n := range split.Mutation.Created {
		k, _ := n.Reference.TransitionBranchKey()
		if k == "review" {
			complete(n.Reference, "join_a", nil)
		} else {
			sibling = complete(n.Reference, "check", nil).Mutation.Created[0].Reference
		}
	}
	def, record, err := s.GetDefinition(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, replace := range []bool{false, true} {
		req := observe(2, "split", "verify", nil)
		req.Confirmation = &GraphImpactCounts{RemovedEdgeCount: 1}
		if replace {
			req = observe(2, "replacement", "review", nil)
			req.Confirmation = &GraphImpactCounts{RemovedEdgeCount: 2, RemovedTransitionGroupCount: 1}
		}
		result, err := s.ApplyWorkflowFile(ctx, req)
		if err != nil || result.Outcome != FileBlocked || !slices.ContainsFunc(result.Graph.Blockers, func(b WorkflowGraphSaveBlocker) bool {
			r := b.FileReference
			if r == nil || r.TaskID != task.ID {
				return false
			}
			if replace {
				return r.Reason == FileFanoutIdentity && r.Transition != nil && *r.Transition == "split"
			}
			return r.Reason == FileBranchIdentity && r.Branch != nil && r.Branch.Branch == "review"
		}) {
			t.Fatal(result.Graph.Blockers, err)
		}
		after, current, err := s.GetDefinition(ctx, id)
		if err != nil || current.Version != record.Version || !reflect.DeepEqual(after, def) {
			t.Fatal(current, err)
		}
		saved, err := s.queries.GetWorkflowSource(ctx, id)
		if err != nil || !bytes.Equal(saved.AppliedHash, initial.Hash[:]) {
			t.Fatal(saved, err)
		}
	}
	for _, incoming := range []workflowfile.Key{"join_a", "join_b"} {
		req := observe(2, "split", "review", &incoming)
		result, err := s.ApplyWorkflowFile(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if incoming == "join_a" {
			if result.Outcome != FileBlocked || !slices.ContainsFunc(result.Graph.Blockers, func(b WorkflowGraphSaveBlocker) bool {
				r := b.FileReference
				return r != nil && r.Reason == FileMissingJoinValue && r.TaskID == task.ID && r.Branch != nil && r.Branch.Branch == "review" && r.Parameter != nil && *r.Parameter == "report"
			}) {
				t.Fatal(result.Outcome, result.Graph.Blockers)
			}
			after, record, err := s.GetDefinition(ctx, id)
			if err != nil || record.Version != 1 || !reflect.DeepEqual(after, def) {
				t.Fatal(record, err)
			}
			source, err := s.queries.GetWorkflowSource(ctx, id)
			if err != nil || !bytes.Equal(source.AppliedHash, initial.Hash[:]) {
				t.Fatal(source, err)
			}
		} else if result.Outcome != FileApplied {
			t.Fatal(result.Outcome, result.Graph.Blockers)
		}
	}
	joined := complete(sibling, "join_b", map[string]string{"report": "ok"})
	if len(joined.Mutation.Created) != 1 {
		t.Fatal(joined)
	}
	req := observe(3, "split", "review", nil)
	_, opened, err := req.Definition.Encode()
	if err != nil {
		t.Fatal(err)
	}
	req.Definition.Transitions["fan_out"] = req.Definition.Transitions["split"]
	delete(req.Definition.Transitions, "split")
	branches := req.Definition.Transitions["fan_out"].Branches
	branches["verify"] = branches["review"]
	delete(branches, "review")
	raw, saved, edit := saveEditedDefinition(t, opened, req.Definition, workflow.KeyPairs{
		Transitions: map[workflow.ModelKey]workflow.ModelKey{"split": "fan_out"},
		Branches:    map[workflow.BranchKey]workflow.BranchKey{{Transition: "split", Branch: "review"}: {Transition: "fan_out", Branch: "verify"}},
	})
	req.Definition, req.Hash, req.SavedEdit = saved.Definition, sha256.Sum256(raw), edit
	var node workflow.NodeID
	for _, n := range def.Nodes {
		if workflow.NodeKey(n) == "left" {
			node = workflow.NodeIDOf(n)
		}
	}
	nodeID, err := runtimeids.GraphEntityIDBlob(string(node))
	if err != nil {
		t.Fatal(err)
	}
	var session string
	if err := s.db.QueryRowContext(ctx, `SELECT session_id FROM session_workflow_node_associations WHERE node_id=? AND transition_branch_key='review' LIMIT 1`, nodeID).Scan(&session); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []workflow.BranchKey{{Transition: "split", Branch: "review"}, {Transition: "fan_out", Branch: "verify"}} {
		key := string(scope.Branch)
		row := sqlitegen.UpsertBranchSessionWorkflowNodeAssociationParams{SessionID: session, NodeID: nodeID, TransitionBranchKey: sql.NullString{Valid: true, String: key}, AssociatedAtUnixMs: 123}
		if err := s.queries.UpsertBranchSessionWorkflowNodeAssociation(ctx, row); err != nil {
			t.Fatal(err)
		}
		result, err := s.ApplyWorkflowFile(ctx, req)
		if err != nil || result.Outcome != FileBlocked || !slices.ContainsFunc(result.Graph.Blockers, func(b WorkflowGraphSaveBlocker) bool {
			r := b.FileReference
			return r != nil && r.Reason == FileSavedSession && r.TaskID == task.ID && r.SessionID != nil && *r.SessionID == session && r.Branch != nil && *r.Branch == scope
		}) {
			t.Fatal(result.Outcome, result.Graph.Blockers, err)
		}
		if key == "review" {
			if _, err := s.db.ExecContext(ctx, `DELETE FROM session_workflow_node_associations WHERE node_id=? AND transition_branch_key=?`, nodeID, key); err != nil {
				t.Fatal(err)
			}
		}
	}
	complete(joined.Mutation.Created[0].Reference, "done", nil)
	result, err := s.ApplyWorkflowFile(ctx, req)
	if err != nil || result.Outcome != FileApplied {
		t.Fatal(result.Outcome, result.Graph.Blockers, err)
	}
	retained, err := s.queries.GetLatestBranchTaskSessionAssociationForNode(ctx, sqlitegen.GetLatestBranchTaskSessionAssociationForNodeParams{TaskID: sql.NullString{Valid: true, String: string(task.ID)}, NodeID: nodeID, TransitionBranchKey: sql.NullString{Valid: true, String: "verify"}})
	if err != nil || retained.SessionID != session || retained.AssociatedAtUnixMs != 123 {
		t.Fatal(retained, err)
	}
}
