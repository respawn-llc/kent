package workflowsvc

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"core/server/chatcontext"
	"core/shared/config"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
)

func TestCreateWorkflowFileRespectsMissingSourceReservation(t *testing.T) {
	ctx, s, project, m := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	settings := chatcontext.NewFixedRootWorkspaceResolver(m, "", config.LoadOptions{}, config.Load)
	path := filepath.Join(project.CanonicalRoot, "shared.kwf")
	alternate := filepath.Join(project.CanonicalRoot, "Shared.kwf")
	data := fmt.Appendf(nil, "schema_version: 1\nrevision: 1\nid: %s\nname: Shared\nnodes: {start: {kind: start}}\n", runtimeids.NewWorkflowID())
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(alternate)
	caseSensitive := errors.Is(err, fs.ErrNotExist)
	if err != nil && !caseSensitive {
		t.Fatal(err)
	}
	attached, err := s.AttachWorkflowFile(ctx, &pb.FileAttachRequest{
		ProjectId: project.ProjectID, Selection: &pb.FileSelection{Path: path},
	}, settings)
	if err != nil || attached.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_APPLIED {
		t.Fatalf("Attach: %+v, %v", attached, err)
	}
	if err := os.Rename(path, filepath.Join(project.CanonicalRoot, "moved.kwf")); err != nil {
		t.Fatal(err)
	}
	created, err := s.CreateWorkflowFile(ctx, &pb.FileCreateRequest{
		Destination: &pb.FileSelection{Path: alternate}, Name: "Another",
	}, settings)
	if caseSensitive {
		if err != nil || created.GetOutcome() != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SAVED {
			t.Fatalf("Create at distinct path: %+v, %v", created, err)
		}
		return
	}
	if err != nil || created.GetOutcome() != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SOURCE_ERROR ||
		created.GetSource().GetOutcome() != pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_IDENTITY_CONFLICT {
		t.Fatalf("Create at reserved path: %+v, %v", created, err)
	}
	if _, err := os.Stat(alternate); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Create modified the reserved path: %v", err)
	}
}
