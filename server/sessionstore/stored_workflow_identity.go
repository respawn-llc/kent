package session

import (
	"encoding/json"
	"strings"

	"core/shared/runtimeids"
)

// Retire this exception with the stored Session formats that used prefixed Task IDs.
const historicalTaskPrefix = "task-"

func storedWorkflowTaskID(raw string) (runtimeids.TaskID, error) {
	return runtimeids.ParseTaskID(strings.TrimPrefix(raw, historicalTaskPrefix))
}

func (node *CompactionCurrentNode) UnmarshalJSON(data []byte) error {
	type fields CompactionCurrentNode
	var stored struct {
		fields
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	task, err := storedWorkflowTaskID(stored.TaskID)
	if err != nil {
		return err
	}
	*node = CompactionCurrentNode(stored.fields)
	node.TaskID = task
	return nil
}

// StoredWorkflowAssignmentIdentity projects only the Task segment of a saved
// Current Node key. Other assignment identities are opaque.
func StoredWorkflowAssignmentIdentity(identity *string) *string {
	if identity == nil {
		return nil
	}
	const prefix = "workflow-current-node/"
	key, ok := strings.CutPrefix(*identity, prefix)
	if !ok {
		return identity
	}
	raw, suffix, ok := strings.Cut(key, "/")
	if !ok || !strings.HasPrefix(raw, historicalTaskPrefix) {
		return identity
	}
	node, scope, scoped := strings.Cut(suffix, "/")
	if node == "" {
		return identity
	}
	if scoped {
		branch, valid := strings.CutPrefix(scope, "branch/")
		if !valid || branch == "" {
			return identity
		}
	}
	task, err := storedWorkflowTaskID(raw)
	if err != nil {
		return identity
	}
	return new(prefix + task.String() + "/" + suffix)
}

func decodeStoredWorkflowAssignment[T EventRecordPayload](payload *T) {
	source := func(role MessageRole, kind *MessageType, path *string) *string {
		if role == MessageRoleDeveloper && kind != nil && *kind == MessageTypeWorkflowMode {
			return StoredWorkflowAssignmentIdentity(path)
		}
		return path
	}
	switch record := any(payload).(type) {
	case *MessageRecord:
		record.SourcePath = source(record.Role, record.MessageType, record.SourcePath)
	case *GenerationContextRecord:
		for _, messages := range [][]MessageRecord{record.BeforeSummary, record.AfterSummary} {
			for i := range messages {
				message := &messages[i]
				message.SourcePath = source(message.Role, message.MessageType, message.SourcePath)
			}
		}
	case *HistoryReplacementRecord:
		for i := range record.Items {
			item := &record.Items[i]
			if item.Type == ProviderHistoryItemTypeMessage && item.Role != nil {
				item.SourcePath = source(*item.Role, item.MessageType, item.SourcePath)
			}
		}
	}
}
