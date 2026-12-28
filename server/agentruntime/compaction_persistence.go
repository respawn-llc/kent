package runtime

import (
	"core/server/sessionstore"
)

func (e *Engine) replaceCompactedHistory(stepID, engine string, mode compactionMode, history compactionOutput) (session.CommitReceipt, error) {
	e.outputMutationMu.Lock()
	defer e.outputMutationMu.Unlock()
	return e.replaceCompactedHistoryLocked(stepID, engine, mode, history)
}

func (e *Engine) replaceCompactedHistoryLocked(stepID, engine string, mode compactionMode, history compactionOutput) (session.CommitReceipt, error) {
	provenance, err := exactSteeringProvenance(stepID)
	if err != nil {
		return session.CommitReceipt{}, err
	}
	return e.applySteering(provenance, steerHistoryReplacementIntent(engine, mode, e.compaction.Count()+1, e.LastCommittedAssistantFinalAnswer(), history))
}
