package serverapi

import "errors"

var ErrWorkflowTaskNotFound = errors.New("workflow task not found")
var ErrWorkflowTaskApprovalReadFailed = errors.New("workflow task approval read failed")

type WorkflowTaskApprovalReadError struct {
	cause error
}

func NewWorkflowTaskApprovalReadError(cause error) *WorkflowTaskApprovalReadError {
	return &WorkflowTaskApprovalReadError{cause: cause}
}

func (e *WorkflowTaskApprovalReadError) Error() string {
	return ErrWorkflowTaskApprovalReadFailed.Error()
}

func (e *WorkflowTaskApprovalReadError) Unwrap() error {
	return e.cause
}

func (e *WorkflowTaskApprovalReadError) Is(target error) bool {
	return target == ErrWorkflowTaskApprovalReadFailed
}

var ErrWorkflowNotFound = errors.New("workflow not found")
