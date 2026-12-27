package workflowsvc

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"core/server/chatcontext"
	"core/shared/config"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
)

func TestRecentWorkflowFilesRememberSuccessfulOpensAndCreates(t *testing.T) {
	ctx, s, b, m := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	settings := chatcontext.NewFixedRootWorkspaceResolver(m, "", config.LoadOptions{}, config.Load)
	a, bPath := filepath.Join(b.CanonicalRoot, "a.kwf"), filepath.Join(b.CanonicalRoot, "b.kwf")
	for _, path := range []string{a, bPath} {
		if r, err := s.CreateWorkflowFile(ctx, &pb.FileCreateRequest{Destination: &pb.FileSelection{Path: path}, Name: filepath.Base(path)}, settings); err != nil || r.Outcome != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SAVED {
			t.Fatalf("Create: %+v %v", r, err)
		}
	}
	firstPage := &pb.FilePageRequest{Limit: 1}
	first, err := s.ListRecentWorkflowFiles(ctx, firstPage)
	if err != nil || len(first.Entries) != 1 || first.Entries[0].GetPath() != bPath ||
		first.NextOffset == nil || *first.NextOffset != 1 {
		t.Fatalf("recent page: %+v %v", first, err)
	}
	selection := &pb.FileSelection{Path: a}
	if _, err := s.WorkflowFileSourceStatus(ctx, selection); err != nil {
		t.Fatal(err)
	}
	first, err = s.ListRecentWorkflowFiles(ctx, firstPage)
	if err != nil || len(first.Entries) != 1 || first.Entries[0].GetPath() != bPath {
		t.Fatalf("recent page after passive check: %+v %v", first, err)
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	open := &pb.FileOpenRequest{Target: &pb.FileOpenRequest_Isolated{Isolated: selection}}
	if r, err := s.OpenWorkflowFile(ctx, open, settings); err != nil || r.Edit != nil {
		t.Fatalf("missing Open: %+v %v", r, err)
	}
	first, err = s.ListRecentWorkflowFiles(ctx, firstPage)
	if err != nil || len(first.Entries) != 1 || first.Entries[0].GetPath() != bPath {
		t.Fatalf("recent page after failed Open: %+v %v", first, err)
	}
	repair := fmt.Appendf(nil, "schema_version: 1\nrevision: 1\nid: %s\nname: %s\nnodes: {}\n", runtimeids.NewWorkflowID(), filepath.Base(a))
	if err := os.WriteFile(a, repair, 0600); err != nil {
		t.Fatal(err)
	}
	r, err := s.OpenWorkflowFile(ctx, open, settings)
	if err != nil || r.Edit == nil || !slices.ContainsFunc(r.ValidationResults, func(validation *pb.ModeValidationResult) bool {
		return validation.Mode == pb.ValidationMode_WORKFLOW_VALIDATION_MODE_DRAFT && len(validation.Result.Errors) > 0
	}) {
		t.Fatalf("Open for repair: %+v %v", r, err)
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	twoEntries := &pb.FilePageRequest{Limit: 2}
	page, err := s.ListRecentWorkflowFiles(ctx, twoEntries)
	if err != nil || len(page.Entries) != 2 || page.Entries[0].GetPath() != a || page.Entries[1].GetPath() != bPath ||
		page.Entries[0].Name == nil || *page.Entries[0].Name != filepath.Base(a) || page.NextOffset != nil {
		t.Fatalf("remembered recent page: %+v %v", page, err)
	}
	if err := s.RemoveRecentWorkflowFile(ctx, bPath); err != nil {
		t.Fatal(err)
	}
	page, err = s.ListRecentWorkflowFiles(ctx, twoEntries)
	if err != nil || len(page.Entries) != 1 || page.Entries[0].GetPath() != a {
		t.Fatalf("recent page after removal: %+v %v", page, err)
	}
	if _, err := os.Stat(bPath); err != nil {
		t.Fatal(err)
	}
}
