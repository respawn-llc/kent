package serverapi

import "errors"

var ErrWorkflowTaskNotFound = errors.New("workflow task not found")
var ErrWorkflowTaskShortIDAmbiguous = errors.New("workflow task Short ID is ambiguous")

var ErrWorkflowNotFound = errors.New("workflow not found")
