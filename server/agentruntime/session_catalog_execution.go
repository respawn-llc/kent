package runtime

import "core/shared/textutil"

// SessionCatalogExecutionState projects actual execution and its outcome.
// Actionable prompts are owned separately and are not part of this fact.
type SessionCatalogExecutionState uint8

const (
	SessionCatalogExecutionWorking SessionCatalogExecutionState = iota + 1
	SessionCatalogExecutionError
	SessionCatalogExecutionStopped
	SessionCatalogExecutionIdle
)

// SessionCatalogExecutionChange updates either or both of the independent
// execution and compaction facts. A nil field leaves that fact unchanged.
type SessionCatalogExecutionChange struct {
	State      *SessionCatalogExecutionState
	Compacting *bool
}

// SetSessionCatalogExecutionObserver registers the process-local projection
// sink before work starts. The observer must not perform I/O or call back
// into the Engine. Registration itself does not publish an execution fact.
func (e *Engine) SetSessionCatalogExecutionObserver(observer func(SessionCatalogExecutionChange)) {
	e.ensureOrchestrationCollaborators()
	c := e.liveRun
	c.mu.Lock()
	defer c.mu.Unlock()
	c.catalogObserver = observer
}

func (c *liveRunCoordinator) publishCatalogExecutionLocked(change SessionCatalogExecutionChange) {
	if c.catalogObserver != nil {
		c.catalogObserver(change)
	}
}

func catalogExecutionOutcome(status RunStatus) SessionCatalogExecutionState {
	switch status {
	case RunStatusCompleted:
		return SessionCatalogExecutionIdle
	case RunStatusFailed:
		return SessionCatalogExecutionError
	case RunStatusInterrupted:
		return SessionCatalogExecutionStopped
	default:
		panic("catalog execution outcome must be terminal")
	}
}

type catalogCompactionPurpose uint8

const (
	catalogCompactionPhase catalogCompactionPurpose = iota + 1
	catalogCompactionExecution
)

// catalogCompactionStep belongs to the exclusive Step executing a qualifying
// compaction. The compactor marks actual execution, and the Step owner publishes
// the terminal outcome after finalizing the Step.
type catalogCompactionStep struct {
	started bool
}

func (c *liveRunCoordinator) markStandaloneCatalogCompactionLocked(execution *catalogCompactionStep) bool {
	if execution == nil || c.current != nil {
		return false
	}
	execution.started = true
	return true
}

// A preparation failure after selection belongs to the standalone Step's
// outcome even when the compaction phase itself could not start.
func (e *Engine) recordCatalogCompactionPreparationFailure(execution *catalogCompactionStep) {
	c := e.liveRun
	c.mu.Lock()
	defer c.mu.Unlock()
	c.markStandaloneCatalogCompactionLocked(execution)
}

// beginCatalogCompaction starts the visible phase only after selection and
// no-op guards pass. Even a requested compaction is a phase of a retained
// live group if one is already executing.
func (e *Engine) beginCatalogCompaction(execution *catalogCompactionStep) func() {
	e.ensureOrchestrationCollaborators()
	c := e.liveRun
	c.mu.Lock()
	start := SessionCatalogExecutionChange{Compacting: textutil.Value(true)}
	if c.markStandaloneCatalogCompactionLocked(execution) {
		start.State = textutil.Value(SessionCatalogExecutionWorking)
	}
	c.publishCatalogExecutionLocked(start)
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.publishCatalogExecutionLocked(SessionCatalogExecutionChange{Compacting: textutil.Value(false)})
	}
}

func (e *Engine) finishCatalogCompactionStep(execution *catalogCompactionStep, err error) {
	if execution == nil || !execution.started {
		return
	}
	c := e.liveRun
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publishCatalogExecutionLocked(SessionCatalogExecutionChange{
		State: textutil.Value(catalogExecutionOutcome(statusFromRunError(err))),
	})
}
