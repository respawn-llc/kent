package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"core/shared/config"
	"core/shared/textutil"
)

type continuationTestFrame struct {
	Input    []json.RawMessage `json:"input"`
	Previous *string           `json:"previous_response_id"`
}

func TestResponsesSocketValidatesInputChangedDuringStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveResponsesTestWebsocket(t, w, r, func(json.RawMessage) []string {
			return []string{`{"type":"response.completed","response":{"id":"done","status":"completed","output":[]}}`}
		})
	}))
	defer server.Close()
	transport := newCanonicalOAuthTestTransport(t, server)
	defer transport.Close()
	request := Request{
		Model: "gpt-6-sol", ReasoningEffort: "high", ToolChoiceMode: ToolChoiceModeAutomatic,
		SessionID: textutil.Value("session-1"), CodexDispatch: newTestCodexDispatch(t),
		Items: []ResponseItem{{Raw: json.RawMessage(`{"type":"message","role":"user","content":"first"}`)}},
	}
	_, err := transport.Generate(t.Context(), request, StreamCallbacks{OnStreamActivity: func() {
		// The frame has been sent, but the response is not yet committed.
		request.Items[0].Raw[0] = '!'
	}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = transport.Generate(t.Context(), request, StreamCallbacks{})
	var detail *ResponsesInputItemPreparationError
	if !errors.As(err, &detail) || detail.Index != 0 || detail.State != ResponsesInputPreparationInvalidRaw {
		t.Fatalf("reused input that was never validated: %v", err)
	}
}

func newPublicSocketTestTransport(t *testing.T, server *httptest.Server, protocol config.ConnectionProtocol) *HTTPTransport {
	t.Helper()
	connection := config.ProviderConnection{Protocol: protocol}
	if protocol == config.ConnectionResponses {
		connection.Endpoint = textutil.Value(defaultOpenAIBaseURL)
	} else if protocol == config.ConnectionGrokAPIKey {
		connection.EnvironmentVariable = textutil.Value("KENT_TEST_GROK_KEY")
	}
	registration := testConnectionRegistration(t, connection)
	registration.Variant.BaseURL = textutil.Value(server.URL + "/v1")
	return newTestHTTPTransport(t, staticAuthHeader{}, registration)
}

type socketAuthCallback func()

func (f socketAuthCallback) ResolveDispatchAuth(ctx context.Context) (*DispatchAuth, error) {
	f()
	return staticAuthHeader{}.ResolveDispatchAuth(ctx)
}

func TestResponsesSocketOwnsInputsBeforeCallingExternalCode(t *testing.T) {
	var turns atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveResponsesTestWebsocket(t, w, r, func(raw json.RawMessage) []string {
			turn := turns.Add(1)
			var frame continuationTestFrame
			if err := json.Unmarshal(raw, &frame); err != nil {
				t.Error(err)
			}
			if len(frame.Input) != 1 || turn > 1 && (frame.Previous == nil || *frame.Previous != fmt.Sprintf("r%d", turn-1)) {
				t.Errorf("unexpected frame after callback: %s", raw)
			}
			return []string{fmt.Sprintf(`{"type":"response.completed","response":{"id":"r%d","output":[]}}`, turn)}
		})
	}))
	defer server.Close()
	transport := newPublicSocketTestTransport(t, server, config.ConnectionResponses)
	client := NewResponsesClient(transport, nil)
	req := Request{
		Model: "gpt-6-sol", ReasoningEffort: "high", ToolChoiceMode: ToolChoiceModeAutomatic,
		SessionID: textutil.Value("session"),
	}
	defer client.Close()
	req.Tools = []Tool{{Name: "read", Custom: &CustomToolFormat{Type: "text"}}}
	transport.Auth = socketAuthCallback(func() {
		req.Items[0].Raw[0] = '!'
		req.Tools[0].Custom.Type = "mutated"
	})
	var history []ResponseItem
	for i := range 3 {
		history = append(history, ItemsFromMessages([]Message{{Role: RoleUser, Content: textutil.Value(fmt.Sprint(i))}})...)
		req.Items = CloneResponseItems(history)
		req.Tools[0].Custom.Type = "text"
		_, err := client.Generate(t.Context(), req, StreamCallbacks{OnStreamActivity: func() {
			req.Items[i].Raw[0] = '!'
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	if turns.Load() != 3 {
		t.Fatalf("received %d requests", turns.Load())
	}
}

func TestResponsesSocketFreezesInputsBeforeWaitingForAnotherCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		var first sync.Once
		auth := socketAuthCallback(func() {
			first.Do(func() {
				close(started)
				<-release
			})
		})
		registration := testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)})
		client := NewResponsesClient(newTestHTTPTransport(t, auth, registration), nil)
		// Both calls fail local input validation without opening a socket.
		request := Request{
			Model: "gpt-6-sol", ReasoningEffort: "high", ToolChoiceMode: ToolChoiceModeAutomatic,
			SessionID: textutil.Value("session"),
			Items:     []ResponseItem{{Type: ResponseItemTypeMessage, Raw: json.RawMessage(`{`)}},
		}
		done := make(chan error, 2)
		send := func() {
			_, err := client.Generate(t.Context(), request, StreamCallbacks{})
			done <- err
		}
		go send()
		<-started
		go send()
		synctest.Wait()
		request.Items[0].Raw[0] = ' '
		close(release)
		for range 2 {
			var detail *ResponsesInputItemPreparationError
			if err := <-done; !errors.As(err, &detail) || detail.State != ResponsesInputPreparationInvalidRaw {
				t.Fatalf("queued request saw a later input: %v", err)
			}
		}
	})
}

