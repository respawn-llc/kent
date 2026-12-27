package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"core/prompts"
	"core/server/llm/openaiwire"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"

	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
	"github.com/openai/openai-go/v3/shared/constant"
)

// ErrResponsesInputItemUnprepared reports that provider-neutral history reached
// the Responses serializer without a valid provider-ready Raw payload.
var ErrResponsesInputItemUnprepared = errors.New("responses input item is not prepared")

type ResponsesInputPreparationDetail string

const (
	ResponsesInputPreparationMissingRaw           ResponsesInputPreparationDetail = "missing_raw"
	ResponsesInputPreparationInvalidRaw           ResponsesInputPreparationDetail = "invalid_raw"
	ResponsesInputInvariantEmptyContent           ResponsesInputPreparationDetail = "empty_content"
	ResponsesInputInvariantEmptyCallID            ResponsesInputPreparationDetail = "empty_call_id"
	ResponsesInputInvariantEmptyArguments         ResponsesInputPreparationDetail = "empty_arguments"
	ResponsesInputInvariantInvalidOutputJSON      ResponsesInputPreparationDetail = "invalid_output_json"
	ResponsesInputInvariantEmptyReasoningID       ResponsesInputPreparationDetail = "empty_reasoning_id"
	ResponsesInputInvariantEmptyCompactionContent ResponsesInputPreparationDetail = "empty_compaction_content"
	ResponsesInputInvariantUnsupportedType        ResponsesInputPreparationDetail = "unsupported_type"
)

type ResponsesInputItemPreparationError struct {
	Index     int
	Type      ResponseItemType
	Name      *string
	CallID    *string
	State     ResponsesInputPreparationDetail
	Invariant ResponsesInputPreparationDetail
}

func (e *ResponsesInputItemPreparationError) Error() string {
	return fmt.Sprintf("responses input item at index %d is not prepared (type=%q name=%s call_id=%s state=%q invariant=%q)", e.Index, e.Type, formatOptionalResponsesInputFact(e.Name), formatOptionalResponsesInputFact(e.CallID), e.State, e.Invariant)
}

func (e *ResponsesInputItemPreparationError) Unwrap() error { return ErrResponsesInputItemUnprepared }

func buildResponsesInput(items []ResponseItem) (responses.ResponseInputParam, error) {
	return responsesInputPlan{}.build(items)
}

// Only an exact match against the socket's immutable, validated input
// can populate this prefix. The zero value validates the entire request.
type responsesInputPlan struct {
	validated []json.RawMessage
	deltaOnly bool
	// A WebSocket checkpoint needs the original, untrimmed bytes of
	// the unmatched suffix. Its SDK overrides may share that private copy.
	capture []json.RawMessage
}

func (plan responsesInputPlan) replayPrefix(size int) responses.ResponseInputParam {
	input := make(responses.ResponseInputParam, len(plan.validated), size)
	for i, raw := range plan.validated {
		input[i] = responsesInputOverride(bytes.TrimSpace(raw))
	}
	return input
}

func (plan responsesInputPlan) build(canonical []ResponseItem) (responses.ResponseInputParam, error) {
	var items responses.ResponseInputParam
	if plan.deltaOnly {
		items = make(responses.ResponseInputParam, 0, len(canonical)-len(plan.validated))
	} else {
		items = plan.replayPrefix(len(canonical))
	}
	captureStart := len(canonical) - len(plan.capture)
	for idx := len(plan.validated); idx < len(canonical); idx++ {
		item := &canonical[idx]
		raw := bytes.TrimSpace(item.Raw)
		if len(raw) == 0 {
			return nil, newResponsesInputItemPreparationError(idx, *item, ResponsesInputPreparationMissingRaw)
		}
		if !json.Valid(raw) {
			return nil, newResponsesInputItemPreparationError(idx, *item, ResponsesInputPreparationInvalidRaw)
		}
		if idx >= captureStart {
			owned := bytes.Clone(item.Raw)
			plan.capture[idx-captureStart] = owned
			raw = bytes.TrimSpace(owned)
		} else {
			raw = bytes.Clone(raw)
		}
		items = append(items, responsesInputOverride(raw))
	}
	return items, nil
}

