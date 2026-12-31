package session

import (
	"core/shared/runtimeids"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"core/server/workflow"
	"core/shared/textutil"
)

type CompactionEngine string

const (
	CompactionEngineLocal  CompactionEngine = "local"
	CompactionEngineRemote CompactionEngine = "remote"
)

func validateCompactionEngine(engine CompactionEngine) error {
	switch engine {
	case CompactionEngineLocal, CompactionEngineRemote:
		return nil
	default:
		return fmt.Errorf("unsupported compaction engine %q", engine)
	}
}

// CompactedOutput retains the immutable result of compaction until an operation
// supplies its generation context. It is not yet a prepared provider history.
type CompactedOutput struct {
	BackgroundNotices     []ProviderHistoryItem            `json:"background_notices,omitempty"`
	PreservedInstructions *CompactionPreservedInstructions `json:"preserved_instructions,omitempty"`
	Summary               []ProviderHistoryItem            `json:"summary"`
	ContinuingCurrentNode *CompactionCurrentNode           `json:"continuing_current_node,omitempty"`
	PreservedUserMessage  *MessageRecord                   `json:"preserved_user_message,omitempty"`
	FutureAgentMessage    *MessageRecord                   `json:"future_agent_message,omitempty"`
}

type CompactionPreservedInstructions struct {
	Introduction string                 `json:"introduction"`
	Messages     []PreservedInstruction `json:"messages"`
}

type PreservedInstruction struct {
	Text string     `json:"text"`
	At   *time.Time `json:"at,omitempty"`
}

type CompactionCurrentNode struct {
	TaskID              runtimeids.TaskID             `json:"task_id"`
	NodeID              workflow.NodeID               `json:"node_id"`
	TransitionBranchKey *workflow.TransitionBranchKey `json:"transition_branch_key,omitempty"`
}

func (node CompactionCurrentNode) Reference() (workflow.CurrentNodeReference, error) {
	return workflow.NewCurrentNodeReference(node.TaskID, node.NodeID, node.TransitionBranchKey)
}

func normalizeCompactedOutput(record CompactedOutput) (CompactedOutput, error) {
	var err error
	record.BackgroundNotices, err = normalizeProviderHistoryItems(record.BackgroundNotices)
	if err != nil {
		return CompactedOutput{}, err
	}
	for _, item := range record.BackgroundNotices {
		if item.Type != ProviderHistoryItemTypeMessage || item.Role == nil || *item.Role != MessageRoleDeveloper ||
			item.MessageType == nil || *item.MessageType != MessageTypeBackgroundNotice {
			return CompactedOutput{}, errors.New("compacted background notices require developer background messages")
		}
	}
	if node := textutil.Pointer(record.ContinuingCurrentNode); node != nil {
		if _, err := node.Reference(); err != nil {
			return CompactedOutput{}, fmt.Errorf("continuing Current Node: %w", err)
		}
		node.TransitionBranchKey = textutil.Pointer(node.TransitionBranchKey)
		record.ContinuingCurrentNode = node
	}
	if len(record.Summary) == 0 {
		return CompactedOutput{}, errors.New("compacted output summary is required")
	}
	record.Summary, err = normalizeProviderHistoryItems(record.Summary)
	if err != nil {
		return CompactedOutput{}, err
	}
	if instructions := record.PreservedInstructions; instructions != nil {
		if record.PreservedUserMessage != nil {
			return CompactedOutput{}, errors.New("compacted output may carry only one preserved instructions reminder")
		}
		if strings.TrimSpace(instructions.Introduction) == "" || len(instructions.Messages) == 0 {
			return CompactedOutput{}, errors.New("preserved instructions require an introduction and at least one original message")
		}
		messages := slices.Clone(instructions.Messages)
		for i, message := range messages {
			messages[i].At = textutil.Pointer(message.At)
			if strings.TrimSpace(message.Text) == "" {
				return CompactedOutput{}, fmt.Errorf("preserved instructions message %d is blank", i+1)
			}
		}
		record.PreservedInstructions = &CompactionPreservedInstructions{
			Introduction: instructions.Introduction,
			Messages:     messages,
		}
	}
	if record.PreservedUserMessage != nil {
		if record.PreservedUserMessage.Role != MessageRoleDeveloper ||
			record.PreservedUserMessage.MessageType == nil ||
			*record.PreservedUserMessage.MessageType != MessageTypeCompactionPreservedUserMessage {
			return CompactedOutput{}, errors.New("preserved user message requires a typed compaction carryover developer message")
		}
		message, err := normalizeMessageRecord(*record.PreservedUserMessage)
		if err != nil {
			return CompactedOutput{}, fmt.Errorf("preserved user message: %w", err)
		}
		record.PreservedUserMessage = &message
	}
	if record.FutureAgentMessage != nil {
		message, err := normalizeMessageRecord(*record.FutureAgentMessage)
		if err != nil {
			return CompactedOutput{}, fmt.Errorf("future agent message: %w", err)
		}
		record.FutureAgentMessage = &message
	}
	return record, nil
}
