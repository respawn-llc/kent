package runtime

import (
	"core/shared/runtimeids"
	"fmt"

	"core/server/tools"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
	patchformat "core/shared/transcriptmodel/patchformat"
)

type toolCompletionPresentationPanic struct {
	CallID   runtimeids.ToolCallID
	ToolName toolspec.ID
	Mismatch *patchformat.WholeFileDeletionFactMismatch
}

func (p toolCompletionPresentationPanic) Error() string {
	mismatch := "whole-file deletion fact mismatch is absent"
	if p.Mismatch != nil {
		mismatch = p.Mismatch.Error()
	}
	return fmt.Sprintf(
		"tool completion presentation mismatch (call_id=%q tool=%q mismatch=%s)",
		p.CallID,
		p.ToolName,
		mismatch,
	)
}

type finalizedToolCompletion struct {
	Result           tools.Result
	OperatorFeedback *storedLocalEntry
}

func (e *Engine) finalizeLiveToolCompletion(result tools.Result) finalizedToolCompletion {
	if result.Presentation != nil {
		panic(fmt.Sprintf(
			"tool result presentation invariant violated: live completion already has finalized presentation (call_id=%q tool=%q)",
			result.CallID,
			result.Name,
		))
	}
	callMeta, snapshotErr := e.transcriptRuntimeState().ToolPresentation(result.CallID)
	if snapshotErr != nil {
		panic(fmt.Sprintf(
			"tool result presentation invariant violated: authoritative call presentation is invalid (call_id=%q tool=%q): %v",
			result.CallID,
			result.Name,
			snapshotErr,
		))
	}
	if callMeta == nil {
		panic(fmt.Sprintf(
			"tool result presentation invariant violated: authoritative call is unavailable at completion boundary (call_id=%q tool=%q)",
			result.CallID,
			result.Name,
		))
	}
	outcome := transcript.ToolResultPresentationOutcomeSuccessful
	if result.IsError {
		outcome = transcript.ToolResultPresentationOutcomeFailed
	}
	finalized, mismatch := transcript.ApplyToolResultPresentationDelta(*callMeta, result.PresentationDelta, outcome)
	result.PresentationDelta = nil
	if mismatch == nil {
		result.Presentation = &finalized
		return finalizedToolCompletion{Result: result}
	}
	failure := toolCompletionPresentationPanic{
		CallID:   result.CallID,
		ToolName: result.Name,
		Mismatch: mismatch,
	}
	if e.cfg.Debug {
		panic(failure)
	}

	fallback := transcript.NormalizeToolCallMeta(*callMeta)
	result.Presentation = &fallback
	callID := result.CallID
	if callID == "" {
		panic(fmt.Sprintf(
			"tool completion presentation fallback requires a call identity (tool=%q)",
			result.Name,
		))
	}
	return finalizedToolCompletion{
		Result: result,
		OperatorFeedback: &storedLocalEntry{
			Visibility:      transcript.EntryVisibilityAuto,
			Role:            string(transcript.EntryRoleDeveloperErrorFeedback),
			Text:            failure.Error(),
			AfterToolCallID: &callID,
		},
	}
}
