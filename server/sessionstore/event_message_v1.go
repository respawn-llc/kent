package session

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"core/shared/modelcontract"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/transcriptmodel"
)

type MessageType string

const (
	MessageTypeAgentsMD               MessageType = "agents.md"
	MessageTypeSkills                 MessageType = "skills"
	MessageTypeSubagents              MessageType = "subagents"
	MessageTypeEnvironment            MessageType = "environment"
	MessageTypeCompactionSummary      MessageType = "compaction_summary"
	MessageTypeInterruption           MessageType = "interruption"
	MessageTypeErrorFeedback          MessageType = "error_feedback"
	MessageTypeCompactionSoonReminder MessageType = "compaction_soon_reminder"
	MessageTypeIdleResumeReminder     MessageType = "idle_resume_reminder"
	MessageTypeHandoffFutureMessage   MessageType = "handoff_future_message"
	MessageTypeReviewerFeedback       MessageType = "reviewer_feedback"
	MessageTypeBackgroundNotice       MessageType = "background_notice"
	MessageTypeUserShellCommand       MessageType = "user_shell_command"
	MessageTypeCustomToolCallOutput   MessageType = "custom_tool_call_output"
	// MessageTypeCompactionPreservedUserMessage retains its legacy serialized
	// value so existing Session logs remain readable without migration.
	MessageTypeCompactionPreservedUserMessage MessageType = "manual_compaction_carryover"
	MessageTypeHeadlessMode                   MessageType = "headless_mode"
	MessageTypeHeadlessModeExit               MessageType = "headless_mode_exit"
	MessageTypeWorkflowMode                   MessageType = "workflow_mode"
	MessageTypeWorkflowModeExit               MessageType = "workflow_mode_exit"
	MessageTypeWorkspaces                     MessageType = "workspaces"
	MessageTypeWorktreeMode                   MessageType = "worktree_mode"
	MessageTypeWorktreeModeExit               MessageType = "worktree_mode_exit"
	MessageTypeSessionRebind                  MessageType = "session_rebind"
	MessageTypeGoal                           MessageType = "goal"
	MessageTypeActiveGoalContinuation         MessageType = "active_goal_continuation"
	MessageTypeAgentSteer                     MessageType = MessageType(transcript.MessageTypeAgentSteer)
)

type MessagePhase string

const (
	MessagePhaseCommentary MessagePhase = "commentary"
	MessagePhaseFinal      MessagePhase = "final_answer"
)

type ToolCallKind string

const (
	ToolCallKindFunction ToolCallKind = "function"
	ToolCallKindCustom   ToolCallKind = "custom"
)

type MessageToolCallRecord struct {
	CallID       string          `json:"call_id"`
	Name         string          `json:"name"`
	Kind         ToolCallKind    `json:"kind"`
	Presentation json.RawMessage `json:"presentation,omitempty"`
	Input        json.RawMessage `json:"input"`
	CustomInput  *string         `json:"custom_input,omitempty"`
	ProviderItem json.RawMessage `json:"provider_item,omitempty"`
}

type MessageReasoningRecord struct {
	Attribution      *modelcontract.ReasoningAttribution `json:"attribution,omitempty"`
	ID               string                              `json:"id"`
	EncryptedContent string                              `json:"encrypted_content"`
}

type NativeResponseFormat string

const (
	NativeResponseOpenAI NativeResponseFormat = "openai-responses"
	NativeResponseGrok   NativeResponseFormat = "grok-responses"
)

// Items are opaque bytes (base64 in the event codec), not JSON objects: JSON
// escaping and compaction must not change accepted provider input.
type NativeResponseBody struct {
	Format                NativeResponseFormat          `json:"format"`
	Items                 [][]byte                      `json:"items"`
	ReasoningType         *modelcontract.ReasoningType  `json:"reasoning_type,omitempty"`
	ReasoningPresentation []NativeReasoningPresentation `json:"reasoning_presentation,omitempty"`
	AssistantPresentation []NativeAssistantPresentation `json:"assistant_presentation,omitempty"`
}

type NativeAssistantPresentation struct {
	OutputIndex        int64  `json:"output_index"`
	LeadingBytes       int    `json:"leading_bytes"`
	TrailingWhitespace []byte `json:"trailing_whitespace,omitempty"`
}

type NativeReasoningPresentation struct {
	OutputIndex int64                        `json:"output_index"`
	PartIndex   int64                        `json:"part_index"`
	DurationMs  *int64                       `json:"duration_ms,omitempty"`
	KentTraceID *runtimeids.ReasoningTraceID `json:"kent_trace_id,omitempty"`
}