type blockedSocketAuth chan struct{}

func (started blockedSocketAuth) ResolveDispatchAuth(ctx context.Context) (*DispatchAuth, error) {
	close(started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestResponsesSocketCancelsQueuedRequestIndependently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(blockedSocketAuth)
		registration := testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)})
		transport := newTestHTTPTransport(t, started, registration)
		request := Request{Model: "gpt-6-sol", SessionID: textutil.Value("session"), ToolChoiceMode: ToolChoiceModeAutomatic}
		active, stop := context.WithTimeout(t.Context(), 2*time.Second)
		defer stop()
		done := make(chan error, 1)
		go func() {
			_, err := transport.Generate(active, request, StreamCallbacks{})
			done <- err
		}()
		select {
		case <-started:
		case err := <-done:
			t.Fatalf("active request returned before auth: %v", err)
		}
		queued, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		defer cancel()
		if _, err := transport.Generate(queued, request, StreamCallbacks{}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("queued request = %v", err)
		}
		if active.Err() != nil {
			t.Fatal("queued request waited for the other generation to end")
		}
		stop()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("active request = %v", err)
		}
	})
}

func TestResponsesSocketKeepsCompletedChainAcrossUnsentRequests(t *testing.T) {
	for _, protocol := range []config.ConnectionProtocol{config.ConnectionResponses, config.ConnectionGrokAPIKey} {
		t.Run(string(protocol), func(t *testing.T) {
			var openings, turns atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				openings.Add(1)
				serveResponsesTestWebsocket(t, w, r, func(raw json.RawMessage) []string {
					turn := turns.Add(1)
					var create continuationTestFrame
					if err := json.Unmarshal(raw, &create); err != nil {
						t.Error(err)
					}
					if turn == 2 && (create.Previous == nil || *create.Previous != "response-1" || len(create.Input) != 0) {
						t.Errorf("unsent requests broke the completed chain: %s", raw)
					}
					return []string{fmt.Sprintf(`{"type":"response.completed","response":{"id":"response-%d","output":[]}}`, turn)}
				})
			}))
			defer server.Close()
			transport := newPublicSocketTestTransport(t, server, protocol)
			defer transport.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			request := Request{
				Model: "gpt-6-sol", ReasoningEffort: "high", ToolChoiceMode: ToolChoiceModeAutomatic,
				SessionID: textutil.Value("session"),
				Items:     []ResponseItem{{Raw: json.RawMessage(`{"type":"message","role":"user","content":"start"}`)}},
			}
			malformed := request
			malformed.Items = []ResponseItem{{Raw: json.RawMessage(`{`)}}
			var detail *ResponsesInputItemPreparationError
			if _, err := transport.Generate(ctx, malformed, StreamCallbacks{}); !errors.As(err, &detail) || openings.Load() != 0 {
				t.Fatalf("malformed request: err=%v openings=%d", err, openings.Load())
			}
			rejected := request
			denied := errors.New("attempt rejected locally")
			rejected.ObserveAttempt = &ProviderAttemptObservation{Dispatch: func([]byte) error {
				if openings.Load() != 1 {
					t.Error("dispatch observed before opening the socket")
				}
				return denied
			}}
			if _, err := transport.Generate(ctx, rejected, StreamCallbacks{}); !errors.Is(err, denied) {
				t.Fatalf("rejected first dispatch = %v", err)
			}
			if _, err := transport.Generate(ctx, request, StreamCallbacks{}); err != nil {
				t.Fatal(err)
			}
			canceled, stop := context.WithCancel(ctx)
			stop()
			if _, err := transport.Generate(canceled, request, StreamCallbacks{}); !errors.Is(err, context.Canceled) {
				t.Fatalf("pre-canceled request = %v", err)
			}
			if _, err := transport.Generate(ctx, rejected, StreamCallbacks{}); !errors.Is(err, denied) {
				t.Fatalf("rejected observer = %v", err)
			}
			stopped, abort := context.WithCancel(ctx)
			defer abort()
			rejected.ObserveAttempt = &ProviderAttemptObservation{Dispatch: func([]byte) error {
				abort()
				return nil
			}}
			if _, err := transport.Generate(stopped, rejected, StreamCallbacks{}); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled before send = %v", err)
			}
			for _, bad := range []json.RawMessage{nil, json.RawMessage("{")} {
				suffix := request
				suffix.Items = append(CloneResponseItems(request.Items), ResponseItem{Raw: bad})
				var itemErr *ResponsesInputItemPreparationError
				if _, err := transport.Generate(ctx, suffix, StreamCallbacks{}); !errors.As(err, &itemErr) || itemErr.Index != 1 {
					t.Fatalf("suffix error = %v, want the original item index", err)
				}
			}
			nested := json.RawMessage(strings.Repeat("[", 10000) + "0" + strings.Repeat("]", 10000))
			if !json.Valid(nested) {
				t.Fatal("expected a valid standalone item")
			}
			tooDeep := request
			tooDeep.Items = append(CloneResponseItems(request.Items), ResponseItem{Raw: nested})
			if _, err := transport.Generate(ctx, tooDeep, StreamCallbacks{}); err == nil {
				t.Fatal("accepted input that exceeds the nesting limit inside a request")
			}
			for _, session := range []string{"session", "other-session"} {
				malformed.SessionID = textutil.Value(session)
				if _, err := transport.Generate(ctx, malformed, StreamCallbacks{}); !errors.As(err, &detail) {
					t.Fatalf("malformed request = %v", err)
				}
			}
			if _, err := transport.Generate(ctx, request, StreamCallbacks{}); err != nil {
				t.Fatal(err)
			}
			if openings.Load() != 1 || turns.Load() != 2 {
				t.Fatalf("openings=%d, requests=%d", openings.Load(), turns.Load())
			}
		})
	}
}

