package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"core/shared/textutil"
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

func (t *HTTPTransport) generateWebsocket(ctx context.Context, request Request, callbacks StreamCallbacks) (result ResponsesResponse, err error) {
	if err := ctx.Err(); err != nil {
		return result, err
	}
	immediate := t.socketGate.TryAcquire(1)
	if !immediate {
		// A queued call can overlap a callback from the active generation.
		request = request.dispatchSnapshot()
		if err := t.socketGate.Acquire(ctx, 1); err != nil {
			return result, err
		}
	}
	defer t.socketGate.Release(1)
	if err := request.validateDispatchIdentity(); err != nil {
		return result, err
	}
	// The handshake and checkpoint belong to a single Session. Validate
	// the next frame before retiring a healthy connection.
	socket := t.socket
	var prior *responsesContinuation
	if socket != nil && socket.sessionID == *request.SessionID {
		prior = socket.checkpoint
	} else {
		socket = nil
		if immediate {
			// Credential resolution may invoke caller-provided code.
			request = request.dispatchSnapshot()
		}
	}
	controls := request
	controls.Items = nil
	preparation, err := t.prepareDispatch(ctx, controls, socket)
	if err != nil {
		return result, err
	}
	create, checkpoint, err := prior.prepareCreate(request, preparation)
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
	applyCodexClientMetadata(&create, preparation.projection, turnState)
	var handshake *http.Response
	evidence := preparation.usageEvidence()
	attempt := t.startProviderAttempt(ctx, request, preparation, evidence.RequestedServiceTier, providerAttemptGenerate)
	if attempt != nil {
		attempt.incremental = textutil.Value(create.PreviousResponseID.Valid())
		attempt.transmittedItems = textutil.Value(len(*create.Input.OfResponse))
	}
	defer func() { attempt.finish(ctx, handshake, err) }()
	if err := request.ObserveAttempt.beforeSend(create); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if socket == nil {
		t.abortGenerationSocket()
		connection, response, err := t.openResponsesSocket(ctx, request, preparation)
		handshake = response
		if err != nil {
			return result, err
		}
		t.socket = &responsesGenerationSocket{Connection: connection, mode: preparation.mode, sessionID: *request.SessionID}
	}
	// A send or receive failure leaves the provider's context uncertain.
	defer func() {
		if err != nil {
			t.abortGenerationSocket()
		}
	}()
	abort := context.AfterFunc(ctx, t.socket.Abort)
	defer abort()
	if err := t.socket.SendJSON(ctx, create); err != nil {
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
			checkpoint.responseID = accumulator.completed.ID
			if result.NativeResponse != nil {
				for _, item := range result.NativeResponse.body.Items {
					checkpoint.items = append(checkpoint.items, bytes.Clone(item))
				}
			}
			t.socket.checkpoint = checkpoint
			return result, nil
		}
	}
}
