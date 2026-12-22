package serverapi

import "errors"

var ErrWorkflowTaskNotFound = errors.New("workflow task not found")
var ErrWorkflowTaskApprovalReadFailed = errors.New("workflow task approval read failed")

var ErrWorkflowNotFound = errors.New("workflow not found")