func responsesInputOverride(owned json.RawMessage) responses.ResponseInputItemUnionParam {
	return param.Override[responses.ResponseInputItemUnionParam](owned)
}

func newResponsesInputItemPreparationError(index int, item ResponseItem, state ResponsesInputPreparationDetail) error {
	invariant := unpreparedResponsesInputInvariant(item)
	if state == ResponsesInputPreparationInvalidRaw {
		invariant = ResponsesInputPreparationInvalidRaw
	}
	return &ResponsesInputItemPreparationError{
		Index: index, Type: item.Type, Name: optionalTrimmedPointer(item.Name),
		CallID: optionalFirstTrimmedPointer(item.CallID, item.ID), State: state, Invariant: invariant,
	}
}

func formatOptionalResponsesInputFact(value *string) string {
	if value == nil {
		return "null"
	}
	return fmt.Sprintf("%q", *value)
}

func unpreparedResponsesInputInvariant(item ResponseItem) ResponsesInputPreparationDetail {
	switch item.Type {
	case ResponseItemTypeMessage:
		if _, present := textutil.OptionalTrimmed(item.Content); !present {
			return ResponsesInputInvariantEmptyContent
		}
	case ResponseItemTypeFunctionCall:
		if _, present := textutil.FirstOptionalTrimmed(item.CallID, item.ID); !present {
			return ResponsesInputInvariantEmptyCallID
		}
		if strings.TrimSpace(string(item.Arguments)) == "" {
			return ResponsesInputInvariantEmptyArguments
		}
	case ResponseItemTypeFunctionCallOutput:
		if _, present := textutil.OptionalTrimmed(item.CallID); !present {
			return ResponsesInputInvariantEmptyCallID
		}
		if !json.Valid(item.Output) {
			return ResponsesInputInvariantInvalidOutputJSON
		}
	case ResponseItemTypeCustomToolCall:
		if _, present := textutil.FirstOptionalTrimmed(item.CallID, item.ID); !present {
			return ResponsesInputInvariantEmptyCallID
		}
	case ResponseItemTypeCustomToolOutput:
		if _, present := textutil.OptionalTrimmed(item.CallID); !present {
			return ResponsesInputInvariantEmptyCallID
		}
		if !json.Valid(item.Output) {
			return ResponsesInputInvariantInvalidOutputJSON
		}
	case ResponseItemTypeReasoning:
		if _, present := textutil.OptionalTrimmed(item.ID); !present {
			return ResponsesInputInvariantEmptyReasoningID
		}
	case ResponseItemTypeCompaction:
		if _, present := textutil.OptionalTrimmed(item.EncryptedContent); !present {
			return ResponsesInputInvariantEmptyCompactionContent
		}
	default:
		return ResponsesInputInvariantUnsupportedType
	}
	return ResponsesInputPreparationMissingRaw
}

func normalizeToolInput(arguments string) json.RawMessage {
	arguments = strings.TrimSpace(arguments)
	if arguments == "" {
		return json.RawMessage(`{}`)
	}
	if raw, err := textutil.CompactJSONNoHTMLEscape([]byte(arguments)); err == nil {
		return raw
	}
	// A string is always encodable. Preserve non-JSON tool input as text.
	quoted, _ := marshalResponsesInputRaw(arguments)
	return quoted
}

// PrepareResponsesInputItems stamps provider-ready Responses input payloads onto
// a private copy of the input. The transport can then pass Raw through
// without making history-shape decisions at request serialization time.
func PrepareResponsesInputItems(items []ResponseItem) []ResponseItem {
	prepared := CloneResponseItems(items)
	// Only file promotion changes the number of items. Prepare every other
	// input in place, copying runs into a new slice only on promotion.
	var expanded []ResponseItem
	start := 0
	for i := range prepared {
		item := &prepared[i]
		if len(bytes.TrimSpace(item.Raw)) > 0 {
			continue
		}
		if promoted, ok := promotedResponsesViewImageFileItems(*item); ok {
			expanded = append(expanded, prepared[start:i]...)
			expanded = append(expanded, promoted...)
			start = i + 1
			continue
		}
		if raw, ok := responsesInputRawForResponseItem(*item); ok {
			item.Raw = raw
		}
	}
	if expanded == nil {
		return prepared
	}
	return append(expanded, prepared[start:]...)
}

