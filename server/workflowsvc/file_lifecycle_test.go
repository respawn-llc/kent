package workflowsvc

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"core/server/chatcontext"
	"core/shared/config"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
)

func isolatedTarget(selection *pb.FileSelection) *pb.FileTarget {
	return &pb.FileTarget{Target: &pb.FileTarget_Isolated{Isolated: selection}}
}

func TestLocateWorkflowFileAcrossWorkspaceRootSpellings(t *testing.T) {
	ctx, s, first, m := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	settings := chatcontext.NewFixedRootWorkspaceResolver(m, "", config.LoadOptions{}, config.Load)
	root := filepath.Join(first.CanonicalRoot, "workspace")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	project, err := m.CreateProjectForWorkspaceWithKey(ctx, root, "Nested", "NESTED")
	if err != nil {
		t.Fatal(err)
	}
	created, err := s.CreateWorkflowFile(ctx, &pb.FileCreateRequest{
		ProjectId: &project.ProjectID, Name: "Shared",
		Destination: &pb.FileSelection{Path: filepath.Join(root, "shared.kwf")},
	}, settings)
	if err != nil || created.GetApply().GetLink() == nil {
		t.Fatal(created, err)
	}
	dest := filepath.Join(first.CanonicalRoot, "Workspace", "shared.kwf")
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		t.Fatal(err)
	}
	originalDir, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	selectedDir, err := os.Stat(filepath.Dir(dest))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(created.Saved.Path, dest); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LocateWorkflowFile(ctx, &pb.FileLocateRequest{
		WorkflowId: created.Saved.Draft.WorkflowId, Selection: &pb.FileSelection{Path: dest},
	}); err != nil {
		t.Fatal(err)
	}
	target := &pb.FileTarget{Target: &pb.FileTarget_Project{Project: &pb.FileTarget_ProjectTarget{LinkId: created.Apply.Link.Id}}}
	if os.SameFile(originalDir, selectedDir) {
		rebound := filepath.Join(first.CanonicalRoot, "rebound")
		if err := os.Rename(root, rebound); err != nil {
			t.Fatal(err)
		}
		if _, err := m.RebindWorkspace(ctx, root, rebound); err != nil {
			t.Fatal(err)
		}
		dest = filepath.Join(rebound, "shared.kwf")
	}
	opened, err := s.OpenWorkflowFile(ctx, target, settings)
	if err != nil || opened.GetSource().GetPath() != dest || opened.GetSource().GetAppliedRevision() != 1 || opened.GetEdit() == nil {
		t.Fatalf("linked Open: %+v %v", opened.GetSource(), err)
	}
}

