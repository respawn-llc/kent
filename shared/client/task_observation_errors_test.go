package client

import (
	"errors"
	"testing"

	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/serverapi"
)

func TestTaskObservationApprovalReadFailureReconstructsStableError(t *testing.T) {
	err := taskObservationGeneratedError(&taskpb.ObserveError{
		Code: "approval_read_failed",
		Detail: &taskpb.ObserveError_ApprovalReadFailed{
			ApprovalReadFailed: &taskpb.ApprovalReadFailedDetails{},
		},
	})
	if !errors.Is(err, serverapi.ErrWorkflowTaskApprovalReadFailed) {
		t.Fatalf("decoded observation error = %v; want stable Approval read classification", err)
	}
}
