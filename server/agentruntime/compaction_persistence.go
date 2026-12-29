package runtime

import (
	"core/server/llm"
	"core/server/sessionstore"
)

func (e *Engine) compactionInput(mode compactionMode) ([]llm.ResponseItem, *int, *int64, error) {
	var workflowRevision *int64
	if mode == compactionModeWorkflowPostCompletion {
		// Pair the provider snapshot with its committed position under the same
		// lock used by message publication. Release it before dispatch.
		e.outputMutationMu.Lock()
		defer e.outputMutationMu.Unlock()
		revision, err := e.TranscriptRevision()
		if err != nil {
			return nil, nil, nil, err
		}
		workflowRevision = &revision
	}
	items, end := e.transcriptRuntimeState().SnapshotRequestItems()
	return items, end, workflowRevision, nil
}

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
