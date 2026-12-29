package workflowstore

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"core/server/workflow"
	"core/server/workflowfile"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/workflowcontract"
)

func TestExportLegacyWorkflowPreservesAppliedState(t *testing.T) {
	ctx, store, binding, cfg := newTestStoreWithConfigContext(t)
	id := createLinkedValidWorkflow(t, ctx, store, binding.ProjectID)
	promptText := "  Do work.\n"
	saveWorkflowGraphFixture(t, ctx, store, id, func(_ workflow.Definition, req *WorkflowGraphSaveRequest) {
		req.Metadata = &WorkflowGraphSaveMetadata{Name: "Main Software Engineering", Description: "Synthetic workflow", ExecutionTargetPolicy: &workflow.ExecutionTargetPolicy{
			Mode: workflowcontract.ExecutionTargetModeCustomRef, CustomRef: new("refs/heads/chosen"),
		}}
		for i := range req.Edges {
			if req.Edges[i].Key == "start" {
				req.Edges[i].PromptTemplate = promptText
			}
			if req.Edges[i].Key == "done" {
				req.Edges[i].Parameters = []workflow.Parameter{
					{Key: "zeta", Description: "First value", Purpose: workflow.ParameterPurposeOrdinary},
					{Key: "alpha", Description: "Second value", Purpose: workflow.ParameterPurposeOrdinary},
				}
			}
		}
	})
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	taskBefore, err := store.GetTaskExecutionTargetContext(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	before, record, err := store.GetDefinition(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	links, err := store.ListProjectWorkflowLinks(ctx, binding.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ExportLegacyWorkflowFiles(ctx, cfg.PersistenceRoot); err != nil {
		t.Fatal(err)
	}
	path, err := config.ResolveExistingAncestorRealPath(filepath.Join(cfg.PersistenceRoot, "workflows", "main-software-engineering.kwf"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := workflowfile.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if doc.ID != id || doc.Revision != record.Version || doc.Name != record.Name || doc.Description != record.Description {
		t.Fatalf("exported metadata = %+v; want %+v", doc.Definition, record)
	}
	if !reflect.DeepEqual(doc.ExecutionTargetPolicy.Effective(), record.ExecutionTargetPolicy) {
		t.Fatalf("exported execution target = %+v; want %+v", doc.ExecutionTargetPolicy, record.ExecutionTargetPolicy)
	}
	transition := doc.Transitions["start"]
	start := transition.Branches["start"]
	if start.Prompt == nil || start.Prompt.Text != promptText || transition.Source != "backlog" || start.Target != "agent" {
		t.Fatalf("exported start = %+v, %+v", transition, start)
	}
	params := doc.Transitions["done"].Branches["done"].Parameters
	if want := []workflowfile.Parameter{
		{Key: new("zeta"), Description: "First value", Purpose: workflow.ParameterPurposeOrdinary},
		{Key: new("alpha"), Description: "Second value", Purpose: workflow.ParameterPurposeOrdinary},
	}; !reflect.DeepEqual(params, want) {
		t.Fatalf("exported Parameters = %+v; want %+v", params, want)
	}
	if role := doc.Nodes["agent"].Assignee; role == nil || *role != "coder" {
		t.Fatalf("exported agent = %+v", doc.Nodes["agent"])
	}
	source, err := store.metadata.ResolveWorkflowSource(ctx, id, path, nil)
	hash := sha256.Sum256(raw)
	if err != nil || source.Location.Path != path || source.Location.WorkspaceID != nil || !reflect.DeepEqual(source.AppliedHash, hash[:]) {
		t.Fatalf("exported source = %+v, %v", source, err)
	}
	after, gotRecord, err := store.GetDefinition(ctx, id)
	if err != nil || !reflect.DeepEqual(gotRecord, record) || !reflect.DeepEqual(before, after) {
		t.Fatalf("migration changed applied state: %+v, %+v, %v", after, gotRecord, err)
	}
	gotLinks, err := store.ListProjectWorkflowLinks(ctx, binding.ProjectID)
	if err != nil || !reflect.DeepEqual(gotLinks, links) {
		t.Fatalf("migration changed links/default: %+v, %v", gotLinks, err)
	}
	gotTask, err := store.GetTaskExecutionTargetContext(ctx, task.ID)
	if err != nil || !reflect.DeepEqual(gotTask, taskBefore) {
		t.Fatalf("migration changed Task: %+v, %v", gotTask, err)
	}
}

func TestExportLegacyWorkflowAllocatesNormalizedCollisionsInIDOrder(t *testing.T) {
	ctx, store, _, cfg := newTestStoreWithConfigContext(t)
	var ids []runtimeids.WorkflowID
	for _, name := range []string{"Same title", "SAME TITLE", "same-title"} {
		record, err := store.CreateWorkflow(ctx, CreateWorkflowRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, record.ID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	if err := store.ExportLegacyWorkflowFiles(ctx, cfg.PersistenceRoot); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"same-title.kwf", "same-title-2.kwf", "same-title-3.kwf"} {
		raw, err := os.ReadFile(filepath.Join(cfg.PersistenceRoot, "workflows", name))
		if err != nil {
			t.Fatal(err)
		}
		doc, err := workflowfile.Decode(raw)
		if err != nil || doc.ID != ids[i] {
			t.Fatalf("%s = %+v, %v; want Workflow %s", name, doc, err, ids[i])
		}
	}
}

func TestExportLegacyWorkflowUsesUUIDForUnusableNames(t *testing.T) {
	ctx, store, _, cfg := newTestStoreWithConfigContext(t)
	for _, name := range []string{"???", "CON", strings.Repeat("界", workflow.MaxDisplayNameChars)} {
		record, err := store.CreateWorkflow(ctx, CreateWorkflowRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.ExportLegacyWorkflowFiles(ctx, cfg.PersistenceRoot); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(cfg.PersistenceRoot, "workflows", record.ID.String()+".kwf"))
		if err != nil {
			t.Fatal(err)
		}
		doc, err := workflowfile.Decode(raw)
		if err != nil || doc.ID != record.ID || doc.Name != name {
			t.Fatalf("UUID filename for %q = %+v, %v", name, doc, err)
		}
	}
}

func TestExportLegacyWorkflowNumbersCollidingNamesAtFilenameLimit(t *testing.T) {
	ctx, store, _, cfg := newTestStoreWithConfigContext(t)
	stem := strings.Repeat("界", 82) + "é"
	name := stem + "界"
	for range 2 {
		if _, err := store.CreateWorkflow(ctx, CreateWorkflowRequest{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.ExportLegacyWorkflowFiles(ctx, cfg.PersistenceRoot); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{name + ".kwf", stem + "-2.kwf"} {
		raw, err := os.ReadFile(filepath.Join(cfg.PersistenceRoot, "workflows", file))
		if err != nil {
			t.Fatal(err)
		}
		doc, err := workflowfile.Decode(raw)
		if err != nil || doc.Name != name {
			t.Fatalf("exported Workflow name = %+v, %v", doc, err)
		}
	}
}

func TestExportLegacyWorkflowReusesFileAfterSourceWriteFailure(t *testing.T) {
	ctx, store, _, cfg := newTestStoreWithConfigContext(t)
	record, err := store.CreateWorkflow(ctx, CreateWorkflowRequest{Name: "Retry"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `CREATE TRIGGER fail_export_source BEFORE INSERT ON workflow_sources
		BEGIN SELECT RAISE(FAIL, 'synthetic source write failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := store.ExportLegacyWorkflowFiles(ctx, cfg.PersistenceRoot); err == nil {
		t.Fatal("export succeeded without recording the source")
	}
	path := filepath.Join(cfg.PersistenceRoot, "workflows", "retry.kwf")
	original, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `DROP TRIGGER fail_export_source`); err != nil {
		t.Fatal(err)
	}
	if err := store.ExportLegacyWorkflowFiles(ctx, cfg.PersistenceRoot); err != nil {
		t.Fatal(err)
	}
	now, err := os.Stat(path)
	if err != nil || !os.SameFile(original, now) {
		t.Fatalf("existing identical file was not reused: %v", err)
	}
	path, err = config.ResolveExistingAncestorRealPath(path)
	if err != nil {
		t.Fatal(err)
	}
	source, err := store.metadata.ResolveWorkflowSource(ctx, record.ID, path, nil)
	if err != nil || source.Location.Path != path || len(source.AppliedHash) != sha256.Size {
		t.Fatalf("recovered source = %+v, %v", source, err)
	}
}

func TestExportLegacyWorkflowStopsAtConflictingDestination(t *testing.T) {
	ctx, store, _, cfg := newTestStoreWithConfigContext(t)
	record, err := store.CreateWorkflow(ctx, CreateWorkflowRequest{Name: "Conflict"})
	if err != nil {
		t.Fatal(err)
	}
	dir, err := config.ResolveExistingAncestorRealPath(filepath.Join(cfg.PersistenceRoot, "workflows"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "conflict.kwf")
	const existing = "synthetic user file"
	if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	err = store.ExportLegacyWorkflowFiles(ctx, cfg.PersistenceRoot)
	var conflict *os.PathError
	if !errors.Is(err, os.ErrExist) || !errors.As(err, &conflict) || conflict.Path != path {
		t.Fatalf("migration error = %v; want the conflict at %q", err, path)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != existing {
		t.Fatalf("existing file = %q, %v", raw, err)
	}
	if _, err := store.queries.GetWorkflowSource(ctx, record.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("conflicting destination recorded a source: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "conflict-2.kwf")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("different file triggered a numeric suffix: %v", err)
	}
}

func TestExportLegacyWorkflowCompletesAcrossPages(t *testing.T) {
	ctx, store, _, cfg := newTestStoreWithConfigContext(t)
	const count = 70
	expected := make(map[string]runtimeids.WorkflowID, count)
	for i := range count {
		name := fmt.Sprintf("workflow-%d", i)
		record, err := store.CreateWorkflow(ctx, CreateWorkflowRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		expected[name+".kwf"] = record.ID
	}
	if err := store.ExportLegacyWorkflowFiles(ctx, cfg.PersistenceRoot); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.PersistenceRoot, "workflows")
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != count {
		t.Fatalf("migration wrote %d files, %v; want %d", len(entries), err, count)
	}
	for _, entry := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		doc, err := workflowfile.Decode(raw)
		if err != nil || doc.ID != expected[entry.Name()] {
			t.Fatalf("Workflow at %s = %+v, %v; want %s", entry.Name(), doc, err, expected[entry.Name()])
		}
	}
}
