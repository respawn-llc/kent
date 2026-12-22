package transport

import (
	"errors"
	"testing"

	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/serverapi"
)

func TestBinaryTaskObservationFailureUsesApprovalReadDetail(t *testing.T) {
	failure := binaryTaskObservationFailure(
		&taskpb.ObserveRequest{TaskId: "task-1"},
		errors.Join(serverapi.ErrWorkflowTaskApprovalReadFailed, errors.New("sqlite I/O details")),
	)
	if _, ok := failure.(*taskpb.ApprovalReadFailedDetails); !ok {
		t.Fatalf("approval read failure detail = %T; want typed ApprovalReadFailedDetails", failure)
	}
}
