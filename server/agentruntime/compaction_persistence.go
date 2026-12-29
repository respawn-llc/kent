package runtime

import "core/server/sessionstore"

func (e *Engine) replaceCompactedHistory(stepID, engine string, mode compactionMode, history compactionOutput) (session.CommitReceipt, error) {
	intent := steerHistoryReplacementIntent(engine, mode, e.compaction.Count()+1, e.LastCommittedAssistantFinalAnswer(), history)
	if mode != compactionModeWorkflowPostCompletion {
		return e.steerWithCommitReceipt(stepID, intent)
	}
	// The standalone handoff runs with the Runtime FIFO open. Queue its
	// replacement behind Session mutations admitted during the provider call.
	provenance, err := exactSteeringProvenance(stepID)
	if err != nil {
		return session.CommitReceipt{}, err
	}
	return e.enqueueSteering(provenance, intent)
}