type responsesInputTextContentRaw struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type responsesOutputTextContentRaw struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Annotations []any  `json:"annotations,omitempty"`
}

type responsesInputMessageRaw struct {
	Type    string `json:"type"`
	Role    string `json:"role"`
	Content any    `json:"content"`
	Status  string `json:"status,omitempty"`
	Phase   string `json:"phase,omitempty"`
}

type responsesFunctionCallRaw struct {
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type responsesCustomToolCallRaw struct {
	Type   string  `json:"type"`
	ID     *string `json:"id,omitempty"`
	CallID string  `json:"call_id"`
	Name   string  `json:"name"`
	Input  string  `json:"input"`
}

type responsesReasoningSummaryRaw struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type responsesReasoningRaw struct {
	Type             string                                   `json:"type"`
	ID               string                                   `json:"id"`
	Summary          []responsesReasoningSummaryRaw           `json:"summary"`
	Content          []responses.ResponseReasoningItemContent `json:"content,omitempty"`
	EncryptedContent string                                   `json:"encrypted_content,omitempty"`
}

type responsesCompactionRaw struct {
	Type             string `json:"type"`
	ID               string `json:"id,omitempty"`
	EncryptedContent string `json:"encrypted_content"`
}

// RestoreRetainedItemFacts restores typed reasoning facts without changing the
// preserved provider payload.
func RestoreRetainedItemFacts(item *ResponseItem) error {
	if len(item.Raw) == 0 {
		return nil
	}
	switch item.Type {
	case ResponseItemTypeReasoning:
		if item.EncryptedContent != nil && len(item.VerbatimReasoning) > 0 {
			return nil
		}
		var raw responsesReasoningRaw
		if err := json.Unmarshal(item.Raw, &raw); err != nil {
			return fmt.Errorf("decode retained reasoning: %w", err)
		}
		if item.EncryptedContent == nil {
			item.EncryptedContent = textutil.OptionalTrimmedString(raw.EncryptedContent)
		}
		if len(item.VerbatimReasoning) == 0 {
			item.VerbatimReasoning = verbatimReasoningFromContent(raw.Content)
		}
	case ResponseItemTypeCompaction:
		if item.EncryptedContent != nil {
			return nil
		}
		var raw responsesCompactionRaw
		if err := json.Unmarshal(item.Raw, &raw); err != nil {
			return fmt.Errorf("decode retained checkpoint: %w", err)
		}
		item.EncryptedContent = textutil.OptionalTrimmedString(raw.EncryptedContent)
	}
	return nil
}

func verbatimReasoningFromContent(content []responses.ResponseReasoningItemContent) []string {
	var reasoning []string
	for _, part := range content {
		if part.Type == constant.ReasoningText("reasoning_text") {
			reasoning = append(reasoning, part.Text)
		}
	}
	return reasoning
}

// PrepareReasoningWithoutEncryptedContent materializes the plaintext-only
// Responses representation while leaving the retained provider item untouched.
func PrepareReasoningWithoutEncryptedContent(item ResponseItem) (ResponseItem, error) {
	if item.Type != ResponseItemTypeReasoning || len(item.VerbatimReasoning) == 0 {
		return ResponseItem{}, errors.New("plaintext reasoning projection requires verbatim reasoning content")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(item.Raw, &fields); err != nil {
		return ResponseItem{}, fmt.Errorf("decode retained reasoning item: %w", err)
	}
	if fields == nil {
		return ResponseItem{}, errors.New("retained reasoning item must be a JSON object")
	}
	delete(fields, "encrypted_content")
	raw, err := json.Marshal(fields)
	if err != nil {
		return ResponseItem{}, fmt.Errorf("encode plaintext reasoning item: %w", err)
	}
	item.Raw = raw
	item.EncryptedContent = nil
	return item, nil
}

func responsesInputRawForResponseItem(item ResponseItem) (json.RawMessage, bool) {
	switch item.Type {
	case ResponseItemTypeConfigurationUpdate:
		if item.ConfigurationEffort == nil || *item.ConfigurationEffort == "" {
			return nil, false
		}
		return marshalResponsesInputRaw(responses.ResponseConfigurationUpdateItemParam{
			Reasoning: responses.ResponseConfigurationUpdateItemParamReasoning{
				Effort: shared.ReasoningEffort(*item.ConfigurationEffort),
			},
		})
	case ResponseItemTypeMessage:
		return responsesMessageInputRaw(item)
	case ResponseItemTypeFunctionCall:
		callID, present := textutil.FirstOptionalTrimmed(item.CallID, item.ID)
		arguments := strings.TrimSpace(string(item.Arguments))
		if !present || arguments == "" {
			return nil, false
		}
		name, _ := textutil.OptionalTrimmed(item.Name)
		return marshalResponsesInputRaw(responsesFunctionCallRaw{
			Type:      string(ResponseItemTypeFunctionCall),
			CallID:    callID,
			Name:      name,
			Arguments: arguments,
		})
	case ResponseItemTypeFunctionCallOutput:
		callID, present := textutil.OptionalTrimmed(item.CallID)
		if !present {
			return nil, false
		}
		raw, err := openaiwire.NewFunctionCallOutput(callID, item.Output)
		if err != nil {
			return nil, false
		}
		return raw.Bytes(), true
	case ResponseItemTypeCustomToolCall:
		callID, present := textutil.FirstOptionalTrimmed(item.CallID, item.ID)
		if !present {
			return nil, false
		}
		name, _ := textutil.OptionalTrimmed(item.Name)
		input, _ := textutil.OptionalExact(item.CustomInput)
		return marshalResponsesInputRaw(responsesCustomToolCallRaw{
			Type:   string(ResponseItemTypeCustomToolCall),
			ID:     item.ID,
			CallID: callID,
			Name:   name,
			Input:  input,
		})
	case ResponseItemTypeCustomToolOutput:
		callID, present := textutil.OptionalTrimmed(item.CallID)
		if !present {
			return nil, false
		}
		raw, err := openaiwire.NewCustomToolOutput(callID, item.Output)
		if err != nil {
			return nil, false
		}
		return raw.Bytes(), true
	case ResponseItemTypeReasoning:
		id, present := textutil.OptionalTrimmed(item.ID)
		if !present {
			return nil, false
		}
		summary := make([]responsesReasoningSummaryRaw, 0, len(item.ReasoningSummary))
		for _, entry := range item.ReasoningSummary {
			text := strings.TrimSpace(entry.Text)
			if text == "" {
				continue
			}
			summary = append(summary, responsesReasoningSummaryRaw{Type: "summary_text", Text: text})
		}
		encrypted, _ := textutil.OptionalTrimmed(item.EncryptedContent)
		return marshalResponsesInputRaw(responsesReasoningRaw{
			Type:             string(ResponseItemTypeReasoning),
			ID:               id,
			Summary:          summary,
			EncryptedContent: encrypted,
		})
	case ResponseItemTypeCompaction:
		encrypted, present := textutil.OptionalTrimmed(item.EncryptedContent)
		if !present {
			return nil, false
		}
		id, _ := textutil.OptionalTrimmed(item.ID)
		return marshalResponsesInputRaw(responsesCompactionRaw{
			Type:             string(ResponseItemTypeCompaction),
			ID:               id,
			EncryptedContent: encrypted,
		})
	default:
		return nil, false
	}
}

func responsesMessageInputRaw(item ResponseItem) (json.RawMessage, bool) {
	text, present := textutil.OptionalExact(item.Content)
	if !present {
		return nil, false
	}
	if item.MessageType != nil && *item.MessageType == MessageTypeCompactionSummary {
		text = prompts.CompactionSummaryPrefix + "\n\n" + strings.TrimSpace(text)
	}
	role := ""
	if item.Role != nil {
		role = strings.TrimSpace(string(*item.Role))
	}
	blankFinal := transcript.IsBlankAssistantFinal(transcript.AssistantFinalCandidate{
		IsAssistant:    role == string(RoleAssistant),
		IsFinal:        item.Phase != nil && *item.Phase == MessagePhaseFinal,
		HasMessageType: item.MessageType != nil,
		Content:        textutil.Value(text),
	})
	if strings.TrimSpace(text) == "" && !blankFinal {
		return nil, false
	}
	if role == string(RoleAssistant) {
		content := []responsesOutputTextContentRaw{{
			Type:        "output_text",
			Text:        text,
			Annotations: []any{},
		}}
		raw := responsesInputMessageRaw{
			Type:    "message",
			Role:    string(RoleAssistant),
			Content: content,
			Status:  "completed",
		}
		if item.Phase != nil {
			raw.Phase = string(*item.Phase)
		}
		return marshalResponsesInputRaw(raw)
	}
	switch role {
	case string(RoleSystem), string(RoleDeveloper), string(RoleUser):
	default:
		role = string(RoleUser)
	}
	return marshalResponsesInputRaw(responsesInputMessageRaw{
		Type:    "message",
		Role:    role,
		Content: []responsesInputTextContentRaw{{Type: "input_text", Text: text}},
	})
}

func promotedResponsesViewImageFileItems(item ResponseItem) ([]ResponseItem, bool) {
	name, hasName := textutil.OptionalTrimmed(item.Name)
	if item.Type != ResponseItemTypeFunctionCallOutput ||
		!hasName ||
		name != string(toolspec.ToolViewImage) {
		return nil, false
	}
	callID, present := textutil.OptionalTrimmed(item.CallID)
	if !present {
		return nil, false
	}
	content, ok := openaiwire.InputContentItems(item.Output)
	if !ok {
		return nil, false
	}
	promotedRaw, promoted := promotedResponsesInputMessageRaw(content)
	if !promoted {
		return nil, false
	}
	promotedOutput, err := openaiwire.NewFunctionCallOutput(callID, json.RawMessage(`"attached file content"`))
	if err != nil {
		return nil, false
	}
	item.Raw = promotedOutput.Bytes()
	return []ResponseItem{
		item,
		{
			Type:         ResponseItemTypeOther,
			Name:         textutil.Value(string(toolspec.ToolViewImage)),
			CallID:       textutil.Value(callID),
			Raw:          promotedRaw,
			LinkedCallID: textutil.Value(callID),
			LinkKind:     textutil.Value(ResponseItemLinkToolOutputAttachment),
		},
	}, true
}

func optionalTrimmedPointer[T ~string](value *T) *string {
	trimmed, present := textutil.OptionalTrimmed(value)
	if !present {
		return nil
	}
	return &trimmed
}

func optionalFirstTrimmedPointer[T ~string](values ...*T) *string {
	trimmed, present := textutil.FirstOptionalTrimmed(values...)
	if !present {
		return nil
	}
	return &trimmed
}

func promotedResponsesInputMessageRaw(content []openaiwire.InputContent) (json.RawMessage, bool) {
	if len(content) == 0 {
		return nil, false
	}
	hasInputFile := false
	for _, item := range content {
		if item.Type == "input_file" {
			hasInputFile = true
			break
		}
	}
	if !hasInputFile {
		return nil, false
	}
	return marshalResponsesInputRaw(responsesInputMessageRaw{
		Type:    "message",
		Role:    string(RoleUser),
		Content: content,
	})
}

func marshalResponsesInputRaw(value any) (json.RawMessage, bool) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, false
	}
	return bytes.TrimSpace(buf.Bytes()), true
}
