package workflowstore

import (
	"bytes"
	"core/server/metadata"
	"core/server/metadata/sqlitegen"
	"core/server/workflow"
	"core/server/workflowfile"
	"core/shared/runtimeids"
	"core/shared/workflowcontract"
	"crypto/sha256"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"sigs.k8s.io/kustomize/kyaml/yaml"
	"slices"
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
	for _, mode := range []workflowcontract.ExecutionTargetMode{"", workflowcontract.ExecutionTargetModeAskOnFirstExecution} {
		req.Definition.ExecutionTargetPolicy = &workflowfile.ExecutionTarget{Mode: mode, CustomRef: new("ignored")}
		req.Definition.Revision++
		apply(FileApplied)
		def, _, err := s.GetDefinition(ctx, id)
		if err != nil || def.ExecutionTargetPolicy != workflow.DefaultExecutionTargetPolicy() {
			t.Fatal(def.ExecutionTargetPolicy, err)
		}
	}
	req.Definition.Revision++
	apply(FileApplied)
	_, record, err := s.GetDefinition(ctx, id)
	if err != nil || record.Version != req.Definition.Revision {
		t.Fatal(record, err)
	}
	req.Definition.Revision++
	branch := req.Definition.Transitions["finish"].Branches["done"]
	appliedHash := req.Hash
	req.Hash = sha256.Sum256([]byte("rejected revision"))
	var baseline []workflow.ValidationError
	for _, key := range []*string{new(""), nil} {
		invalid := branch
		invalid.Parameters = []workflowfile.Parameter{{Key: key, Description: "Repair me"}, {Key: new(""), Description: "Also invalid"}}
		req.Definition.Transitions["finish"].Branches["done"] = invalid
		result, err := s.ApplyWorkflowFile(ctx, req)
		issues := result.Graph.ValidationResults[workflow.ValidationContextDraft].BlockingErrors()
		if err != nil || result.Outcome != FileBlocked || !slices.ContainsFunc(issues, func(v workflow.ValidationError) bool { return v.Code == workflow.CodeDuplicateParameter }) || (baseline != nil && !reflect.DeepEqual(baseline, issues)) {
			t.Fatal(result, err)
		}
		baseline = issues
	}
	req.Definition.Transitions["finish"].Branches["done"] = branch
	for _, k := range []workflow.NodeKind{"agent", "terminal", "script"} {
		req.Definition.Nodes["extra"] = workflowfile.Node{Kind: k, CompletionMode: new("unknown")}
		result, err := s.ApplyWorkflowFile(ctx, req)
		if err != nil || result.Outcome != FileBlocked || !slices.ContainsFunc(result.Graph.ValidationResults[workflow.ValidationContextDraft].BlockingErrors(), func(v workflow.ValidationError) bool {
			reason := workflow.CodeNonAgentCompletionMode
			if k == "agent" {
				reason = workflow.CodeUnsupportedCompletionMode
			}
			return v.Code == reason && v.FieldName == "completion_mode" && v.NodeID != nil && v.CompletionMode != nil && *v.CompletionMode == "unknown" && v.NodeKey != nil && *v.NodeKey == "extra" && v.NodeKind != nil && *v.NodeKind == k
		}) {
			t.Fatal(k, result.Outcome, err)
		}
	}
	delete(req.Definition.Nodes, "extra")
	for _, tc := range []struct {
		field string
		n     workflowfile.Node
	}{
		{"script_path", workflowfile.Node{Kind: "agent", ScriptPath: new("run.sh")}},
		{"join_inputs", workflowfile.Node{Kind: "agent", JoinInputProviders: []workflowfile.JoinProvider{{InputName: "report", Provider: workflowfile.BranchRef{Transition: "unknown", Branch: "unknown"}}}}},
		{"subagent_role", workflowfile.Node{Kind: "terminal", Assignee: new("coder")}},
	} {
		req.Definition.Nodes["extra"] = tc.n
		r, err := s.ApplyWorkflowFile(ctx, req)
		if err != nil || r.Outcome != FileBlocked || !slices.ContainsFunc(r.Graph.ValidationResults[workflow.ValidationContextDraft].BlockingErrors(), func(v workflow.ValidationError) bool {
			return v.FieldName == tc.field && v.NodeKey != nil && *v.NodeKey == "extra" && v.NodeID != nil
		}) {
			t.Fatal(tc.field, r.Outcome, err)
		}
	}
	delete(req.Definition.Nodes, "extra")
	assertIssue := func(check func(FileGraphIssue) bool) {
		t.Helper()
		result, err := s.ApplyWorkflowFile(ctx, req)
		if err != nil || result.Outcome != FileBlocked || !slices.ContainsFunc(result.Graph.Blockers, func(b WorkflowGraphSaveBlocker) bool {
			var issue FileGraphIssue
			return errors.As(b.CandidateError, &issue) && check(issue)
		}) {
			t.Fatal(result, err)
		}
	}
	req.Definition.Nodes["join"] = workflowfile.Node{Kind: "join", JoinInputProviders: []workflowfile.JoinProvider{{InputName: "report", Provider: workflowfile.BranchRef{Transition: "finish", Branch: "missing"}}}}
	assertIssue(func(e FileGraphIssue) bool {
		return e.Reason == FileUnknownJoinProvider && e.Node != nil && *e.Node == "join" && e.Provider != nil && e.Provider.Transition == "finish" && e.Provider.Branch == "missing" && e.Input != nil && *e.Input == "report"
	})
	delete(req.Definition.Nodes, "join")
	tr := req.Definition.Transitions["finish"]
	original := tr.Branches["done"]
	tr.Branches["done"] = workflowfile.Branch{Target: "missing"}
	assertIssue(func(e FileGraphIssue) bool {
		return e.Reason == FileUnknownTarget && e.Branch != nil && e.Branch.Transition == "finish" && e.Branch.Branch == "done" && e.ReferencedKey != nil && *e.ReferencedKey == "missing"
	})
	tr.Branches["done"] = original
	tr.Name = nil
	req.Definition.Transitions["finish"] = tr
	apply(FileBlocked)
	if _, err = s.db.ExecContext(ctx, `UPDATE workflow_transition_groups SET display_name = '' WHERE source_node_id IN (SELECT id FROM workflow_nodes WHERE workflow_id = ?)`, id); err != nil {
		t.Fatal(err)
	}
	apply(FileBlocked)
	source, err := s.metadata.ResolveWorkflowSource(ctx, id, req.Path, nil)
	if err != nil || source.Applied.Version != record.Version || !bytes.Equal(source.AppliedHash, appliedHash[:]) {
		t.Fatal(source, err)
	}
}

