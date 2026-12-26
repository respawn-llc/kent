package workflowsvc

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"core/server/chatcontext"
	"core/server/workflow"
	"core/shared/config"
	"core/shared/runtimeids"
)

func TestRecentWorkflowFilesRememberSuccessfulOpensAndCreates(t *testing.T) {
	ctx, s, b, m := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	settings := chatcontext.NewFixedRootWorkspaceResolver(m, "", config.LoadOptions{}, config.Load)
	a, bPath := filepath.Join(b.CanonicalRoot, "a.kwf"), filepath.Join(b.CanonicalRoot, "b.kwf")
	for _, path := range []string{a, bPath} {
		if r, err := s.CreateWorkflowFile(ctx, WorkflowFileCreateRequest{Path: path, Name: filepath.Base(path)}, settings); err != nil || r.Outcome != FileSaved {
			t.Fatalf("Create: %+v %v", r, err)
		}
	}
	first, err := s.ListRecentWorkflowFiles(ctx, 0, 1)
	if err != nil || len(first.Entries) != 1 || first.Entries[0].Path != bPath ||
		first.NextOffset == nil || *first.NextOffset != 1 {
		t.Fatalf("recent page: %+v %v", first, err)
	}
	if _, err := s.WorkflowFileSourceStatus(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	first, err = s.ListRecentWorkflowFiles(ctx, 0, 1)
	if err != nil || len(first.Entries) != 1 || first.Entries[0].Path != bPath {
		t.Fatalf("recent page after passive check: %+v %v", first, err)
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	if r, err := s.OpenWorkflowFile(ctx, a, nil, settings); err != nil || r.Document != nil {
		t.Fatalf("missing Open: %+v %v", r, err)
	}
	first, err = s.ListRecentWorkflowFiles(ctx, 0, 1)
	if err != nil || len(first.Entries) != 1 || first.Entries[0].Path != bPath {
		t.Fatalf("recent page after failed Open: %+v %v", first, err)
	}
	repair := fmt.Appendf(nil, "schema_version: 1\nrevision: 1\nid: %s\nname: %s\nnodes: {}\n", runtimeids.NewWorkflowID(), filepath.Base(a))
	if err := os.WriteFile(a, repair, 0600); err != nil {
		t.Fatal(err)
	}
	if r, err := s.OpenWorkflowFile(ctx, a, nil, settings); err != nil || r.Document == nil ||
		!r.ValidationResults[workflow.ValidationContextDraft].HasErrors() {
		t.Fatalf("Open for repair: %+v %v", r, err)
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	page, err := s.ListRecentWorkflowFiles(ctx, 0, 2)
	if err != nil || len(page.Entries) != 2 || page.Entries[0].Path != a || page.Entries[1].Path != bPath ||
		page.Entries[0].Name == nil || *page.Entries[0].Name != filepath.Base(a) || page.NextOffset != nil {
		t.Fatalf("remembered recent page: %+v %v", page, err)
	}
	if err := s.RemoveRecentWorkflowFile(ctx, bPath); err != nil {
		t.Fatal(err)
	}
	page, err = s.ListRecentWorkflowFiles(ctx, 0, 2)
	if err != nil || len(page.Entries) != 1 || page.Entries[0].Path != a {
		t.Fatalf("recent page after removal: %+v %v", page, err)
	}
	if _, err := os.Stat(bPath); err != nil {
		t.Fatal(err)
	}
}
