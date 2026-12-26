package workflowsvc

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"core/server/chatcontext"
	"core/server/workflowstore"
	"core/shared/config"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
)

func TestAttachWorkflowFileSharesAppliedDefinitionAcrossProjects(t *testing.T) {
	ctx, s, first, m := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	second, err := m.CreateProjectForWorkspaceWithKey(ctx, t.TempDir(), "Other", "")
	if err != nil {
		t.Fatal(err)
	}
	settings := chatcontext.NewFixedRootWorkspaceResolver(m, "", config.LoadOptions{}, config.Load)
	id := runtimeids.NewWorkflowID()
	path := filepath.Join(first.CanonicalRoot, "shared.kwf")
	write := func(revision int, name string) {
		t.Helper()
		if err := os.WriteFile(path, fmt.Appendf(nil, "schema_version: 1\nrevision: %d\nid: %s\nname: %s\nnodes: {start: {kind: start}}\n",
			revision, id, name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(1, "Initial")
	selection := &pb.FileSelection{Path: "shared.kwf", WorkspaceId: &first.WorkspaceID}
	projectID, selectedPath, workspace := WorkflowFileAttachInput(&pb.FileAttachRequest{ProjectId: first.ProjectID, Selection: selection})
	initial, err := s.AttachWorkflowFile(ctx, projectID, selectedPath, workspace, settings)
	if err != nil || initial.Outcome != workflowstore.FileApplied || initial.Link == nil || !initial.Link.IsDefault {
		t.Fatalf("first Attach: %+v %v", initial, err)
	}
	other := createWorkflowServiceValidWorkflow(t, ctx, s)
	linkDefaultWorkflowServiceProject(t, ctx, s, second.ProjectID, other)
	write(2, "External")
	attached, err := s.AttachWorkflowFile(ctx, second.ProjectID, path, &second.WorkspaceID, settings)
	if err != nil || attached.Outcome != workflowstore.FileAttached || attached.Link == nil || attached.Link.IsDefault ||
		attached.Link.WorkflowID != id || attached.Source == nil || attached.Source.Outcome != workflowstore.FileSourceAvailable {
		t.Fatalf("subsequent Attach: %+v %v", attached, err)
	}
	record, err := s.store.ListWorkflowProjectLinks(ctx, id)
	if err != nil || len(record) != 2 {
		t.Fatalf("shared Workflow links: %+v %v", record, err)
	}
	graph, applied, err := s.store.GetDefinition(ctx, id)
	if err != nil || graph.DisplayName != "Initial" || applied.Version != 1 {
		t.Fatalf("applied definition: %+v %v", applied, err)
	}
	moved := filepath.Join(first.CanonicalRoot, "moved.kwf")
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	selection.Path = "moved.kwf"
	locatedID, selectedPath, workspace, err := WorkflowFileLocateInput(&pb.FileLocateRequest{WorkflowId: id.String(), Selection: selection})
	if err != nil {
		t.Fatal(err)
	}
	status, err := s.LocateWorkflowFile(ctx, locatedID, selectedPath, workspace)
	if err != nil || status.Path != moved || status.Outcome != workflowstore.FileSourceAvailable || status.AppliedRevision == nil || *status.AppliedRevision != 1 {
		t.Fatalf("Locate: %+v %v", status, err)
	}
	status, err = s.WorkflowFileSourceStatus(ctx, moved, &second.WorkspaceID)
	if err != nil || status.Outcome != workflowstore.FileSourceAvailable {
		t.Fatalf("Project 2 source: %+v %v", status, err)
	}
	record, err = s.store.ListWorkflowProjectLinks(ctx, id)
	if err != nil || len(record) != 2 {
		t.Fatalf("same links after Locate: %+v %v", record, err)
	}
	projectID, offset, limit := ProjectWorkflowFilesInput(&pb.ProjectFilesRequest{ProjectId: first.ProjectID, Page: &pb.FilePageRequest{Limit: 1}})
	page, err := s.ListProjectWorkflowFiles(ctx, projectID, offset, limit)
	if err != nil {
		t.Fatal(err)
	}
	projected, err := ProjectWorkflowFilesResponse(projectID, page)
	if err != nil || len(projected.Entries) != 1 || projected.Entries[0].GetPath() != moved ||
		projected.Entries[0].GetLink().GetId() != initial.Link.ID {
		t.Fatalf("remembered Project source: %+v, %v", projected, err)
	}
}
