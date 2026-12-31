package workflowsvc

import (
	"os"
	"path/filepath"
	"testing"

	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
)

func TestWorkflowFileSourceStatusChecksSchemaBeforeTrailingDocument(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.kwf")
	if err := os.WriteFile(path, []byte("schema_version: 99\n---\n{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var s Service
	status, err := s.WorkflowFileSourceStatus(t.Context(), isolatedTarget(&pb.FileSelection{Path: path}))
	if err != nil || status.GetOutcome() != pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_UNSUPPORTED {
		t.Fatalf("source status = %v, %v; want unsupported schema", status, err)
	}
}
