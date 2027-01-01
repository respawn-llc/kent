package workflowexecution

import (
	"core/shared/runtimeids"
)

type InterruptSelector struct {
	TaskID    runtimeids.TaskID
	SessionID *runtimeids.SessionID
}
