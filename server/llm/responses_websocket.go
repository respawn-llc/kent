package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"core/shared/textutil"
	"github.com/openai/openai-go/v3/packages/param"
	sdkwebsocket "github.com/openai/openai-go/v3/packages/websocket"
	"github.com/openai/openai-go/v3/responses"
)

const (
	responsesSocketMessageBytes   = 256 << 20
	responsesSocketBufferedBytes  = 64 << 20
	responsesSocketBufferedEvents = 1600
)

type responsesSocketEvent struct {
	kind   string
	data   []byte
	status *int
}

// The SDK reader outlives each generation. Its I/O deadline can expire while
// the generation still has time to retry on a fresh socket.
type responsesSocketReadTimeout struct{ cause error }

func (e *responsesSocketReadTimeout) Error() string { return e.cause.Error() }
func (e *responsesSocketReadTimeout) Unwrap() error { return e.cause }

func decodeResponsesSocketEvent(data []byte) (responsesSocketEvent, error) {
	var envelope struct {
		Type   json.RawMessage `json:"type"`
		Error  json.RawMessage `json:"error"`
		Status *int            `json:"status"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return responsesSocketEvent{}, err
	}
	var kind string
	if len(envelope.Type) != 0 {
		if err := json.Unmarshal(envelope.Type, &kind); err != nil {
			return responsesSocketEvent{}, err
		}
		if kind == "" {
			return responsesSocketEvent{}, fmt.Errorf("Responses websocket event has an empty type")
		}
	} else {
		var failure map[string]json.RawMessage
		if err := json.Unmarshal(envelope.Error, &failure); err != nil || failure == nil {
			return responsesSocketEvent{}, fmt.Errorf("Responses websocket event has no type or structured error")
		}
		kind = "error"
	}
	return responsesSocketEvent{kind: kind, data: data, status: envelope.Status}, nil
}

type responsesGenerationSocket struct {
	*sdkwebsocket.Connection[responsesSocketEvent]
	sessionID  string
	mode       OpenAIAuthMode
	checkpoint *responsesContinuation
}

type responsesContinuation struct {
	responseID           string
	items                []json.RawMessage
	settings             *responsesCreateSettings
	validatedInputs      int
	compactionGeneration int
}

// Input, previous response ID and turn metadata never enter these controls.
// They are applied to a fresh event copy for each send.
type responsesCreateSettings struct {
	builder responsesRequestPayloadBuilder
	mode    OpenAIAuthMode
	source  responsesPayloadControls
	payload responses.ResponseNewParams
	encoded []byte
	event   responses.ResponsesClientEventResponseCreateParam
}

func (b responsesRequestPayloadBuilder) sameControls(other responsesRequestPayloadBuilder) bool {
	if !textutil.EqualOptional(b.capabilities.ReasoningType, other.capabilities.ReasoningType) {
		return false
	}
	// Compare the optional value above, independently of its allocation.
	b.capabilities.ReasoningType = other.capabilities.ReasoningType
	return b == other
}

func (s *responsesCreateSettings) prepare(builder responsesRequestPayloadBuilder, request ResponsesRequest, mode OpenAIAuthMode) (*responsesCreateSettings, bool, error) {
	var previous *RequestDeclarations
	if s != nil {
		previous = s.source.RequestDeclarations
	}
	source := request.payloadControls(previous)
	if s != nil && source == s.source && mode == s.mode && builder.sameControls(s.builder) {
		return s, true, nil
	}
	payload, err := builder.buildControls(source, mode)
	if err != nil {
		return nil, false, err
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, false, err
	}
	builder.capabilities.ReasoningType = textutil.Pointer(builder.capabilities.ReasoningType)
	next := &responsesCreateSettings{source: source, builder: builder, mode: mode, payload: payload, encoded: encoded}
	// A declared change may be ignored by this adapter. Compare the effective
	// SDK controls before deciding whether the response chain can continue.
	if s != nil && bytes.Equal(s.encoded, encoded) {
		next.event = s.event
		return next, true, nil
	}
	if err := json.Unmarshal(encoded, &next.event); err != nil {
		return nil, false, err
	}
	return next, false, nil
}

func (t *HTTPTransport) Close() error {
	if t.socketGate == nil {
		return nil
	}
	if err := t.socketGate.Acquire(context.Background(), 1); err != nil {
		return err
	}
	defer t.socketGate.Release(1)
	if t.socket == nil {
		return nil
	}
	socket := t.socket
	t.socket = nil
	return socket.Close()
}

// Caller holds socketGate.
func (t *HTTPTransport) abortGenerationSocket() {
	if t.socket != nil {
		t.socket.Abort()
		t.socket = nil
	}
}

func (t *HTTPTransport) generateWebsocket(ctx context.Context, request ResponsesRequest, callbacks StreamCallbacks) (result ResponsesResponse, err error) {
	if err := ctx.Err(); err != nil {
		return result, err
	}
	immediate := t.socketGate.TryAcquire(1)
	if !immediate {
		// A queued call can overlap a callback from the active generation.
		request = request.snapshot()
		if err := t.socketGate.Acquire(ctx, 1); err != nil {
			return result, err
		}
	}
	defer t.socketGate.Release(1)
	// A local rejection must not retire the last completed chain. Only
	// consult that chain for the Session that owns its handshake.
	reuse := t.socket != nil && request.SessionID != nil && t.socket.sessionID == *request.SessionID
	var preparation responsesDispatchPreparation
	var prior *responsesContinuation
	if !reuse {
		// Credential resolution precedes frame preparation. On a reused
		// socket the frame owns its controls and suffix before any callback.
		if immediate {
			request = request.snapshot()
		}
		preparation, err = t.prepareDispatch(ctx, request.SessionID, request.Model, request.CodexDispatch, request.FastMode)
	} else {
		prior = t.socket.checkpoint
		if err = validateResponsesDispatchIdentity(request.SessionID, request.CodexDispatch); err == nil {
			preparation, err = t.projectDispatch(*request.SessionID, request.Model, request.CodexDispatch, request.FastMode, t.socket.mode)
		}
	}
	if err != nil {
		return result, err
	}
	builder := t.requestPayloadBuilder(preparation.providerCaps, preparation.variant.ResponsesPolicy)
	frame, err := prior.prepareCreate(builder, request, preparation.mode)
	if err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	observer := codexTurnStateObserver(preparation.projection, request.CodexDispatch)
	var turnState *string
	if value, present := observer.turnStateForRequest(); present {
		turnState = textutil.Value(value)
	}
	applyCodexClientMetadata(&frame.event, preparation.projection, turnState)
	var handshake *http.Response
	evidence := t.providerUsageRequestEvidence(request, preparation, frame.settings.payload)
	attempt := t.startProviderAttempt(ctx, request, preparation, evidence.RequestedServiceTier, providerAttemptGenerate)
	if attempt != nil {
		attempt.incremental = textutil.Value(frame.event.PreviousResponseID.Valid())
		attempt.incrementalReason = textutil.Value(frame.reason)
		attempt.matchedItems = textutil.Value(len(frame.prefix))
		attempt.transmittedItems = textutil.Value(len(*frame.event.Input.OfResponse))
	}
	defer func() { attempt.finish(ctx, handshake, err) }()
	if !reuse {
		t.abortGenerationSocket()
		connection, response, err := t.openResponsesSocket(ctx, request, preparation)
		handshake = response
		if err != nil {
			return result, err
		}
		t.socket = &responsesGenerationSocket{Connection: connection, sessionID: *request.SessionID, mode: preparation.mode}
	}
	// Once a write is attempted we cannot know how far the server got.
	defer func() {
		if err != nil {
			t.abortGenerationSocket()
		}
	}()
	abort := context.AfterFunc(ctx, t.socket.Abort)
	defer abort()
	if err := t.socket.SendJSON(ctx, frame.event); err != nil {
		return result, err
	}
	accumulator := newResponseStreamAccumulator(callbacks, t.ContextWindowTokens, preparation.variant.ResponsesPolicy)
	accumulator.attempt = attempt
	for {
		event, err := t.socket.Recv(ctx)
		if err != nil {
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				err = &responsesSocketReadTimeout{cause: err}
			}
			return result, &ProviderAPIError{ProviderID: preparation.variant.ProviderID,
				Code: UnifiedErrorCodeUnknown, Message: err.Error(), Err: err}
		}
		if callbacks.OnStreamActivity != nil {
			callbacks.OnStreamActivity()
		}
		if event.kind == "response.metadata" && observer != nil {
			observer.observeTurnStateMetadata(event.data)
		}
		if event.kind == "error" {
			reducer, reducerErr := providerErrorReducerForID(preparation.variant.ProviderID)
			if reducerErr != nil {
				return result, reducerErr
			}
			responsesReducer, ok := reducer.(responsesErrorReducer)
			if !ok {
				return result, fmt.Errorf("Responses provider has no structured error reducer")
			}
			reduced, ok := responsesReducer.reducePayload(event.data, nil, event.status)
			if !ok {
				return result, fmt.Errorf("Responses provider emitted an invalid structured error")
			}
			return result, reduced
		}
		var streamEvent responses.ResponseStreamEventUnion
		if err := json.Unmarshal(event.data, &streamEvent); err != nil {
			return result, err
		}
		accumulator.Consume(streamEvent)
		if err := accumulator.Err(preparation.variant.ProviderID, nil); err != nil {
			return result, newResponsesRequestErrorMapper(preparation.variant.ProviderID).Map(err, nil, "read responses websocket events")
		}
		if accumulator.hasCompleted() {
			if !abort() {
				return result, ctx.Err()
			}
			result, err = responseFromStreamAccumulator(accumulator, preparation.variant.ProviderID, handshake, evidence)
			if err != nil {
				return result, err
			}
			if accumulator.completed.ID == "" {
				return result, newOpenAIProviderContractError(preparation.variant.ProviderID, nil, fmt.Errorf("completed Responses response has no response ID"))
			}
			var output [][]byte
			if result.NativeResponse != nil {
				output = result.NativeResponse.body.Items
			}
			t.socket.checkpoint = frame.continuation(accumulator.completed.ID, output)
			return result, nil
		}
	}
}

func (frame preparedResponsesCreate) continuation(id string, output [][]byte) *responsesContinuation {
	validated := len(frame.prefix) + len(frame.suffix)
	items := make([]json.RawMessage, 0, validated+len(output))
	items = append(items, frame.prefix...)
	items = append(items, frame.suffix...)
	for _, item := range output {
		items = append(items, bytes.Clone(item))
	}
	return &responsesContinuation{
		responseID: id, settings: frame.settings, items: items, validatedInputs: validated,
		compactionGeneration: frame.compactionGeneration,
	}
}

type responsesContinuationReason string

const (
	continuationHit             responsesContinuationReason = "hit"
	continuationNoCheckpoint    responsesContinuationReason = "no_checkpoint"
	continuationShorter         responsesContinuationReason = "history_shorter"
	continuationInputChanged    responsesContinuationReason = "input_changed"
	continuationOutputChanged   responsesContinuationReason = "output_changed"
	continuationCompacted       responsesContinuationReason = "compaction"
	continuationSettingsChanged responsesContinuationReason = "settings_changed"
)

// Matching input can reuse prior SDK validation independently of the wire
// decision. A response ID requires the entire input AND output to match.
func (prior *responsesContinuation) match(items []ResponseItem) ([]json.RawMessage, responsesContinuationReason) {
	if prior == nil {
		return nil, continuationNoCheckpoint
	}
	for i, raw := range prior.items {
		if i >= len(items) {
			return prior.items[:i], continuationShorter
		}
		if !bytes.Equal(items[i].Raw, raw) {
			if i < prior.validatedInputs {
				return prior.items[:i], continuationInputChanged
			}
			return prior.items[:i], continuationOutputChanged
		}
	}
	// A replacement can retain the entire stable prefix. Only a new
	// compaction boundary requires replay, not one already sent.
	for i := len(prior.items); i < len(items); i++ {
		if items[i].IsCompactionBoundary() {
			return prior.items, continuationCompacted
		}
	}
	return prior.items, continuationHit
}

type preparedResponsesCreate struct {
	prefix               []json.RawMessage
	suffix               []json.RawMessage
	reason               responsesContinuationReason
	event                responses.ResponsesClientEventResponseCreateParam
	settings             *responsesCreateSettings
	compactionGeneration int
}

// A nil checkpoint denotes the first request on a socket.
func (prior *responsesContinuation) prepareCreate(
	builder responsesRequestPayloadBuilder,
	request ResponsesRequest,
	mode OpenAIAuthMode,
) (frame preparedResponsesCreate, err error) {
	frame.prefix, frame.reason = prior.match(request.Items)
	validated := 0
	if prior != nil {
		// The last output is new as input. Validate and convert it alongside
		// the delta. Only previously validated, identical input can be skipped.
		validated = min(len(frame.prefix), prior.validatedInputs)
		frame.compactionGeneration = prior.compactionGeneration
	}
	if dispatch := request.CodexDispatch; dispatch != nil {
		frame.compactionGeneration = dispatch.facts.CompactionGeneration
		// A replacement may reuse an existing checkpoint byte for byte. Its
		// first request still needs the entire context on the same socket.
		if frame.reason == continuationHit && frame.compactionGeneration != prior.compactionGeneration {
			frame.reason = continuationCompacted
		}
	}
	frame.suffix = make([]json.RawMessage, len(request.Items)-len(frame.prefix))
	plan := responsesInputPlan{
		validated: frame.prefix[:validated],
		deltaOnly: frame.reason == continuationHit,
		capture:   frame.suffix,
	}
	input, err := request.prepareInput(plan.build)
	if err != nil {
		return frame, err
	}
	var previous *responsesCreateSettings
	if prior != nil {
		previous = prior.settings
	}
	var unchanged bool
	frame.settings, unchanged, err = previous.prepare(builder, request, mode)
	if err != nil {
		return frame, err
	}
	if frame.reason == continuationHit && !unchanged {
		frame.reason = continuationSettingsChanged
	}
	// Validate the previously unseen input with the same SDK event decoder.
	// Use the original Raw overrides for sending, as the decoder can drop
	// fields it does not recognize.
	delta := responses.ResponseNewParamsInputUnion{OfInputItemList: input}
	if !plan.deltaOnly {
		delta.OfInputItemList = delta.OfInputItemList[validated:]
	}
	encoded, err := json.Marshal(responses.ResponseNewParams{Input: delta})
	if err != nil {
		return frame, err
	}
	if err := json.Unmarshal(encoded, &frame.event); err != nil {
		return frame, err
	}
	frame.event = frame.settings.event
	if frame.reason == continuationHit {
		input = input[len(frame.prefix)-validated:]
		frame.event.PreviousResponseID = param.NewOpt(prior.responseID)
		if _, grok := builder.policy.(grokResponsesPolicy); grok {
			// xAI retains instructions with the response and rejects them
			// alongside previous_response_id. Settings still compare above.
			frame.event.Instructions = param.Opt[string]{}
		}
	} else if plan.deltaOnly && validated > 0 {
		// A controls change can force a full replay after a prefix match.
		input = append(plan.replayPrefix(len(request.Items)), input...)
	}
	frame.event.Input = responses.ResponsesClientEventResponseCreateInputUnionParam{OfResponse: &input}
	return frame, nil
}
