package llm

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"core/server/sessionstore"
	"core/shared/modelcontract"
	"core/shared/runtimeids"
	"core/shared/textutil"

	"github.com/openai/openai-go/v3/responses"
)

// NativeResponse owns immutable accepted output in finalization order.
type NativeResponse struct {
	body      session.NativeResponseBody
	items     []ResponseItem
	summaries map[int][]ReasoningEntry
}

func (n *NativeResponse) Record() *session.NativeResponseBody {
	if n == nil {
		return nil
	}
	return textutil.Value(n.body.Clone())
}

type PresentationItem struct {
	Type             ResponseItemType
	OutputIndex      int64
	Phase            *MessagePhase
	Content          *string
	CallID           *string
	ReasoningSummary []PresentedReasoning
}

type PresentedReasoning struct {
	Text         string
	ItemIdentity *ReasoningItemIdentity
	KentTraceID  *runtimeids.ReasoningTraceID
	DurationMs   *int64
}

func (n *NativeResponse) PresentationItems() []PresentationItem {
	facts := make(map[reasoningCoordinate]session.NativeReasoningPresentation, len(n.body.ReasoningPresentation))
	for _, fact := range n.body.ReasoningPresentation {
		facts[reasoningCoordinate{output: fact.OutputIndex, part: fact.PartIndex}] = fact
	}
	display := make([]PresentationItem, len(n.items))
	for i, item := range n.items {
		view := &display[i]
		view.Type, view.OutputIndex = item.Type, item.OutputIndex
		switch item.Type {
		case ResponseItemTypeReasoning:
			for _, entry := range n.summaries[i] {
				fact := facts[reasoningCoordinate{output: int64(i), part: *entry.SourceCoordinate.PartIndex}]
				view.ReasoningSummary = append(view.ReasoningSummary, PresentedReasoning{
					Text:         entry.Text,
					ItemIdentity: CloneReasoningItemIdentity(entry.ItemIdentity),
					KentTraceID:  textutil.Pointer(fact.KentTraceID),
					DurationMs:   textutil.Pointer(fact.DurationMs),
				})
			}
		case ResponseItemTypeMessage:
			view.Phase = textutil.Pointer(item.Phase)
			view.Content = textutil.Pointer(item.Content)
		default:
			id := item.CallID
			if id == nil {
				id = item.ID
			}
			view.CallID = textutil.Pointer(id)
		}
	}
	for _, fact := range n.body.AssistantPresentation {
		source := &display[fact.OutputIndex]
		source.Content = textutil.Value((*source.Content)[fact.LeadingBytes:] + string(fact.TrailingWhitespace))
	}
	return display
}

func newNativeResponse(body session.NativeResponseBody, items []ResponseItem, policy responsesPolicy) (*NativeResponse, error) {
	seen := make(map[int64]struct{}, len(body.AssistantPresentation))
	for _, fact := range body.AssistantPresentation {
		if _, duplicate := seen[fact.OutputIndex]; duplicate {
			return nil, fmt.Errorf("duplicate native assistant presentation coordinate")
		}
		seen[fact.OutputIndex] = struct{}{}
		if fact.OutputIndex < 0 || fact.OutputIndex >= int64(len(items)) {
			return nil, fmt.Errorf("invalid native assistant presentation coordinate")
		}
		source := &items[fact.OutputIndex]
		if source.Type != ResponseItemTypeMessage || source.Content == nil || fact.LeadingBytes < 0 || fact.LeadingBytes > len(*source.Content) ||
			(fact.LeadingBytes == 0 && len(fact.TrailingWhitespace) == 0) || strings.TrimSpace(string(fact.TrailingWhitespace)) != "" {
			return nil, fmt.Errorf("invalid native assistant presentation source")
		}
		text := *source.Content
		if fact.LeadingBytes > 0 && len(text)-len(strings.TrimLeftFunc(text, unicode.IsSpace)) != fact.LeadingBytes {
			return nil, fmt.Errorf("invalid native assistant whitespace offset")
		}
	}
	n := &NativeResponse{body: body, items: items, summaries: make(map[int][]ReasoningEntry)}
	for i, item := range items {
		if len(item.ReasoningSummary) > 0 {
			n.summaries[i] = policy.reasoningEntries(item.ReasoningSummary)
		}
	}
	return n, nil
}