func TestAttachWorkflowFileSharesAppliedDefinitionAcrossProjects(t *testing.T) {
	ctx, s, first, m := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	second, err := m.CreateProjectForWorkspaceWithKey(ctx, t.TempDir(), "Other", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AttachWorkspaceToProject(ctx, second.ProjectID, first.CanonicalRoot); err != nil {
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
	initial, err := s.AttachWorkflowFile(ctx, &pb.FileAttachRequest{ProjectId: first.ProjectID, Selection: &pb.FileSelection{Path: path}}, settings)
	if err != nil || initial.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_APPLIED || !initial.GetApply().GetLink().GetDefault() {
		t.Fatalf("first Attach: %+v %v", initial, err)
	}
	source, err := m.ResolveWorkflowSource(ctx, id, path, nil)
	if err != nil || source.Location.WorkspaceID == nil || *source.Location.WorkspaceID != first.WorkspaceID {
		t.Fatalf("shared root source anchor: %+v %v", source, err)
	}
	openProject := &pb.FileTarget_Project{Project: &pb.FileTarget_ProjectTarget{LinkId: initial.GetApply().GetLink().GetId(), WorkspaceId: &first.WorkspaceID}}
	opened, err := s.OpenWorkflowFile(ctx, &pb.FileTarget{Target: openProject}, settings)
	if err != nil || opened.GetEdit().GetDraft().GetWorkflowId() != id.String() || opened.GetValidationRoot() != first.CanonicalRoot {
		t.Fatalf("Project Open: %+v %v", opened, err)
	}
	openProject.Project.WorkspaceId = &second.WorkspaceID
	if _, err := s.OpenWorkflowFile(ctx, &pb.FileTarget{Target: openProject}, settings); err == nil {
		t.Fatal("Project Open accepted a Workspace from another Project")
	}
	other := createWorkflowServiceValidWorkflow(t, ctx, s)
	linkDefaultWorkflowServiceProject(t, ctx, s, second.ProjectID, other)
	write(2, "External")
	alternate := filepath.Join(first.CanonicalRoot, "Shared.kwf")
	if _, err := os.Stat(alternate); os.IsNotExist(err) {
		if err := os.Link(path, alternate); err != nil {
			t.Fatal(err)
		}
	}
	attached, err := s.AttachWorkflowFile(ctx, &pb.FileAttachRequest{ProjectId: second.ProjectID, Selection: &pb.FileSelection{Path: alternate, WorkspaceId: &second.WorkspaceID}}, settings)
	link := attached.GetApply().GetLink()
	if err != nil || attached.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_ATTACHED || link.GetDefault() ||
		link.GetWorkflowId() != id.String() || attached.GetSource().GetOutcome() != pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_AVAILABLE {
		t.Fatalf("subsequent Attach: %+v %v", attached, err)
	}
	source, err = m.ResolveWorkflowSource(ctx, id, path, nil)
	if err != nil || source.Location.WorkspaceID == nil || *source.Location.WorkspaceID != first.WorkspaceID || source.Location.Path != "shared.kwf" {
		t.Fatalf("equivalent Attach source anchor: %+v %v", source, err)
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
	status, err := s.LocateWorkflowFile(ctx, &pb.FileLocateRequest{WorkflowId: id.String(), Selection: selection})
	if err != nil || status.Path != moved || status.Outcome != pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_AVAILABLE || status.GetAppliedRevision() != 1 {
		t.Fatalf("Locate: %+v %v", status, err)
	}
	renamed := filepath.Join(first.CanonicalRoot, "Moved.kwf")
	if err := os.Rename(moved, renamed); err != nil {
		t.Fatal(err)
	}
	moved = renamed
	selection.Path = filepath.Base(moved)
	if _, err := s.LocateWorkflowFile(ctx, &pb.FileLocateRequest{WorkflowId: id.String(), Selection: selection}); err != nil {
		t.Fatal(err)
	}
	status, err = s.WorkflowFileSourceStatus(ctx, &pb.FileTarget{Target: &pb.FileTarget_Project{Project: &pb.FileTarget_ProjectTarget{LinkId: link.Id, WorkspaceId: &second.WorkspaceID}}})
	if err != nil || status.Path != moved || status.Outcome != pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_AVAILABLE || status.GetAppliedRevision() != 1 {
		t.Fatalf("Project 2 source: %+v %v", status, err)
	}
	record, err = s.store.ListWorkflowProjectLinks(ctx, id)
	if err != nil || len(record) != 2 {
		t.Fatalf("same links after Locate: %+v %v", record, err)
	}
	projected, err := s.ListProjectWorkflowFiles(ctx, &pb.ListRequest{ProjectId: &first.ProjectID, Limit: new(int32(1))})
	if err != nil || len(projected.Entries) != 1 || projected.Entries[0].GetSourcePath() != moved ||
		projected.Entries[0].LinkId != initial.Apply.Link.Id ||
		projected.Entries[0].Workflow.Description != applied.Description || projected.Entries[0].Workflow.Version != applied.Version {
		t.Fatalf("remembered Project source: %+v, %v", projected, err)
	}
	replacement := filepath.Join(first.CanonicalRoot, "other.kwf")
	if err := os.WriteFile(replacement, fmt.Appendf(nil, "schema_version: 1\nrevision: 1\nid: %s\nname: Other\nnodes: {start: {kind: start}}\n", runtimeids.NewWorkflowID()), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(moved, path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(replacement, moved); err != nil {
		t.Skip(err)
	}
	openProject.Project.WorkspaceId = &first.WorkspaceID
	target := &pb.FileTarget{Target: openProject}
	if status, err := s.WorkflowFileSourceStatus(ctx, target); err != nil || status.GetConflict() != pb.FileSourceStatus_CONFLICT_CHANGED_UUID {
		t.Fatal(status, err)
	}
	if applied, err := s.ApplyWorkflowFile(ctx, &pb.FileApplyRequest{Selection: target}, settings); err != nil || applied.GetSource().GetConflict() != pb.FileSourceStatus_CONFLICT_CHANGED_UUID {
		t.Fatal(applied, err)
	}
	if standalone, err := s.WorkflowFileSourceStatus(ctx, isolatedTarget(selection)); err != nil || standalone.GetOutcome() != pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_UNAPPLIED {
		t.Fatal(standalone, err)
	}
}