func CloneNativeReasoningPresentation(source []NativeReasoningPresentation) []NativeReasoningPresentation {
	presentation := slices.Clone(source)
	for i := range presentation {
		presentation[i].DurationMs = textutil.Pointer(presentation[i].DurationMs)
		presentation[i].KentTraceID = textutil.Pointer(presentation[i].KentTraceID)
	}
	return presentation
}

func (body NativeResponseBody) Clone() *NativeResponseBody {
	cloned := body
	cloned.ReasoningType = textutil.Pointer(body.ReasoningType)
	cloned.ReasoningPresentation = CloneNativeReasoningPresentation(body.ReasoningPresentation)
	cloned.AssistantPresentation = slices.Clone(body.AssistantPresentation)
	for i := range cloned.AssistantPresentation {
		cloned.AssistantPresentation[i].TrailingWhitespace = slices.Clone(body.AssistantPresentation[i].TrailingWhitespace)
	}
	cloned.Items = make([][]byte, len(body.Items))
	for i, raw := range body.Items {
		cloned.Items[i] = slices.Clone(raw)
	}
	return &cloned
}

type MessageRecord struct {
	NativeToolPresentation map[string]json.RawMessage `json:"native_tool_presentation,omitempty"`
	NativeResponse         *NativeResponseBody        `json:"native_response,omitempty"`
	QueueItemIDs           []string                   `json:"queue_item_ids,omitempty"`
	Role                   MessageRole                `json:"role"`
	MessageType            *MessageType               `json:"message_type,omitempty"`
	SourcePath             *string                    `json:"source_path,omitempty"`
	WorktreeContext        *WorktreeContext           `json:"worktree_context,omitempty"`
	Content                *string                    `json:"content,omitempty"`
	CompactContent         *string                    `json:"compact_content,omitempty"`
	Name                   *string                    `json:"name,omitempty"`
	ToolCallID             *string                    `json:"tool_call_id,omitempty"`
	Phase                  *MessagePhase              `json:"phase,omitempty"`
	BackgroundActivityID   *string                    `json:"background_activity_id,omitempty"`
	BackgroundExitCode     *int                       `json:"background_exit_code,omitempty"`
	ToolCalls              []MessageToolCallRecord    `json:"tool_calls,omitempty"`
	ReasoningItems         []MessageReasoningRecord   `json:"reasoning_items,omitempty"`
}

func (MessageRecord) eventKind() EventKind {
	return EventKindMessage
}

func (m MessageRecord) validate() error {
	_, err := normalizeMessageRecord(m)
	return err
}