// Presentation facts are stored at item positions; callers identify live stream sources.
func (n *NativeResponse) WithReasoningPresentation(presentation []session.NativeReasoningPresentation) (*NativeResponse, error) {
	cloned := *n
	cloned.body.ReasoningPresentation = session.CloneNativeReasoningPresentation(presentation)
	if len(presentation) == 0 {
		return &cloned, nil
	}
	positions := make(map[int64]int64, len(n.items))
	for index, item := range n.items {
		positions[item.OutputIndex] = int64(index)
	}
	for index := range cloned.body.ReasoningPresentation {
		fact := &cloned.body.ReasoningPresentation[index]
		position, exists := positions[fact.OutputIndex]
		if !exists {
			return nil, fmt.Errorf("native reasoning presentation has no output source %d", fact.OutputIndex)
		}
		fact.OutputIndex = position
	}
	return &cloned, nil
}

func (n *NativeResponse) ReasoningEntries() []ReasoningEntry {
	var entries []ReasoningEntry
	for _, item := range n.items {
		entries = appendReasoningEntries(entries, item.ReasoningSummary)
	}
	return entries
}

func (n *NativeResponse) WithReasoningType(typ *modelcontract.ReasoningType) *NativeResponse {
	copy := *n
	cloned := &copy
	cloned.items = slices.Clone(n.items)
	cloned.body.ReasoningType = textutil.Pointer(typ)
	for i := range cloned.items {
		item := &cloned.items[i]
		if item.Type == ResponseItemTypeReasoning || item.Type == ResponseItemTypeCompaction {
			itemType := textutil.Pointer(typ)
			if item.EncryptedContent == nil {
				itemType = textutil.Value(modelcontract.ReasoningTypeUnencrypted)
			}
			item.Attribution = &modelcontract.ReasoningAttribution{Type: itemType}
		}
	}
	return cloned
}

func savedPlaintextReasoning(body session.NativeResponseBody) bool {
	if body.ReasoningType != nil {
		return *body.ReasoningType == modelcontract.ReasoningTypeUnencrypted
	}
	for _, raw := range body.Items {
		var item struct {
			Type    ResponseItemType  `json:"type"`
			Content []json.RawMessage `json:"content"`
		}
		if json.Unmarshal(raw, &item) != nil {
			continue
		}
		if item.Type == ResponseItemTypeReasoning && len(item.Content) > 0 {
			return true
		}
	}
	return false
}

func MessageFromNativeResponse(body session.NativeResponseBody) (Message, error) {
	var policy responsesPolicy
	switch body.Format {
	case session.NativeResponseOpenAI:
		policy = openAIResponsesPolicy{showPlaintextReasoning: savedPlaintextReasoning(body)}
	case session.NativeResponseGrok:
		policy = grokResponsesPolicy{}
	default:
		return Message{}, fmt.Errorf("unknown native response format %q", body.Format)
	}
	output := make([]responses.ResponseOutputItemUnion, len(body.Items))
	for i, raw := range body.Items {
		if err := json.Unmarshal(raw, &output[i]); err != nil {
			return Message{}, fmt.Errorf("decode native response item %d: %w", i, err)
		}
	}
	parsed, err := parseOutputItems(output, policy)
	if err != nil {
		return Message{}, err
	}
	coordinates := make(map[[2]int64]struct{})
	for _, item := range parsed.CanonicalItems {
		for _, summary := range item.ReasoningSummary {
			coordinates[[2]int64{item.OutputIndex, *summary.SourceCoordinate.PartIndex}] = struct{}{}
		}
	}
	for _, presentation := range body.ReasoningPresentation {
		key := [2]int64{presentation.OutputIndex, presentation.PartIndex}
		if _, exists := coordinates[key]; !exists {
			return Message{}, fmt.Errorf("native reasoning presentation has no unique summary source")
		}
		delete(coordinates, key)
	}
	assistant := resolveAssistantOutput(parsed.AssistantSegments)
	projected, err := responseFromResponses(ResponsesResponse{
		AssistantText: assistant.Content, ProviderPhase: assistant.ProviderPhase, ToolCalls: parsed.ToolCalls, ReasoningItems: parsed.ReasoningItems,
	})
	if err != nil {
		return Message{}, err
	}
	native, err := newNativeResponse(body, parsed.CanonicalItems, policy)
	if err != nil {
		return Message{}, err
	}
	native.body = body.Clone()
	projected.Assistant.NativeResponse = native.WithReasoningType(body.ReasoningType)
	for i := range projected.Assistant.ReasoningItems {
		projected.Assistant.ReasoningItems[i].Attribution = &modelcontract.ReasoningAttribution{Type: textutil.Pointer(body.ReasoningType)}
	}
	return projected.Assistant, nil
}
