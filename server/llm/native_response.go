package llm

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"core/server/sessionstore"
	"core/shared/modelcontract"
	"core/shared/textutil"

	"github.com/openai/openai-go/v3/responses"
)

// NativeResponse owns immutable accepted output. Presentation is derived once;
// its prepared items retain the original bytes, independent of local phase/UI.
type NativeResponse struct {
	body         session.NativeResponseBody
	items        []ResponseItem
	displayItems []ResponseItem
}

func (n *NativeResponse) Record() *session.NativeResponseBody {
	if n == nil {
		return nil
	}
	return n.body.Clone()
}

// PresentationItems changes only local display text, never prepared native input.
func (n *NativeResponse) PresentationItems() []ResponseItem {
	return CloneResponseItems(n.displayItems)
}

// Takes ownership of body. Parsed items can share arguments with tool calls
// returned to the caller, so freeze them before deriving either view.
func newNativeResponse(body session.NativeResponseBody, items []ResponseItem, policy responsesPolicy) (*NativeResponse, error) {
	n := &NativeResponse{body: body, items: CloneResponseItems(items)}
	display := slices.Clone(n.items)
	for i := range display {
		if display[i].Type == ResponseItemTypeReasoning {
			display[i].ReasoningSummary = policy.reasoningEntries(display[i].ReasoningSummary)
		}
	}
	seen := make(map[int64]struct{}, len(n.body.AssistantPresentation))
	for _, fact := range n.body.AssistantPresentation {
		if _, duplicate := seen[fact.OutputIndex]; duplicate {
			return nil, fmt.Errorf("duplicate native assistant presentation coordinate")
		}
		seen[fact.OutputIndex] = struct{}{}
		if fact.OutputIndex < 0 || fact.OutputIndex >= int64(len(display)) {
			return nil, fmt.Errorf("invalid native assistant presentation source")
		}
		source := &display[fact.OutputIndex]
		if source.Type != ResponseItemTypeMessage || source.Content == nil || fact.LeadingBytes < 0 || fact.LeadingBytes > len(*source.Content) ||
			(fact.LeadingBytes == 0 && len(fact.TrailingWhitespace) == 0) || strings.TrimSpace(string(fact.TrailingWhitespace)) != "" {
			return nil, fmt.Errorf("invalid native assistant presentation source")
		}
		text := *source.Content
		if fact.LeadingBytes > 0 && len(text)-len(strings.TrimLeftFunc(text, unicode.IsSpace)) != fact.LeadingBytes {
			return nil, fmt.Errorf("invalid native assistant whitespace offset")
		}
		source.Content = textutil.Value(text[fact.LeadingBytes:] + string(fact.TrailingWhitespace))
	}
	n.displayItems = display
	n.applyReasoningType()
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

func (n *NativeResponse) ReasoningPresentation() []session.NativeReasoningPresentation {
	presentation := session.CloneNativeReasoningPresentation(n.body.ReasoningPresentation)
	for index := range presentation {
		presentation[index].OutputIndex = n.items[presentation[index].OutputIndex].OutputIndex
	}
	return presentation
}

func (n *NativeResponse) WithReasoningType(typ *modelcontract.ReasoningType) *NativeResponse {
	cloned := *n
	if textutil.EqualOptional(n.body.ReasoningType, typ) {
		return &cloned
	}
	cloned.body.ReasoningType = textutil.Pointer(typ)
	cloned.items = slices.Clone(n.items)
	cloned.applyReasoningType()
	return &cloned
}

// Only replace the top-level attribution. Nested values are shared by
// immutable versions of the same accepted response.
func (n *NativeResponse) applyReasoningType() {
	for i := range n.items {
		item := &n.items[i]
		if item.Type == ResponseItemTypeReasoning || item.Type == ResponseItemTypeCompaction {
			itemType := n.body.ReasoningType
			if item.EncryptedContent == nil {
				itemType = textutil.Value(modelcontract.ReasoningTypeUnencrypted)
			}
			item.Attribution = &modelcontract.ReasoningAttribution{Type: itemType}
		}
	}
}

func MessageFromNativeResponse(body session.NativeResponseBody) (Message, error) {
	var policy responsesPolicy
	switch body.Format {
	case session.NativeResponseOpenAI:
		policy = openAIResponsesPolicy{}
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
	items, text, _, phase, calls, _, reasoning, err := parseOutputItems(output, policy)
	if err != nil {
		return Message{}, err
	}
	coordinates := make(map[[2]int64]struct{})
	for _, item := range items {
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
	projected, err := responseFromResponses(ResponsesResponse{
		AssistantText: text, ProviderPhase: phase, ToolCalls: calls, ReasoningItems: reasoning,
	})
	if err != nil {
		return Message{}, err
	}
	native, err := newNativeResponse(*body.Clone(), items, policy)
	if err != nil {
		return Message{}, err
	}
	projected.Assistant.NativeResponse = native
	for i := range projected.Assistant.ReasoningItems {
		projected.Assistant.ReasoningItems[i].Attribution = &modelcontract.ReasoningAttribution{Type: textutil.Pointer(body.ReasoningType)}
	}
	return projected.Assistant, nil
}