func TestResponsesSocketStartsNewSessionWithFullContext(t *testing.T) {
	for _, protocol := range []config.ConnectionProtocol{config.ConnectionResponses, config.ConnectionGrokAPIKey} {
		t.Run(string(protocol), func(t *testing.T) {
			var openings, turns atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				opening := openings.Add(1)
				serveResponsesTestWebsocket(t, w, r, func(raw json.RawMessage) []string {
					turn := turns.Add(1)
					var create continuationTestFrame
					if err := json.Unmarshal(raw, &create); err != nil {
						t.Error(err)
					}
					session := fmt.Sprintf("session-%d", min(turn, 2))
					if opening != min(turn, 2) || protocol == config.ConnectionResponses && r.Header.Get("session-id") != session {
						t.Errorf("turn %d used opening %d, session header %q", turn, opening, r.Header.Get("session-id"))
					}
					if turn <= 2 && (create.Previous != nil || len(create.Input) != 1) {
						t.Errorf("first request of %s did not replay its context: %s", session, raw)
					}
					if turn == 3 && (create.Previous == nil || *create.Previous != "response-2" || len(create.Input) != 0) {
						t.Errorf("lost continuation within the new session: %s", raw)
					}
					return []string{fmt.Sprintf(`{"type":"response.completed","response":{"id":"response-%d","output":[]}}`, turn)}
				})
			}))
			defer server.Close()
			transport := newPublicSocketTestTransport(t, server, protocol)
			defer transport.Close()
			request := Request{
				Model: "gpt-6-sol", ReasoningEffort: "high", ToolChoiceMode: ToolChoiceModeAutomatic,
				SessionID: textutil.Value("session-1"),
				Items:     []ResponseItem{{Raw: json.RawMessage(`{"type":"message","role":"user","content":"start"}`)}},
			}
			for range 3 {
				if _, err := transport.Generate(t.Context(), request, StreamCallbacks{}); err != nil {
					t.Fatal(err)
				}
				*request.SessionID = "session-2"
			}
		})
	}
}

