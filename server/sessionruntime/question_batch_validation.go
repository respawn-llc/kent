package sessionruntime

import (
	"fmt"
	"slices"
	"strings"

	"core/server/tools"
	"core/shared/runtimeids"
)

func validatedQuestionSuccessors(request tools.AskQuestionRequest) ([]string, error) {
	batch := request.QuestionBatch
	if batch == nil {
		return nil, nil
	}
	invalid := func(detail string) ([]string, error) {
		return nil, PromptBatchInvariantError{ToolCallID: string(request.ToolCallID), Detail: detail}
	}
	if request.Origin != tools.AskQuestionOriginModelTool {
		return invalid(fmt.Sprintf("origin is %q", request.Origin))
	}
	if !normalizedQuestionBatchID(request.StepID) {
		return invalid(fmt.Sprintf("request step id %q is blank or not normalized", request.StepID))
	}
	if batch.CandidateOrdinal < 0 || batch.CandidateOrdinal >= len(batch.BatchToolCallIDs) {
		return invalid(fmt.Sprintf(
			"candidate ordinal %d is outside %d tool call ids",
			batch.CandidateOrdinal,
			len(batch.BatchToolCallIDs),
		))
	}
	toolCallIDs := batch.BatchToolCallIDs
	seen := make(map[string]struct{}, len(batch.BatchToolCallIDs))
	for index, toolCallID := range batch.BatchToolCallIDs {
		if err := runtimeids.ToolCallID(toolCallID).Validate(); err != nil {
			return invalid(fmt.Sprintf("tool call id at index %d is blank or not normalized", index))
		}
		if _, exists := seen[toolCallID]; exists {
			return invalid(fmt.Sprintf("tool call id %q is duplicated", toolCallID))
		}
		seen[toolCallID] = struct{}{}
	}
	if runtimeids.ToolCallID(toolCallIDs[batch.CandidateOrdinal]) != request.ToolCallID {
		return invalid(fmt.Sprintf(
			"tool call id at candidate ordinal %d is %q",
			batch.CandidateOrdinal,
			toolCallIDs[batch.CandidateOrdinal],
		))
	}
	return slices.Clone(toolCallIDs[batch.CandidateOrdinal+1:]), nil
}

func normalizedQuestionBatchID(value string) bool {
	return value != "" && strings.TrimSpace(value) == value
}
