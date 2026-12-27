package runtime

import (
	"core/server/llm"
	"core/shared/textutil"
)

// The estimator only reads these items. Borrow them from the dispatched
// request instead of cloning encrypted history into a temporary slice.
func pastReasoningBeforeLatestKentInstructionBoundary(items []llm.ResponseItem) []*llm.ResponseItem {
	for len(items) > 0 && !isKentInstructionBoundary(items[len(items)-1]) {
		items = items[:len(items)-1]
	}
	var selected []*llm.ResponseItem
	for i := range items {
		item := &items[i]
		if item.Type != llm.ResponseItemTypeReasoning {
			continue
		}
		if _, present := textutil.OptionalTrimmed(item.ID); !present {
			continue
		}
		if _, present := textutil.OptionalTrimmed(item.EncryptedContent); !present {
			continue
		}
		selected = append(selected, item)
	}
	return selected
}

func isKentInstructionBoundary(item llm.ResponseItem) bool {
	if item.Type != llm.ResponseItemTypeMessage || item.Role == nil {
		return false
	}
	if *item.Role == llm.RoleUser {
		return item.MessageType == nil
	}
	return *item.Role == llm.RoleDeveloper &&
		item.MessageType != nil &&
		*item.MessageType == llm.MessageTypeAgentSteer
}
