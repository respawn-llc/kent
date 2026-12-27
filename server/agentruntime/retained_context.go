package runtime

import (
	"fmt"

	"core/server/llm"
	"core/server/sessionstore"
)

// Only the latest context boundary can contain an active encrypted checkpoint.
// Retained reasoning remains subject to the ordinary dispatch compatibility path.
func ValidateSessionProviderChange(log session.MaterializedEventLog, destination llm.ProviderCapabilities) error {
	var matchErr error
	window, err := log.ReadNewestSegmentBackward(compactionBoundaryMatcher(&matchErr))
	if err != nil {
		return err
	}
	if matchErr != nil {
		return matchErr
	}
	for _, record := range window.Records {
		payload, err := record.Payload()
		if err != nil {
			return err
		}
		replacement, ok := payload.(session.HistoryReplacementRecord)
		if !ok {
			continue
		}
		items := replacement.Items
		if replacement.CompactedOutput != nil {
			items = replacement.CompactedOutput.Summary
		}
		prepared := make([]llm.ResponseItem, 0, len(items))
		for _, item := range items {
			prepared = append(prepared, llmResponseItemFromSessionHistory(item))
		}
		_, _, err = prepareRetainedContext(prepared, destination)
		return err
	}
	return nil
}

// The dispatch snapshot owns this slice. Payloads and the retained chat-store
// source remain unchanged, so switching back can reuse compatible reasoning.
func prepareRetainedContext(items []llm.ResponseItem, destination llm.ProviderCapabilities) ([]llm.ResponseItem, int, error) {
	destinationType := destination.ReasoningType
	knownMismatch := func(item *llm.ResponseItem) bool {
		return destinationType != nil && item.Attribution != nil && item.Attribution.Type != nil && *item.Attribution.Type != *destinationType
	}
	for i := range items {
		item := &items[i]
		if item.Type == llm.ResponseItemTypeCompaction && (!destination.SupportsResponsesAPI || knownMismatch(item)) {
			return nil, 0, &llm.RetainedContextCompatibilityError{ItemType: item.Type}
		}
	}
	kept := 0
	for i := range items {
		item := &items[i]
		if item.Type == llm.ResponseItemTypeReasoning && item.EncryptedContent != nil {
			if knownMismatch(item) {
				continue
			}
			if !destination.SupportsReasoningEncrypted {
				if len(item.VerbatimReasoning) == 0 {
					continue
				}
				prepared, err := llm.PrepareReasoningWithoutEncryptedContent(*item)
				if err != nil {
					return nil, 0, fmt.Errorf("prepare plaintext reasoning for destination: %w", err)
				}
				*item = prepared
			}
		}
		if kept != i {
			items[kept] = *item
		}
		kept++
	}
	omitted := len(items) - kept
	clear(items[kept:])
	return items[:kept], omitted, nil
}