func normalizeMessageRecord(message MessageRecord) (MessageRecord, error) {
	if len(message.NativeToolPresentation) > 0 {
		if message.NativeResponse == nil {
			return MessageRecord{}, fmt.Errorf("native tool presentation requires a native response")
		}
		presentation := make(map[string]json.RawMessage, len(message.NativeToolPresentation))
		for callID, raw := range message.NativeToolPresentation {
			if strings.TrimSpace(callID) == "" {
				return MessageRecord{}, fmt.Errorf("native tool presentation requires a call identity")
			}
			if err := validateJSONValue("native tool presentation", raw); err != nil {
				return MessageRecord{}, err
			}
			presentation[callID] = append(json.RawMessage(nil), raw...)
		}
		message.NativeToolPresentation = presentation
	}
	if body := message.NativeResponse; body != nil {
		if message.Role != MessageRoleAssistant || message.Content != nil || len(message.ToolCalls) != 0 || len(message.ReasoningItems) != 0 {
			return MessageRecord{}, fmt.Errorf("native response requires an assistant without a parallel message body")
		}
		if body.Format != NativeResponseOpenAI && body.Format != NativeResponseGrok {
			return MessageRecord{}, fmt.Errorf("unknown native response format %q", body.Format)
		}
		if len(body.Items) == 0 {
			return MessageRecord{}, fmt.Errorf("native response items are required")
		}
		if err := (&modelcontract.ReasoningAttribution{Type: body.ReasoningType}).Validate(); err != nil {
			return MessageRecord{}, err
		}
		for _, presentation := range body.ReasoningPresentation {
			if presentation.OutputIndex < 0 || presentation.OutputIndex >= int64(len(body.Items)) || presentation.PartIndex < 0 {
				return MessageRecord{}, fmt.Errorf("invalid native reasoning presentation coordinate")
			}
			if presentation.DurationMs != nil && *presentation.DurationMs < 0 {
				return MessageRecord{}, fmt.Errorf("invalid native reasoning duration")
			}
		}
		for i, item := range body.Items {
			if !json.Valid(item) {
				return MessageRecord{}, fmt.Errorf("native response item %d is invalid JSON", i)
			}
		}
		message.NativeResponse = body.Clone()
	}
	if len(message.QueueItemIDs) > 0 && message.Role != MessageRoleUser {
		return MessageRecord{}, fmt.Errorf("source queue items require a user message")
	}
	seenIDs := make(map[string]struct{}, len(message.QueueItemIDs))
	for _, id := range message.QueueItemIDs {
		if _, err := runtimeids.ParseCanonicalUUIDv4(id, "queue_item_id"); err != nil {
			return MessageRecord{}, err
		}
		if _, exists := seenIDs[id]; exists {
			return MessageRecord{}, fmt.Errorf("source queue item identity is repeated")
		}
		seenIDs[id] = struct{}{}
	}
	message.QueueItemIDs = slices.Clone(message.QueueItemIDs)
	if err := validateMessageRole(message.Role); err != nil {
		return MessageRecord{}, err
	}
	var err error
	if message.MessageType, err = normalizeOptionalMessageType(message.MessageType); err != nil {
		return MessageRecord{}, err
	}
	if message.SourcePath, err = normalizeOptionalEventText("source path", message.SourcePath); err != nil {
		return MessageRecord{}, err
	}
	if message.Content, err = normalizeMessageContent(message); err != nil {
		return MessageRecord{}, err
	}
	if message.CompactContent, err = normalizeOptionalEventText("compact content", message.CompactContent); err != nil {
		return MessageRecord{}, err
	}
	if message.MessageType != nil && *message.MessageType == MessageTypeUserShellCommand &&
		(message.Role != MessageRoleUser || message.Content == nil || message.CompactContent == nil || len(message.ToolCalls) != 0) {
		return MessageRecord{}, fmt.Errorf("user shell command requires user text, a compact command, and no tool calls")
	}
	if message.Name, err = normalizeOptionalEventIdentity("message name", message.Name); err != nil {
		return MessageRecord{}, err
	}
	if message.ToolCallID, err = normalizeOptionalEventIdentity("tool call identity", message.ToolCallID); err != nil {
		return MessageRecord{}, err
	}
	if message.BackgroundActivityID, err = normalizeOptionalEventIdentity("background activity identity", message.BackgroundActivityID); err != nil {
		return MessageRecord{}, err
	}
	if hasPartialBackgroundNoticeIdentity(message) {
		return MessageRecord{}, errBackgroundNoticePartialIdentity
	}
	if message.Phase, err = normalizeOptionalMessagePhase(message.Phase); err != nil {
		return MessageRecord{}, err
	}
	if message.WorktreeContext != nil {
		context, contextErr := normalizeWorktreeContext(*message.WorktreeContext)
		if contextErr != nil {
			return MessageRecord{}, fmt.Errorf("worktree context: %w", contextErr)
		}
		message.WorktreeContext = &context
	}
	if message.BackgroundExitCode != nil {
		exitCode := *message.BackgroundExitCode
		message.BackgroundExitCode = &exitCode
	}
	if len(message.ToolCalls) > 0 {
		message.ToolCalls = append([]MessageToolCallRecord(nil), message.ToolCalls...)
		for index := range message.ToolCalls {
			call, callErr := normalizeMessageToolCallRecord(message.ToolCalls[index])
			if callErr != nil {
				return MessageRecord{}, fmt.Errorf("tool call %d: %w", index, callErr)
			}
			message.ToolCalls[index] = call
		}
	}
	if len(message.ReasoningItems) > 0 {
		message.ReasoningItems = append([]MessageReasoningRecord(nil), message.ReasoningItems...)
		for index := range message.ReasoningItems {
			reasoning := message.ReasoningItems[index]
			if err := reasoning.Attribution.Validate(); err != nil {
				return MessageRecord{}, err
			}
			reasoning.Attribution = reasoning.Attribution.Clone()
			reasoning.ID = strings.TrimSpace(reasoning.ID)
			reasoning.EncryptedContent = strings.TrimSpace(reasoning.EncryptedContent)
			if reasoning.ID == "" {
				return MessageRecord{}, fmt.Errorf("reasoning item %d identity is required", index)
			}
			if reasoning.EncryptedContent == "" {
				return MessageRecord{}, fmt.Errorf("reasoning item %d encrypted content is required", index)
			}
			message.ReasoningItems[index] = reasoning
		}
	}
	return message, nil
}

