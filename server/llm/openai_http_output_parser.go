package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"core/shared/runtimeids"
	"core/shared/textutil"

	"github.com/openai/openai-go/v3/responses"
)

type parsedResponseOutput struct {
	CanonicalItems    []ResponseItem
	AssistantSegments []assistantOutputSegment
	ToolCalls         []ToolCall
	Reasoning         []ReasoningEntry
	ReasoningItems    []ReasoningItem
	HostedSearches    []responses.ResponseFunctionWebSearch
}

func parseOutputItems(items []responses.ResponseOutputItemUnion, policy responsesPolicy) (parsedResponseOutput, error) {
	parsed := parsedResponseOutput{CanonicalItems: make([]ResponseItem, 0, len(items))}
	for index, item := range items {
		if err := parsed.add(item, int64(index), policy); err != nil {
			return parsedResponseOutput{}, err
		}
	}
	return parsed, nil
}

func (p *parsedResponseOutput) add(item responses.ResponseOutputItemUnion, index int64, policy responsesPolicy) error {
	source := ResponseItem{OutputIndex: index, Raw: json.RawMessage(item.RawJSON())}
	switch item.Type {
	case "message":
		return p.addMessage(item, source)
	case "function_call":
		call := item.AsFunctionCall()
		source.Type = ResponseItemTypeFunctionCall
		p.addCall(source, call.ID, call.CallID, call.Name, call.Arguments)
	case "custom_tool_call":
		if !policy.isHostedCustomToolCall(item.CallID) {
			call := item.AsCustomToolCall()
			source.Type = ResponseItemTypeCustomToolCall
			p.addCall(source, call.ID, call.CallID, call.Name, call.Input)
			return nil
		}
		fallthrough
	default:
		if json.Valid(source.Raw) {
			if item.Type == "web_search_call" {
				p.HostedSearches = append(p.HostedSearches, item.AsWebSearchCall())
			}
			source.Type = ResponseItemTypeOther
			source.ID = textutil.OptionalExactString(item.ID)
			p.CanonicalItems = append(p.CanonicalItems, source)
		}
	case "reasoning":
		p.addReasoning(item, source, policy)
	case "compaction":
		compaction := item.AsCompaction()
		source.Type = ResponseItemTypeCompaction
		source.ID = textutil.OptionalTrimmedString(compaction.ID)
		source.EncryptedContent = textutil.OptionalTrimmedString(compaction.EncryptedContent)
		p.CanonicalItems = append(p.CanonicalItems, source)
	}
	return nil
}

func decodeProviderPhase(raw string) (*ProviderPhase, error) {
	var envelope struct {
		Phase *MessagePhase `json:"phase"`
	}
	if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
		return nil, fmt.Errorf("decode assistant phase: %w", err)
	}
	if envelope.Phase == nil {
		return AbsentProviderPhase(), nil
	}
	switch *envelope.Phase {
	case MessagePhaseCommentary:
		return CommentaryProviderPhase(), nil
	case MessagePhaseFinal:
		return FinalProviderPhase(), nil
	default:
		return nil, fmt.Errorf("assistant phase has unsupported value %q", *envelope.Phase)
	}
}

func (p *parsedResponseOutput) addMessage(item responses.ResponseOutputItemUnion, source ResponseItem) error {
	providerPhase, err := decodeProviderPhase(item.RawJSON())
	if err != nil {
		return err
	}
	role := Role(strings.TrimSpace(string(item.Role)))
	if role == "" {
		role = RoleAssistant
	}
	textParts := make([]string, 0, len(item.Content))
	for _, part := range item.Content {
		if part.Type == "output_text" || part.Type == "text" || part.Type == "input_text" {
			textParts = append(textParts, part.Text)
		}
	}
	text := strings.Join(textParts, "")
	phase := providerPhaseProjection(providerPhase)
	content, err := resolveOpenAIMessageContent(item, role, phase, text)
	if err != nil {
		return err
	}
	source.Type = ResponseItemTypeMessage
	source.Role = textutil.Value(role)
	source.Phase = providerPhase.Value()
	source.ID = textutil.OptionalExactString(item.ID)
	source.Content = content
	p.CanonicalItems = append(p.CanonicalItems, source)
	if role == RoleAssistant {
		p.AssistantSegments = append(p.AssistantSegments, assistantOutputSegment{
			OutputIndex:   source.OutputIndex,
			Text:          text,
			Content:       textutil.Pointer(content),
			ProviderPhase: providerPhase,
		})
	}
	return nil
}

func resolveOpenAIMessageContent(item responses.ResponseOutputItemUnion, role Role, phase MessagePhase, text string) (*string, error) {
	raw := strings.TrimSpace(item.JSON.Content.Raw())
	if raw == "" || raw == "null" {
		return nil, nil
	}
	if !item.JSON.Content.Valid() {
		return nil, fmt.Errorf("decode assistant content: provider content field has invalid JSON type")
	}
	var parts []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &parts); err != nil {
		return nil, fmt.Errorf("decode assistant content: %w", err)
	}
	hasTextPart, err := hasExplicitOpenAITextPart(parts)
	if err != nil {
		return nil, err
	}
	if len(parts) > 0 && !hasTextPart {
		return nil, nil
	}
	return resolveAssistantContent(role, phase, textutil.Value(text)), nil
}

