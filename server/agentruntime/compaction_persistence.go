package runtime

import (
	"core/server/sessionstore"
)

func (e *Engine) replaceCompactedHistory(
	stepID, engine string,
	mode compactionMode,
	history compactionOutput,
) (session.CommitReceipt, error) {
	return e.steerWithCommitReceipt(
		stepID,
		steerHistoryReplacementIntent(
			engine,
			mode,
			e.compaction.Count()+1,
			e.LastCommittedAssistantFinalAnswer(),
			history,
		),
	)
}