func TestFileApplyBindsExistingWorkflow(t *testing.T) {
	ctx, s, b := newTestStoreContext(t)
	id := createValidWorkflow(t, ctx, s)
	linkWorkflow(t, ctx, s, b.ProjectID, id, true)
	task := createDefaultTask(t, ctx, s, b.ProjectID)
	current := startTask(t, ctx, s, task.ID).Mutation.Created[0]
	before, record, err := s.GetDefinition(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	start := workflowfile.Key(workflow.NodeKey(nodeByKind(t, before, workflow.NodeKindStart)))
	end := workflowfile.Key(workflow.NodeKey(nodeByKind(t, before, workflow.NodeKindTerminal)))
	var prompt yaml.Node
	if err := prompt.Encode(map[string]string{"text": "Do work."}); err != nil {
		t.Fatal(err)
	}
	d := workflowfile.Definition{ID: id, Revision: record.Version, Name: "From file", Nodes: workflowfile.Keyed[workflowfile.Node]{start: {Kind: "start"}, end: {Kind: "terminal"}, "agent": {Kind: "agent", Assignee: new("coder")}}, Transitions: workflowfile.Keyed[workflowfile.Transition]{
		"start": {Source: start, Name: new("Start"), Branches: workflowfile.Keyed[workflowfile.Branch]{"start": {Target: "agent", Prompt: prompt}}},
		"done":  {Source: "agent", Name: new("Done"), Branches: workflowfile.Keyed[workflowfile.Branch]{"done": {Target: end}}},
	}}
	req := FileApplyRequest{Definition: d, Path: filepath.Join(b.CanonicalRoot, "owned.kwf"), Hash: sha256.Sum256([]byte("owned"))}
	apply := func(want ApplyOutcome) {
		t.Helper()
		r, err := s.ApplyWorkflowFile(ctx, req)
		if err != nil || r.Outcome != want {
			t.Fatal(r, err)
		}
	}
	apply(FileIneligible)
	req.Definition.Revision--
	apply(FileIneligible)
	req.Definition.Revision = record.Version + 3
	node := d.Nodes["agent"]
	node.CompletionMode = new("unknown")
	d.Nodes["agent"] = node
	apply(FileBlocked)
	if _, err := s.queries.GetWorkflowSource(ctx, id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	node.CompletionMode = nil
	d.Nodes["agent"] = node
	apply(FileApplied)
	after, r, err := s.GetDefinition(ctx, id)
	if err != nil || r.Version != req.Definition.Revision || workflow.NodeIDOf(nodeByKind(t, after, workflow.NodeKindAgent)) != current.Reference.NodeID {
		t.Fatal(after, r, err)
	}
	for i, e := range before.Edges {
		if after.Edges[i].ID != e.ID {
			t.Fatal(after.Edges)
		}
	}
	source, err := s.queries.GetWorkflowSource(ctx, id)
	if err != nil || !bytes.Equal(source.AppliedHash, req.Hash[:]) {
		t.Fatal(source, err)
	}
	// The old destination is also being renamed. Its existing values follow
	// that Transition, not the one acquiring its former address.
	if _, err := s.db.ExecContext(ctx, `UPDATE task_current_nodes SET prior_node_values_json=? WHERE task_id=?`,
		`{"transition_parameters":{"done":{"summary":"approved"}}}`, task.ID); err != nil {
		t.Fatal(err)
	}
	raw, _, err := (workflowfile.Document{Definition: req.Definition}).Render(workflowfile.Renames{})
	if err != nil {
		t.Fatal(err)
	}
	opened, err := workflowfile.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	opened.Revision++
	opened.Transitions["finish"] = opened.Transitions["done"]
	opened.Transitions["done"] = opened.Transitions["start"]
	delete(opened.Transitions, "start")
	raw, req.SavedEdit, err = opened.Render(workflowfile.Renames{Transitions: map[workflowfile.Key]workflowfile.Key{"start": "done", "done": "finish"}})
	if err != nil {
		t.Fatal(err)
	}
	saved, err := workflowfile.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	req.Definition, req.Hash = saved.Definition, sha256.Sum256(raw)
	apply(FileApplied)
	nodes, err := s.ListCurrentNodes(ctx, task.ID)
	if err != nil || len(nodes) != 1 {
		t.Fatal(nodes, err)
	}
	values := nodes[0].PriorValues.TransitionParameters
	if _, old := values["done"]; old || values["finish"]["summary"] != "approved" {
		t.Fatal(values)
	}
}

func TestFileApplyChecksBothSourceOwnersAtCommit(t *testing.T) {
	ctx, s, b := newTestStoreContext(t)
	d := workflowfile.Definition{ID: runtimeids.NewWorkflowID(), Name: "A", Revision: 1, Nodes: map[workflowfile.Key]workflowfile.Node{"start": {Kind: "start"}, "end": {Kind: "terminal"}}}
	f := FileApplyRequest{Definition: d, Path: filepath.Join(b.CanonicalRoot, "shared.kwf"), WorkspaceID: &b.WorkspaceID, Hash: sha256.Sum256([]byte("one"))}
	var status FileSourceStatus
	r, p, first, err := s.prepareFileApply(ctx, f, &status)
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
	if _, err := s.publishFile(ctx, r, p, f, &first, &status); !errors.As(err, &conflict) {
		t.Fatal(err)
	}
	if _, err := s.queries.GetWorkflow(ctx, d.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	other.Definition.Revision++
	r, p, first, err = s.prepareFileApply(ctx, other, &status)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.queries.SetWorkflowAbsoluteSource(ctx, sqlitegen.SetWorkflowAbsoluteSourceParams{WorkflowID: other.Definition.ID, Path: f.Path + ".moved"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.publishFile(ctx, r, p, other, &first, &status); !errors.As(err, &conflict) {
		t.Fatal(err)
	}
	row, err := s.queries.GetWorkflow(ctx, other.Definition.ID)
	if err != nil || row.Version != 1 {
		t.Fatal(row, err)
	}
}