func TestResponsesSocketReplaysCompactionOnceOnTheSameConnection(t *testing.T) {
	for _, protocol := range []config.ConnectionProtocol{config.ConnectionResponses, config.ConnectionChatGPT, config.ConnectionGrokAPIKey, config.ConnectionGrokOAuthAPI} {
		t.Run(string(protocol), func(t *testing.T) {
			var openings atomic.Int32
			frames := make(chan json.RawMessage, 8)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				openings.Add(1)
				serveResponsesTestWebsocket(t, w, r, func(raw json.RawMessage) []string {
					frames <- bytes.Clone(raw)
					return []string{`{"type":"response.completed","response":{"id":"stored","output":[]}}`}
				})
			}))
			defer server.Close()
			var transport *HTTPTransport
			if protocol == config.ConnectionChatGPT {
				transport = newCanonicalOAuthTestTransport(t, server)
			} else {
				transport = newPublicSocketTestTransport(t, server, protocol)
			}
			defer transport.Close()
			request := Request{Model: "gpt-6-sol", ReasoningEffort: "high", ToolChoiceMode: ToolChoiceModeAutomatic, SessionID: textutil.Value("session-1"),
				Items: []ResponseItem{{Type: ResponseItemTypeMessage, Raw: json.RawMessage(`{"type":"message","role":"user","content":"start","extension":{"id":1}}`)}},
			}
			var previousItems int
			send := func(generation int, full bool) {
				t.Helper()
				dispatch, err := NewCodexDispatchContext(CodexDispatchFacts{SessionID: "session-1", StepID: "step-1", CompactionGeneration: generation})
				if err != nil {
					t.Fatal(err)
				}
				request.CodexDispatch = dispatch
				if _, err := transport.Generate(t.Context(), request, StreamCallbacks{}); err != nil {
					t.Fatal(err)
				}
				var frame continuationTestFrame
				raw := <-frames
				if err := json.Unmarshal(raw, &frame); err != nil {
					t.Fatal(err)
				}
				want := request.Items
				if full {
					if frame.Previous != nil {
						t.Errorf("continued after replacement: %s", raw)
					}
				} else {
					if frame.Previous == nil || *frame.Previous != "stored" {
						t.Errorf("lost continuation: %s", raw)
					}
					want = want[previousItems:]
				}
				previousItems = len(request.Items)
				if frame.Input == nil || len(frame.Input) != len(want) {
					t.Errorf("expected %d items: %s", len(want), raw)
					return
				}
				for i, item := range want {
					if !bytes.Equal(item.Raw, frame.Input[i]) {
						t.Errorf("changed input at index %d: %s", i, frame.Input[i])
					}
				}
			}
			send(0, true)
			send(0, false)
			request.Items = append(request.Items, ResponseItem{Type: ResponseItemTypeMessage, Raw: json.RawMessage(`{"type":"message","role":"user","content":"more"}`)})
			send(0, false)
			send(1, true)
			send(1, false)
			request.Items = append(request.Items, ResponseItem{Type: ResponseItemTypeCompaction, Raw: json.RawMessage(`{"type":"compaction","id":"checkpoint","encrypted_content":"opaque"}`)})
			send(2, true)
			send(2, false)
			request.Items = append(request.Items, ResponseItem{Type: ResponseItemTypeMessage, MessageType: textutil.Value(MessageTypeCompactionSummary), Raw: json.RawMessage(`{"type":"message","role":"user","content":"summary"}`)})
			// A projected summary alone does not commit a new working context.
			send(2, false)
			send(3, true)
			send(3, false)
			if openings.Load() != 1 {
				t.Errorf("opened %d sockets", openings.Load())
			}
		})
	}
}

