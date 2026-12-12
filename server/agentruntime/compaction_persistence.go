package runtime

import (
	"strings"

	"core/server/sessionstore"
	"core/shared/textutil"
)

func (e *Engine) replaceCompactedHistory(stepID, engine string, mode compactionMode, history compactionOutput) (session.CommitReceipt, error) {
	return e.steerWithCommitReceipt(stepID, steerHistoryReplacementIntent(engine, mode, e.compaction.Count()+1, e.LastCommittedAssistantFinalAnswer(), history))
}

func (e *Engine) emitCompactionStatus(
	stepID string,
	kind EventKind,
	mode compactionMode,
	engine, provider string,
	count int,
	errText string,
) error {
	status := &CompactionStatus{
		Mode:     string(mode),
		Engine:   strings.TrimSpace(engine),
		Provider: strings.TrimSpace(provider),
		Count:    count,
		Error:    strings.TrimSpace(errText),
	}

	switch kind {
	case EventCompactionStarted, EventCompactionCompleted, EventCompactionFailed:
		return e.steer(stepID, steerEventIntent(Event{
			Kind:       kind,
			StepID:     textutil.Value(stepID),
			Compaction: status,
		}))

	default:
		return nil
	}
}