func normalizeMessageContent(message MessageRecord) (*string, error) {
	if message.Content != nil &&
		strings.TrimSpace(*message.Content) == "" {
		if transcript.IsBlankAssistantFinal(transcript.AssistantFinalCandidate{
			IsAssistant:    message.Role == MessageRoleAssistant,
			IsFinal:        message.Phase != nil && *message.Phase == MessagePhaseFinal,
			HasMessageType: message.MessageType != nil,
			Content:        message.Content,
		}) {
			content := *message.Content
			return &content, nil
		}
		return nil, fmt.Errorf("content must be non-empty when present")
	}
	return normalizeOptionalEventText("content", message.Content)
}

func hasPartialBackgroundNoticeIdentity(message MessageRecord) bool {
	return message.MessageType != nil &&
		*message.MessageType == MessageTypeBackgroundNotice &&
		(message.Name == nil) != (message.BackgroundActivityID == nil)
}

func validateMessageRole(role MessageRole) error {
	switch role {
	case MessageRoleSystem, MessageRoleUser, MessageRoleAssistant, MessageRoleTool, MessageRoleDeveloper:
		return nil
	default:
		return fmt.Errorf("unsupported role %q", role)
	}
}

func normalizeOptionalMessageType(messageType *MessageType) (*MessageType, error) {
	if messageType == nil {
		return nil, nil
	}
	switch *messageType {
	case MessageTypeAgentsMD, MessageTypeSkills, MessageTypeSubagents, MessageTypeEnvironment,
		MessageTypeCompactionSummary, MessageTypeInterruption, MessageTypeErrorFeedback,
		MessageTypeCompactionSoonReminder, MessageTypeIdleResumeReminder, MessageTypeHandoffFutureMessage,
		MessageTypeReviewerFeedback, MessageTypeBackgroundNotice, MessageTypeUserShellCommand, MessageTypeCustomToolCallOutput,
		MessageTypeCompactionPreservedUserMessage, MessageTypeHeadlessMode, MessageTypeHeadlessModeExit,
		MessageTypeWorkflowMode, MessageTypeWorkflowModeExit, MessageTypeWorkspaces, MessageTypeWorktreeMode, MessageTypeWorktreeModeExit, MessageTypeSessionRebind,
		MessageTypeGoal, MessageTypeActiveGoalContinuation, MessageTypeAgentSteer:
		value := *messageType
		return &value, nil
	default:
		return nil, fmt.Errorf("unsupported message type %q", *messageType)
	}
}

func normalizeOptionalMessagePhase(phase *MessagePhase) (*MessagePhase, error) {
	if phase == nil {
		return nil, nil
	}
	switch *phase {
	case MessagePhaseCommentary, MessagePhaseFinal:
		value := *phase
		return &value, nil
	default:
		return nil, fmt.Errorf("unsupported message phase %q", *phase)
	}
}

func normalizeMessageToolCallRecord(call MessageToolCallRecord) (MessageToolCallRecord, error) {
	call.CallID = strings.TrimSpace(call.CallID)
	call.Name = strings.TrimSpace(call.Name)
	if call.CallID == "" {
		return MessageToolCallRecord{}, fmt.Errorf("call identity is required")
	}
	if call.Name == "" {
		return MessageToolCallRecord{}, fmt.Errorf("tool name is required")
	}
	switch call.Kind {
	case ToolCallKindFunction:
	case ToolCallKindCustom:
	default:
		return MessageToolCallRecord{}, fmt.Errorf("unsupported tool call kind %q", call.Kind)
	}
	customInput, err := normalizeOptionalEventText("custom input", call.CustomInput)
	if err != nil {
		return MessageToolCallRecord{}, err
	}
	call.CustomInput = customInput
	if err := validateJSONValue("input", call.Input); err != nil {
		return MessageToolCallRecord{}, err
	}
	call.Input = append(json.RawMessage(nil), call.Input...)
	if len(call.ProviderItem) > 0 {
		if err := validateJSONValue("provider item", call.ProviderItem); err != nil {
			return MessageToolCallRecord{}, err
		}
		call.ProviderItem = append(json.RawMessage(nil), call.ProviderItem...)
	}
	if len(call.Presentation) > 0 {
		if err := validateJSONValue("presentation", call.Presentation); err != nil {
			return MessageToolCallRecord{}, err
		}
		call.Presentation = append(json.RawMessage(nil), call.Presentation...)
	}
	return call, nil
}