// A completed response is part of the next input. Check the original output
// bytes as well as an input of the same length before trusting the chain.
func TestResponsesSocketReplaysEditedItems(t *testing.T) {
	const reply = `{"type":"message","id":"reply","role":"assistant","content":[{"type":"output_text","text":"old","annotations":[]}],"provider_extension":%d}`
	const prompt = `{"type":"message","role":"user","content":"first","extension":%d}`
	native := json.RawMessage(fmt.Sprintf(reply, 1))
	frames := make(chan json.RawMessage, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveResponsesTestWebsocket(t, w, r, func(frame json.RawMessage) []string {
			frames <- bytes.Clone(frame)
			return []string{fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":%s}`, native),
				fmt.Sprintf(`{"type":"response.completed","response":{"id":"previous","output":[%s]}}`, native)}
		})
	}))
	defer server.Close()
	transport := newPublicSocketTestTransport(t, server, config.ConnectionResponses)
	defer transport.Close()
	request := Request{Model: "gpt-6-sol", ReasoningEffort: "high", SessionID: textutil.Value("session"), ToolChoiceMode: ToolChoiceModeAutomatic,
		Items: []ResponseItem{{Type: ResponseItemTypeMessage, Raw: json.RawMessage(fmt.Sprintf(prompt, 1))}}}
	for index := range 3 {
		response, err := transport.Generate(t.Context(), request, StreamCallbacks{})
		if err != nil {
			t.Fatal(err)
		}
		var frame continuationTestFrame
		if err := json.Unmarshal(<-frames, &frame); err != nil {
			t.Fatal(err)
		}
		if frame.Previous != nil || len(frame.Input) != len(request.Items) {
			t.Fatalf("turn %d did not replay the edited request", index)
		}
		for i, item := range request.Items {
			if !bytes.Equal(frame.Input[i], item.Raw) {
				t.Fatalf("turn %d changed item %d", index, i)
			}
		}
		if response.NativeResponse == nil || len(response.NativeResponse.body.Items) != 1 {
			t.Fatal("missing native output")
		}
		request.Items = append(request.Items, response.OutputItems...)
		if index == 0 {
			copy(request.Items[0].Raw, fmt.Sprintf(prompt, 2))
		}
		if index == 1 {
			output := response.NativeResponse.body.Items[0]
			copy(output, fmt.Sprintf(reply, 2))
			request.Items[len(request.Items)-1].Raw = output
		}
	}
}

// Measure preparation and SDK serialization with the same logical request.
// Use distinct buffers so prefix matching must actually compare the bytes.
func BenchmarkResponsesCreate(b *testing.B) {
	for _, turns := range []int{0, 64, 512} {
		registration, err := ResolveConnectionVariant(config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)})
		if err != nil {
			b.Fatal(err)
		}
		transport, err := NewHTTPTransport(staticAuthHeader{}, registration)
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = transport.Close() })
		request := Request{Model: "gpt-6-sol", ReasoningEffort: "high", ToolChoiceMode: ToolChoiceModeAutomatic, FastMode: true, SessionID: textutil.Value("timing")}
		controls, err := transport.prepareDispatch(b.Context(), request, nil)
		if err != nil {
			b.Fatal(err)
		}
		for i := range turns {
			request.Items = append(request.Items,
				ResponseItem{Type: ResponseItemTypeMessage, Raw: json.RawMessage(`{"type":"message","role":"user","content":"Check the build log."}`)},
				ResponseItem{Type: ResponseItemTypeFunctionCall, Raw: json.RawMessage(fmt.Sprintf(`{"type":"function_call","name":"read","arguments":"{}","call_id":"c%d"}`, i))},
				ResponseItem{Type: ResponseItemTypeFunctionCallOutput, Raw: json.RawMessage(fmt.Sprintf(`{"type":"function_call_output","call_id":"c%d","output":"Build succeeded."}`, i))})
		}
		var empty *responsesContinuation
		_, prior, err := empty.prepareCreate(request, controls)
		if err != nil {
			b.Fatal(err)
		}
		prior.responseID = "completed"
		prior.items = append(prior.items, json.RawMessage(`{"type":"function_call","name":"read","arguments":"{}","call_id":"last"}`))
		request.Items = append(request.Items, ResponseItem{Type: ResponseItemTypeFunctionCall, Raw: bytes.Clone(prior.items[len(prior.items)-1])}, ResponseItem{Type: ResponseItemTypeFunctionCallOutput, Raw: json.RawMessage(`{"type":"function_call_output","call_id":"last","output":"ok"}`)})
		for _, test := range []struct {
			name       string
			checkpoint *responsesContinuation
		}{{"replay", nil}, {"continue", prior}} {
			b.Run(fmt.Sprintf("%s/turns=%d", test.name, turns), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					create, _, err := test.checkpoint.prepareCreate(request, controls)
					if err != nil {
						b.Fatal(err)
					}
					if _, err := json.Marshal(create); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
