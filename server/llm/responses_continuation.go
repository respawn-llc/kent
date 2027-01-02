package llm

import (
	"bytes"
	"encoding/json"

	"core/shared/textutil"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
)

// One completed response on one live socket. Only the original input has
// passed the request serializer. Native output must match too, but is new as
// input on the next turn. All bytes here are private to the transport.
type responsesContinuation struct {
	responseID           string
	items                []json.RawMessage
	validatedInputs      int
	settings             []byte
	compactionGeneration *int
}

// Runtime binds the committed generation for every provider. A replacement
// can retain the entire previous input, including its exact bytes.
func (request Request) compactionGeneration() *int {
	if request.CodexDispatch == nil {
		return nil
	}
	return textutil.Value(request.CodexDispatch.facts.CompactionGeneration)
}

func (prior *responsesContinuation) matches(items []ResponseItem, settings []byte, generation *int) bool {
	if prior == nil || !textutil.EqualOptional(generation, prior.compactionGeneration) || len(items) < len(prior.items) || !bytes.Equal(settings, prior.settings) {
		return false
	}
	for i, raw := range prior.items {
		if !bytes.Equal(items[i].Raw, raw) {
			return false
		}
	}
	return true
}

// Prepare the effective SDK controls separately from the input. Turn metadata
// is attached per frame after this comparison and never enters the checkpoint.
func (prior *responsesContinuation) prepareCreate(request Request, preparation responsesDispatchPreparation) (responses.ResponsesClientEventResponseCreateParam, *responsesContinuation, error) {
	var create responses.ResponsesClientEventResponseCreateParam
	settings, err := json.Marshal(preparation.payload)
	if err != nil {
		return create, nil, err
	}
	if err := json.Unmarshal(settings, &create); err != nil {
		return create, nil, err
	}
	next := &responsesContinuation{
		settings:             settings,
		items:                make([]json.RawMessage, len(request.Items), len(request.Items)+1),
		validatedInputs:      len(request.Items),
		compactionGeneration: request.compactionGeneration(),
	}
	validated, start := 0, 0
	if prior.matches(request.Items, settings, next.compactionGeneration) {
		validated, start = prior.validatedInputs, len(prior.items)
		copy(next.items, prior.items[:validated])
		create.PreviousResponseID = param.NewOpt(prior.responseID)
		if _, grok := preparation.variant.ResponsesPolicy.(grokResponsesPolicy); grok {
			// xAI retains instructions with the response and rejects them
			// alongside previous_response_id. Settings still compare above.
			create.Instructions = param.Opt[string]{}
		}
	}
	input, err := buildResponsesInputFrom(request.Items, validated, next.items)
	if err != nil {
		return create, nil, err
	}
	// Valid JSON can exceed the nesting limit inside an input envelope.
	// Preflight only previously unseen items, before touching the connection.
	delta := responses.ResponseNewParamsInputUnion{OfInputItemList: input}
	if _, err := json.Marshal(responses.ResponseNewParams{Input: delta}); err != nil {
		return create, nil, err
	}
	wire := responses.ResponseInputParam(input[start-validated:])
	create.Input = responses.ResponsesClientEventResponseCreateInputUnionParam{OfResponse: &wire}
	return create, next, nil
}