func hasExplicitOpenAITextPart(parts []json.RawMessage) (bool, error) {
	for _, rawPart := range parts {
		var part struct {
			Type string          `json:"type"`
			Text json.RawMessage `json:"text"`
		}
		if err := json.Unmarshal(rawPart, &part); err != nil {
			return false, fmt.Errorf("decode assistant content part: %w", err)
		}
		if part.Type != "output_text" && part.Type != "text" && part.Type != "input_text" {
			continue
		}
		rawText := strings.TrimSpace(string(part.Text))
		if rawText == "" || rawText == "null" {
			continue
		}
		var text string
		if err := json.Unmarshal(part.Text, &text); err != nil {
			return false, fmt.Errorf("decode assistant text part: expected string: %w", err)
		}
		return true, nil
	}
	return false, nil
}

func (p *parsedResponseOutput) addCall(source ResponseItem, id, callID, name, input string) {
	callID = textutil.FirstNonEmpty(strings.TrimSpace(callID), strings.TrimSpace(id))
	if callID == "" && strings.TrimSpace(name) == "" {
		return
	}
	source.ID = textutil.OptionalTrimmedString(id)
	source.CallID = textutil.OptionalTrimmedString(callID)
	source.Name = textutil.OptionalExactString(name)
	call := ToolCall{
		ID:          runtimeids.ToolCallID(callID),
		Name:        name,
		Input:       normalizeToolInput(input),
		OutputIndex: textutil.Value(source.OutputIndex),
		Custom:      source.Type == ResponseItemTypeCustomToolCall,
	}
	if call.Custom {
		source.CustomInput = textutil.OptionalExactString(input)
		call.CustomInput = textutil.Pointer(source.CustomInput)
	} else {
		source.Arguments = bytes.Clone(call.Input)
	}
	p.CanonicalItems = append(p.CanonicalItems, source)
	p.ToolCalls = append(p.ToolCalls, call)
}

func (p *parsedResponseOutput) addReasoning(item responses.ResponseOutputItemUnion, source ResponseItem, policy responsesPolicy) {
	reasoningItem := item.AsReasoning()
	source.Type = ResponseItemTypeReasoning
	source.ID = textutil.OptionalTrimmedString(reasoningItem.ID)
	source.VerbatimReasoning = verbatimReasoningFromContent(reasoningItem.Content)
	source.EncryptedContent = textutil.OptionalTrimmedString(reasoningItem.EncryptedContent)
	for summaryIndex, summary := range reasoningItem.Summary {
		if strings.TrimSpace(summary.Text) == "" {
			continue
		}
		index := int64(summaryIndex)
		var identity *ReasoningItemIdentity
		if source.ID != nil {
			identity = &ReasoningItemIdentity{ItemID: *source.ID, PartIndex: &index}
		}
		entry := ReasoningEntry{
			Role: textutil.Value(reasoningRoleSummary),
			Text: summary.Text,
			SourceCoordinate: &ReasoningSourceCoordinate{
				OutputIndex: textutil.Value(source.OutputIndex),
				PartIndex:   textutil.Value(index),
			},
			ItemIdentity: identity,
		}
		source.ReasoningSummary = append(source.ReasoningSummary, entry)
	}
	if len(source.ReasoningSummary) == 0 && policy != nil && policy.plaintextReasoning() {
		for partIndex, text := range source.VerbatimReasoning {
			if strings.TrimSpace(text) == "" {
				continue
			}
			index := int64(partIndex)
			var identity *ReasoningItemIdentity
			if source.ID != nil {
				identity = &ReasoningItemIdentity{ItemID: *source.ID, PartIndex: &index}
			}
			source.ReasoningSummary = append(source.ReasoningSummary, ReasoningEntry{
				Role: textutil.Value(reasoningRoleSummary),
				Text: text,
				SourceCoordinate: &ReasoningSourceCoordinate{
					OutputIndex: textutil.Value(source.OutputIndex),
					PartIndex:   textutil.Value(index),
				},
				ItemIdentity: identity,
			})
		}
	}
	p.CanonicalItems = append(p.CanonicalItems, source)
	p.Reasoning = append(p.Reasoning, source.ReasoningSummary...)
	if encrypted, ok := source.EncryptedReasoning(); ok {
		p.ReasoningItems = append(p.ReasoningItems, encrypted)
	}
}

type assistantOutputSegment struct {
	Text          string
	Content       *string
	ProviderPhase *ProviderPhase
	OutputIndex   int64
}

type assistantOutput struct {
	Content       *string
	ProviderPhase *ProviderPhase
	OutputIndex   *int64
}

func resolveAssistantOutput(segments []assistantOutputSegment) assistantOutput {
	if len(segments) == 0 {
		return assistantOutput{ProviderPhase: AbsentProviderPhase()}
	}
	start := len(segments) - 1
	last := segments[start]
	if phase := last.ProviderPhase.Value(); phase != nil {
		for start > 0 && segments[start-1].ProviderPhase.Is(*phase) {
			start--
		}
	}
	out := assistantOutput{ProviderPhase: last.ProviderPhase, OutputIndex: textutil.Value(segments[start].OutputIndex)}
	if start == len(segments)-1 {
		out.Content = textutil.Pointer(last.Content)
		return out
	}
	var text strings.Builder
	for _, segment := range segments[start:] {
		text.WriteString(segment.Text)
		if segment.Content != nil {
			out.Content = segment.Content
		}
	}
	if out.Content != nil {
		out.Content = textutil.Value(text.String())
	}
	return out
}
