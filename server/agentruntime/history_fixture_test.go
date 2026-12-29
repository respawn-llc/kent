package runtime

import (
	"context"
	"testing"

	"core/server/llm"
	"core/shared/transcriptmodel"
)

func seedActiveMessages(t *testing.T, engine *Engine, policy steeringMessageEventPolicy, messages ...llm.Message) error {
	t.Helper()
	return withActiveTestRun(t, engine, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
		return seedMessages(engine, &stepID, policy, messages...)
	})
}

func withHistoryFixture(engine *Engine, seed func(*outputReducer) error) error {
	engine.outputMutationMu.Lock()
	defer engine.outputMutationMu.Unlock()
	out := outputReducer{Engine: engine, writer: engine.eventLog.BorrowTranscriptWriter()}
	defer out.writer.Release()
	return seed(&out)
}

func seedMessages(engine *Engine, stepID *string, policy steeringMessageEventPolicy, messages ...llm.Message) error {
	return withHistoryFixture(engine, func(out *outputReducer) error {
		for _, message := range messages {
			if _, err := out.appendMessageRaw(stepID, message, policy, nil, nil); err != nil {
				return err
			}
			engine.compaction.ApplyWorkflowPostCompletionActivity(workflowPostCompletionMessageActivity(message))
		}
		return nil
	})
}

func seedStepLocal(engine *Engine, stepID string, entry storedLocalEntry) error {
	return withHistoryFixture(engine, func(out *outputReducer) error {
		_, _, err := out.appendPersistedLocalEntryRecordRaw(&stepID, entry, nil)
		return err
	})
}

func seedDiagnostic(e *Engine, stepID, key, text string) error {
	if !e.diagnosticDedupeStore().BeginLocal(key) {
		return nil
	}
	return seedStepLocal(e, stepID, storedLocalEntry{Role: string(transcript.EntryRoleDeveloperErrorFeedback), Text: text, DiagnosticKey: &key})
}
