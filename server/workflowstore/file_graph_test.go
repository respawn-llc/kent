package workflowstore

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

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
	r := workflowfile.Renames{Transitions: map[workflowfile.Key]workflowfile.Key{"start": "launch"}, Branches: map[workflowfile.BranchRef]workflowfile.BranchRef{{Transition: "start", Branch: "start"}: {Transition: "launch", Branch: "done"}}}
	def, err := resolveFileGraph(doc, f.def, r)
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
}

func TestFileGraphProtectsArrivedBranchAndFanoutIdentity(t *testing.T) {
	ctx, s, b := newTestStoreContext(t)
	id := runtimeids.NewWorkflowID()
	observe := func(revision int, fanout, key string) FileApplyRequest {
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
  join_a: {name: Join, from: left, branches: {next: {to: join}}}
  join_b: {name: Join, from: check, branches: {next: {to: join}}}
  finish: {name: Finish, from: join, branches: {next: {to: finish, prompt: {text: Finish}}}}
  done: {name: Done, from: finish, branches: {next: {to: done}}}
`, revision, id, fanout, key))
		doc, err := workflowfile.Decode(raw)
		if err != nil {
			t.Fatal(err)
		}
		return FileApplyRequest{Definition: doc.Definition, Path: filepath.Join(b.CanonicalRoot, "flow.kwf"), Hash: sha256.Sum256(raw), Roles: s.roleResolver}
	}
	initial := observe(1, "split", "review")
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
		req := observe(2, "split", "verify")
		req.Confirmation = &WorkflowGraphSaveImpact{RemovedEdgeCount: 1}
		if replace {
			req = observe(2, "replacement", "review")
			req.Confirmation = &WorkflowGraphSaveImpact{RemovedEdgeCount: 2, RemovedTransitionGroupCount: 1}
		}
		result, err := s.ApplyWorkflowFile(ctx, req)
		if err != nil || result.Outcome != FileBlocked || !slices.ContainsFunc(result.Graph.Blockers, func(b WorkflowGraphSaveBlocker) bool { return b.Code == "file_task_reference" }) {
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
	if joined := complete(sibling, "join_b", nil); len(joined.Mutation.Created) != 1 {
		t.Fatal(joined)
	}
}
