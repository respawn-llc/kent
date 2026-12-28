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
	t.Run("parent spelling", func(t *testing.T) {
		testCreateAtMissingWorkflowSource(t, filepath.Join("Nested", "shared.kwf"), filepath.Join("nested", "shared.kwf"), false)
	})
	t.Run("filename spelling", func(t *testing.T) {
		testCreateAtMissingWorkflowSource(t, "shared.kwf", "Shared.kwf", false)
	})
	t.Run("workspace root spelling", func(t *testing.T) {
		testCreateAtMissingWorkflowSource(t, "shared.kwf", "shared.kwf", true)
	})
	t.Run("distinct parents", func(t *testing.T) {
		testCreateAtMissingWorkflowSource(t, filepath.Join("one", "shared.kwf"), filepath.Join("two", "shared.kwf"), false)
	})
	t.Run("distinct filenames", func(t *testing.T) {
		testCreateAtMissingWorkflowSource(t, "shared.kwf", "other.kwf", false)
	})
	t.Run("unicode normalization", func(t *testing.T) {
		testCreateAtMissingWorkflowSource(t, "caf\u00e9.kwf", "cafe\u0301.kwf", false)
	})
}

func testCreateAtMissingWorkflowSource(t *testing.T, source, destination string, alternateRoot bool) {
	t.Helper()
	ctx, s, project, m := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	settings := chatcontext.NewFixedRootWorkspaceResolver(m, "", config.LoadOptions{}, config.Load)
	destinationRoot := project.CanonicalRoot
	if alternateRoot {
		root := filepath.Join(destinationRoot, "Workspace")
		if err := os.Mkdir(root, 0700); err != nil {
			t.Fatal(err)
		}
		binding, err := m.CreateProjectForWorkspaceWithKey(ctx, root, "Another", "ANOTHER")
		if err != nil {
			t.Fatal(err)
		}
		project = binding
		destinationRoot = filepath.Join(destinationRoot, "WORKSPACE")
	}
	path := filepath.Join(project.CanonicalRoot, source)
	alternate := filepath.Join(destinationRoot, destination)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	data := fmt.Appendf(nil, "schema_version: 1\nrevision: 1\nid: %s\nname: Shared\nnodes: {start: {kind: start}}\n", runtimeids.NewWorkflowID())
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(alternate)
	distinct := errors.Is(err, fs.ErrNotExist)
	if err != nil && !distinct {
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
	if distinct {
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
