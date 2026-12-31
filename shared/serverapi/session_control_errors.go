package serverapi

import (
	"errors"
	"fmt"

	"core/shared/runtimeids"
)

var ErrRuntimeUnavailable = errors.New("session runtime is unavailable")

var ErrRuntimeNoActiveRun = errors.New("session runtime has no active live run")

var ErrRuntimeWatchPromptsExcluded = errors.New("all pending prompts are excluded from observation")

var ErrRuntimeNoFinalAnswer = errors.New("session runtime live run completed without a final answer")

var ErrSessionRunStarting = errors.New("session runtime is being recreated; try again once it is ready")

type WorkflowSteerResumeRequired struct{ TaskID runtimeids.TaskID }

func (e *WorkflowSteerResumeRequired) Error() string {
	return fmt.Sprintf("Workflow Task %s requires Resume before steering", e.TaskID)
}

var ErrWorkflowSteerScopeClosed = errors.New("the selected Workflow execution closed before steering; submit again")
