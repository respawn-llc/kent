package llm

import (
	"context"
	"core/server/authmanager"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/toolspec"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	openai "github.com/openai/openai-go/v3"

	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/openai/openai-go/v3/responses"
)

type staticAuth struct{}

func (staticAuth) ResolveDispatchAuth(context.Context) (*DispatchAuth, error) {
	return &DispatchAuth{Header: "Bearer token"}, nil
}

type oauthStaticAuth struct{}

func (oauthStaticAuth) ResolveDispatchAuth(context.Context) (*DispatchAuth, error) {
	return &DispatchAuth{Header: "Bearer token", Mode: OpenAIAuthMode{IsOAuth: true, AccountID: "acc-1"}}, nil
}

type missingAuth struct{}

func (missingAuth) ResolveDispatchAuth(context.Context) (*DispatchAuth, error) {
	return nil, auth.ErrAuthNotConfigured
}

type anonymousAuth struct{}

func (anonymousAuth) ResolveDispatchAuth(context.Context) (*DispatchAuth, error) { return nil, nil }

func requireProviderCapabilities(t *testing.T, transport *HTTPTransport, mode OpenAIAuthMode) ProviderCapabilities {
	t.Helper()
	caps, err := transport.ProviderCapabilities(context.Background())
	if err != nil {
		t.Fatalf("resolve provider capabilities: %v", err)
	}
	return caps
}

func mustBuildResponsesInput(t *testing.T, items []ResponseItem) []responses.ResponseInputItemUnionParam {
	t.Helper()
	input, err := buildResponsesInput(items)
	if err != nil {
		t.Fatalf("build responses input: %v", err)
	}
	return input
}

func TestBuildResponsesInputRawTakesPrecedenceOverTypedFields(t *testing.T) {
	items := []ResponseItem{{
		Type:   ResponseItemTypeFunctionCallOutput,
		CallID: textutil.Value("call_1"),
		Name:   textutil.Value(string(toolspec.ToolExecCommand)),
		Output: json.RawMessage(`"typed-collapsed-output"`),
		Raw:    json.RawMessage(`{"type":"function_call_output","call_id":"call_1","output":"stale-raw-output"}`),
	}}

	jsonItems := mustMarshalItems(t, mustBuildResponsesInput(t, items))
	if got := jsonItems[0]["output"]; got != "stale-raw-output" {
		t.Fatalf("expected raw provider payload to take precedence, got %#v", got)
	}
}

func TestBuildPayload_SerializesAssistantToolCalls(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	payload, err := transport.buildPayload(ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic,
		Model:        "gpt-6-sol",
		SystemPrompt: "sys",
		Items: ItemsFromMessages([]Message{
			{
				Role: RoleAssistant,

				ToolCalls: []ToolCall{
					{ID: "call-1", Name: "shell", Input: json.RawMessage(`{"command":"pwd"}`)},
				},
			},
			{Role: RoleTool, ToolCallID: (*runtimeids.ToolCallID)(textutil.Value("call-1")), Name: textutil.Value("shell"), Content: textutil.Value("{}")},
		}), ReasoningEffort: "high",
	}, OpenAIAuthMode{}, requireProviderCapabilities(t, transport, OpenAIAuthMode{}))
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}

	if !payload.Instructions.Valid() || payload.Instructions.Value != "sys" {
		t.Fatalf("expected instructions to carry system prompt, got %+v", payload.Instructions)
	}

	jsonPayload := mustMarshalObject(t, payload)
	inputRaw, ok := jsonPayload["input"].([]any)
	if !ok {
		t.Fatalf("expected input array, got %#v", jsonPayload["input"])
	}
	if len(inputRaw) != 2 {
		t.Fatalf("expected 2 input items, got %d", len(inputRaw))
	}

	call, ok := inputRaw[0].(map[string]any)
	if !ok {
		t.Fatalf("expected function_call object, got %#v", inputRaw[0])
	}
	if call["type"] != "function_call" {
		t.Fatalf("expected function_call input item, got %v", call["type"])
	}
	if call["call_id"] != "call-1" || call["name"] != "shell" {
		t.Fatalf("unexpected function call item: %+v", call)
	}
	if call["arguments"] != "{\"command\":\"pwd\"}" {
		t.Fatalf("unexpected function call arguments: %v", call["arguments"])
	}

	result, ok := inputRaw[1].(map[string]any)
	if !ok {
		t.Fatalf("expected function_call_output object, got %#v", inputRaw[1])
	}
	if result["type"] != "function_call_output" || result["call_id"] != "call-1" {
		t.Fatalf("unexpected function call output item: %+v", result)
	}
	if result["output"] != "{}" {
		t.Fatalf("unexpected function call output payload: %v", result["output"])
	}
}

func TestItemsFromMessagesNormalizesEscapedHTMLToolArguments(t *testing.T) {
	live := ItemsFromMessages([]Message{{
		Role: RoleAssistant,
		ToolCalls: []ToolCall{{
			ID:    "call-1",
			Name:  "shell",
			Input: json.RawMessage(`{"cmd":"git diff --cached && git diff","literal":"\\u0026"}`),
		}},
	}})
	replayed := ItemsFromMessages([]Message{{
		Role: RoleAssistant,
		ToolCalls: []ToolCall{{
			ID:    "call-1",
			Name:  "shell",
			Input: json.RawMessage(`{"cmd":"git diff --cached \u0026\u0026 git diff","literal":"\\u0026"}`),
		}},
	}})
	if len(live) != 1 || len(replayed) != 1 {
		t.Fatalf("expected one item from each transcript, got live=%d replayed=%d", len(live), len(replayed))
	}
	if string(live[0].Arguments) != string(replayed[0].Arguments) {
		t.Fatalf("arguments differ\nlive=%s\nreplayed=%s", live[0].Arguments, replayed[0].Arguments)
	}
	if got := string(replayed[0].Arguments); got != `{"cmd":"git diff --cached && git diff","literal":"\\u0026"}` {
		t.Fatalf("unexpected canonical arguments: %s", got)
	}
}

func TestItemsFromMessagesReplaysCustomToolCallWithoutInventingProviderItemID(t *testing.T) {
	items := ItemsFromMessages([]Message{
		{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "call_patch", Name: "patch", Custom: true, CustomInput: textutil.Value("*** Begin Patch\n*** End Patch\n")}}},
		{Role: RoleTool, MessageType: textutil.Value(MessageTypeCustomToolCallOutput), ToolCallID: (*runtimeids.ToolCallID)(textutil.Value("call_patch")), Content: textutil.Value(`{"ok":true}`)},
	})
	input := mustMarshalItems(t, mustBuildResponsesInput(t, items))
	if len(input) != 2 || input[0]["type"] != "custom_tool_call" || input[0]["call_id"] != "call_patch" || input[1]["call_id"] != "call_patch" {
		t.Fatalf("custom tool call replay lost its call identity: %#v", input)
	}
	if _, hasID := input[0]["id"]; hasID {
		t.Fatalf("reconstructed custom tool call invented a provider item ID: %#v", input[0])
	}
}

func TestBuildResponsesInput_AssistantUsesTypedMessageInput(t *testing.T) {
	items := mustBuildResponsesInput(t, ItemsFromMessages([]Message{
		{Role: RoleUser, Content: textutil.Value("u1")},
		{Role: RoleAssistant, Content: textutil.Value("a1")},
	}))
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}

	jsonItems := mustMarshalItems(t, items)
	if got := contentTypeAt(t, jsonItems[0]); got != "input_text" {
		t.Fatalf("user content type=%q", got)
	}
	if got := jsonItems[1]["type"]; got != "message" {
		t.Fatalf("assistant item type=%#v", got)
	}
	if got := jsonItems[1]["role"]; got != string(RoleAssistant) {
		t.Fatalf("assistant role=%#v", got)
	}
	if got := jsonItems[1]["status"]; got != "completed" {
		t.Fatalf("assistant status=%#v", got)
	}
	if got := contentTypeAt(t, jsonItems[1]); got != "output_text" {
		t.Fatalf("assistant content type=%q", got)
	}
}

func TestBuildResponsesInput_AssistantPreservesPhase(t *testing.T) {
	items := mustBuildResponsesInput(t, ItemsFromMessages([]Message{{Role: RoleAssistant, Content: textutil.Value("a1"), Phase: textutil.Value(MessagePhaseCommentary)}}))
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(items))
	}

	jsonItems := mustMarshalItems(t, items)
	if got := jsonItems[0]["type"]; got != "message" {
		t.Fatalf("assistant item type=%#v", got)
	}
	if got := jsonItems[0]["phase"]; got != string(MessagePhaseCommentary) {
		t.Fatalf("assistant phase=%#v", got)
	}
	if got := jsonItems[0]["status"]; got != "completed" {
		t.Fatalf("assistant status=%#v", got)
	}
	if got := contentTypeAt(t, jsonItems[0]); got != "output_text" {
		t.Fatalf("assistant content type=%q", got)
	}
}

func TestBuildResponsesInput_CanonicalAssistantPreservesPhase(t *testing.T) {
	items := mustBuildResponsesInput(t, PrepareResponsesInputItems([]ResponseItem{{
		Type:    ResponseItemTypeMessage,
		Role:    textutil.Value(RoleAssistant),
		Content: textutil.Value("done"),
		Phase:   textutil.Value(MessagePhaseFinal),
	}}))
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(items))
	}

	jsonItems := mustMarshalItems(t, items)
	if got := jsonItems[0]["type"]; got != "message" {
		t.Fatalf("assistant item type=%#v", got)
	}
	if got := jsonItems[0]["phase"]; got != string(MessagePhaseFinal) {
		t.Fatalf("assistant phase=%#v", got)
	}
	if got := jsonItems[0]["status"]; got != "completed" {
		t.Fatalf("assistant status=%#v", got)
	}
	if got := contentTypeAt(t, jsonItems[0]); got != "output_text" {
		t.Fatalf("assistant content type=%q", got)
	}
}

func TestBuildResponsesInput_NonAssistantRolesUseInputText(t *testing.T) {
	items := mustBuildResponsesInput(t, ItemsFromMessages([]Message{
		{Role: RoleSystem, Content: textutil.Value("s1")},
		{Role: RoleDeveloper, Content: textutil.Value("d1")},
		{Role: RoleUser, Content: textutil.Value("u1")},
	}))
	if len(items) != 3 {
		t.Fatalf("expected 3 items, got %d", len(items))
	}

	jsonItems := mustMarshalItems(t, items)
	for i, item := range jsonItems {
		if got := contentTypeAt(t, item); got != "input_text" {
			t.Fatalf("item %d content type=%q", i, got)
		}
	}
}

func TestBuildResponsesInput_ToolOutputSupportsStructuredInputImageItems(t *testing.T) {
	items := mustBuildResponsesInput(t, ItemsFromMessages([]Message{
		{
			Role:       RoleTool,
			ToolCallID: (*runtimeids.ToolCallID)(textutil.Value("call_1")),
			Content:    textutil.Value(`[{"type":"input_image","image_url":"data:image/png;base64,abc","detail":"original"}]`),
		},
	}))
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(items))
	}

	jsonItems := mustMarshalItems(t, items)
	if got := jsonItems[0]["type"]; got != "function_call_output" {
		t.Fatalf("expected function_call_output item, got %#v", got)
	}
	output, ok := jsonItems[0]["output"].([]any)
	if !ok || len(output) != 1 {
		t.Fatalf("expected structured output array, got %#v", jsonItems[0]["output"])
	}
	part, ok := output[0].(map[string]any)
	if !ok {
		t.Fatalf("expected structured output object, got %#v", output[0])
	}
	if got := part["type"]; got != "input_image" {
		t.Fatalf("expected input_image output content, got %#v", got)
	}
	if got := part["image_url"]; got != "data:image/png;base64,abc" {
		t.Fatalf("unexpected image_url in structured output: %#v", got)
	}
	if got := part["detail"]; got != "original" {
		t.Fatalf("expected original image detail in outgoing request, got %#v", got)
	}
}

func TestMapResponsesRequestError_UsesOpenAISDKContractError(t *testing.T) {
	err := newResponsesRequestErrorMapper("openai").Map(&openai.Error{StatusCode: 400, Code: "context_length_exceeded", Type: "invalid_request_error", Message: "prompt too long"},
		nil,
		"openai responses compact request failed")

	if !IsContextLengthOverflowError(err) {
		t.Fatalf("expected overflow classification, got err=%v", err)
	}

	var providerErr *ProviderAPIError
	if !errors.As(err, &providerErr) {
		t.Fatalf("expected ProviderAPIError, got %T", err)
	}
	if providerErr.ProviderID != "openai" || providerErr.ProviderCode != "context_length_exceeded" {
		t.Fatalf("unexpected provider error mapping: %+v", providerErr)
	}
}

func TestMapOpenAIStreamErrorPayload_UsesSharedStructuredDecoder(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "nested stream error",
			body: `{"type":"error","error":{"type":"invalid_request_error","code":"context_length_exceeded","param":"input","message":"too many tokens"}}`,
		},
		{
			name: "response error event",
			body: `{"type":"error","code":"context_length_exceeded","param":"input","message":"too many tokens"}`,
		},
		{
			name: "response failed",
			body: `{"type":"response.failed","response":{"error":{"code":"context_length_exceeded","message":"too many tokens"}}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err, ok := newOpenAICompatibleErrorReducer("openai").Reduce(
				&ssestream.StreamError{Event: ssestream.Event{Data: []byte(tc.body)}},
				&http.Response{StatusCode: http.StatusOK},
			)
			if !ok {
				t.Fatal("expected stream error payload to map")
			}
			if !IsContextLengthOverflowError(err) {
				t.Fatalf("expected context overflow classification, got %v", err)
			}
		})
	}
}

func TestOpenAIOverloadRequiresAProviderErrorEvent(t *testing.T) {
	for _, event := range []struct {
		name    string
		data    string
		http503 bool
	}{
		{
			name: "completed event carrying an error field",
			data: `{"type":"response.completed","response":{"error":{"code":"server_is_overloaded","message":"busy"}}}`,
		},
		{
			name: "incomplete reason",
			data: `{"type":"response.incomplete","response":{"incomplete_details":{"reason":"server_is_overloaded"}}}`,
		},
		{
			name: "error with malformed nested type",
			data: `{"type":"error","error":{"type":123,"code":"server_is_overloaded","message":"busy"}}`,
		},
		{
			name:    "HTTP overload code with surrounding spaces is not exact",
			data:    `{"error":{"code":" server_is_overloaded ","message":"busy"}}`,
			http503: true,
		},
		{
			name:    "HTTP error with completed event envelope",
			data:    `{"type":"response.completed","response":{"error":{"code":"server_is_overloaded","message":"busy"}}}`,
			http503: true,
		},
	} {
		t.Run(event.name, func(t *testing.T) {
			var err error
			if event.http503 {
				response := &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Body:       io.NopCloser(strings.NewReader(event.data)),
				}
				err = newResponsesRequestErrorMapper("openai").Map(nil, response, "Responses request failed")
			} else {
				providerErr, ok := newOpenAICompatibleErrorReducer("openai").Reduce(
					&ssestream.StreamError{Event: ssestream.Event{Data: []byte(event.data)}},
					&http.Response{StatusCode: http.StatusOK},
				)
				if !ok || providerErr.Code == UnifiedErrorCodeProviderOverload {
					t.Fatalf("non-error event selected overload polling: %+v", providerErr)
				}
				return
			}
			var providerErr *ProviderAPIError
			if !errors.As(err, &providerErr) || providerErr.Code == UnifiedErrorCodeProviderOverload {
				t.Fatalf("non-error event selected overload polling: %+v", providerErr)
			}
		})
	}
}

func TestHTTPTransportUsesFullSDKErrorResponseEnvelope(t *testing.T) {
	for _, test := range []struct {
		name                string
		body                string
		wantOverload        bool
		wantQuota           bool
		wantRetryAfterDelay time.Duration
	}{
		{
			name:         "completed envelope stays ordinary",
			body:         `{"type":"response.completed","error":{"code":"server_is_overloaded","message":"busy"}}`,
			wantOverload: false,
		},
		{
			name:                "valid HTTP overload retains minimum",
			body:                `{"error":{"type":"server_error","code":"server_is_overloaded","message":"busy"}}`,
			wantOverload:        true,
			wantRetryAfterDelay: 120 * time.Second,
		},
		{
			name:      "SDK quota diagnostic survives unrelated response field",
			body:      `{"error":{"code":"insufficient_quota","message":"quota exceeded"},"response":"request-id"}`,
			wantQuota: true,
		},
		{
			name:      "SDK quota diagnostic keeps authority over response error",
			body:      `{"error":{"code":"insufficient_quota","message":"quota exceeded"},"response":{"error":{"code":"rate_limit_exceeded","message":"rate limited"}}}`,
			wantQuota: true,
		},
		{
			name: "response overload code cannot replace ordinary HTTP rejection",
			body: `{"error":{"code":"rate_limit_exceeded","message":"rate limited"},"response":{"error":{"code":"server_is_overloaded","message":"busy"}}}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "120")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()
			transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t,
				config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(server.URL)},
			))
			transport.Client = server.Client()

			_, err := transport.Generate(t.Context(), ResponsesRequest{
				ToolChoiceMode:  ToolChoiceModeAutomatic,
				Model:           "gpt-6-sol",
				SessionID:       textutil.Value("sdk-error-envelope"),
				ReasoningEffort: "high",
			}, StreamCallbacks{})
			var providerErr *ProviderAPIError
			if !errors.As(err, &providerErr) {
				t.Fatalf("HTTP SDK error = %v, want ProviderAPIError", err)
			}
			if overload := providerErr.Code == UnifiedErrorCodeProviderOverload; overload != test.wantOverload {
				t.Fatalf("HTTP SDK classification = %v, want overload=%t", providerErr.Code, test.wantOverload)
			}
			if exhausted := IsUsageExhaustionError(err); exhausted != test.wantQuota {
				t.Fatalf("HTTP SDK usage exhaustion = %t, want %t: %v", exhausted, test.wantQuota, err)
			}
			if test.wantRetryAfterDelay == 0 {
				if providerErr.RetryNotBefore != nil {
					t.Fatalf("ordinary HTTP SDK error got retry advice: %v", providerErr.RetryNotBefore)
				}
				if test.wantQuota && providerErr.Err == nil {
					t.Fatal("SDK quota classification lost its original SDK failure")
				}
				return
			}
			if providerErr.Err == nil {
				t.Fatal("HTTP overload reduction lost its original SDK failure")
			}
			if providerErr.RetryNotBefore == nil {
				t.Fatal("valid HTTP SDK overload lost Retry-After")
			}
			if delay := providerErr.RetryNotBefore.Sub(time.Now()); delay < test.wantRetryAfterDelay-time.Second || delay > test.wantRetryAfterDelay {
				t.Fatalf("HTTP SDK retry minimum = %s, want about %s", delay, test.wantRetryAfterDelay)
			}
		})
	}
}

func TestHTTPNoBodyUsesSDKErrorDiagnostics(t *testing.T) {
	sdkErr := &openai.Error{
		StatusCode: http.StatusTooManyRequests,
		Code:       "insufficient_quota",
		Message:    "quota exceeded",
	}
	providerErr, ok := newOpenAICompatibleErrorReducer("openai").Reduce(sdkErr, &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Body:       http.NoBody,
	})
	if !ok || providerErr.Code != UnifiedErrorCodeUsageExhausted || providerErr.Err != sdkErr {
		t.Fatalf("SDK diagnostics with an empty captured body = %+v, want original quota failure", providerErr)
	}
}

func TestHTTPMalformedNestedTypeCannotAuthorizeSDKOverload(t *testing.T) {
	sdkErr := &openai.Error{
		StatusCode: http.StatusServiceUnavailable,
		Type:       "server_error",
		Code:       "server_is_overloaded",
		Message:    "busy",
	}
	providerErr, ok := newOpenAICompatibleErrorReducer("openai").Reduce(sdkErr, &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Body: io.NopCloser(strings.NewReader(
			`{"error":{"type":123,"code":"server_is_overloaded","message":"busy"}}`,
		)),
	})
	if !ok || providerErr.Code == UnifiedErrorCodeProviderOverload {
		t.Fatalf("malformed nested error type authorized overload polling: %+v", providerErr)
	}
	if providerErr.Code != UnifiedErrorCodeUnknown || providerErr.ProviderCode != "server_is_overloaded" {
		t.Fatalf("SDK diagnostics were not preserved without overload authorization: %+v", providerErr)
	}
}

func TestMapResponsesRequestError_UsesOpenAIErrorEnvelopeFromRawResponse(t *testing.T) {
	rawResp := &http.Response{
		StatusCode: 422,
		Body: io.NopCloser(strings.NewReader(
			`{"error":{"type":"invalid_request_error","code":"input_too_long","param":"input","message":"too many tokens"}}`,
		)),
	}
	err := newResponsesRequestErrorMapper("openai").Map(nil, rawResp, "openai responses compact request failed")
	if !IsContextLengthOverflowError(err) {
		t.Fatalf("expected overflow classification from raw response contract, got err=%v", err)
	}

	var providerErr *ProviderAPIError
	if !errors.As(err, &providerErr) {
		t.Fatalf("expected ProviderAPIError, got %T", err)
	}
	if providerErr.ProviderParam != "input" {
		t.Fatalf("expected param=input, got %+v", providerErr)
	}
}

func TestMapResponsesRequestError_UsesRetryAfterForProviderOverload(t *testing.T) {
	startedAt := time.Now()
	rawResp := &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     http.Header{"Retry-After": []string{"45"}},
		Body: io.NopCloser(strings.NewReader(
			`{"error":{"type":"server_error","code":"server_is_overloaded","message":"busy"}}`,
		)),
	}

	err := newResponsesRequestErrorMapper("openai").Map(nil, rawResp, "openai responses request failed")
	var providerErr *ProviderAPIError
	if !errors.As(err, &providerErr) || providerErr.Code != UnifiedErrorCodeProviderOverload {
		t.Fatalf("expected provider overload, got %v", err)
	}
	if providerErr.RetryNotBefore == nil {
		t.Fatal("expected Retry-After to set a provider minimum")
	}
	if delay := providerErr.RetryNotBefore.Sub(startedAt); delay < 45*time.Second || delay > 46*time.Second {
		t.Fatalf("provider minimum delay = %s, want about 45s", delay)
	}
}

func TestMapResponsesRequestErrorUsesSDKResponseRetryAfter(t *testing.T) {
	startedAt := time.Now()
	err := &openai.Error{
		StatusCode: http.StatusServiceUnavailable,
		Code:       "server_is_overloaded",
		Type:       "server_error",
		Response: &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{"Retry-After": []string{"120"}},
		},
	}

	mapped := newResponsesRequestErrorMapper("openai").Map(err, nil, "openai responses request failed")
	var providerErr *ProviderAPIError
	if !errors.As(mapped, &providerErr) || providerErr.Code != UnifiedErrorCodeProviderOverload {
		t.Fatalf("expected provider overload, got %v", mapped)
	}
	if providerErr.RetryNotBefore == nil {
		t.Fatal("SDK error response minimum was discarded")
	}
	if delay := providerErr.RetryNotBefore.Sub(startedAt); delay < 120*time.Second || delay > 121*time.Second {
		t.Fatalf("provider minimum delay = %s, want about 120s", delay)
	}
}

func TestMapResponsesRequestErrorIgnoresRetryAfterWithoutConfirmedOverload(t *testing.T) {
	rawResp := &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     http.Header{"Retry-After": []string{"45"}},
		Body: io.NopCloser(strings.NewReader(
			`{"error":{"type":"server_error","code":"server_error","message":"busy"}}`,
		)),
	}

	err := newResponsesRequestErrorMapper("openai").Map(nil, rawResp, "openai responses request failed")
	var providerErr *ProviderAPIError
	if !errors.As(err, &providerErr) || providerErr.Code != UnifiedErrorCodeUnknown {
		t.Fatalf("expected ordinary provider error, got %v", err)
	}
	if providerErr.RetryNotBefore != nil {
		t.Fatalf("ordinary provider error gained a retry minimum: %v", providerErr.RetryNotBefore)
	}
}

func TestMapResponsesRequestError_UsesHTTPDateRetryAfterForProviderOverload(t *testing.T) {
	retryAt := time.Now().Add(90 * time.Second).UTC().Truncate(time.Second)
	rawResp := &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     http.Header{"Retry-After": []string{retryAt.Format(http.TimeFormat)}},
		Body: io.NopCloser(strings.NewReader(
			`{"error":{"type":"server_error","code":"server_is_overloaded","message":"busy"}}`,
		)),
	}

	err := newResponsesRequestErrorMapper("openai").Map(nil, rawResp, "openai responses request failed")
	var providerErr *ProviderAPIError
	if !errors.As(err, &providerErr) || providerErr.RetryNotBefore == nil {
		t.Fatalf("expected provider minimum from HTTP-date Retry-After, got %v", err)
	}
	if !providerErr.RetryNotBefore.Equal(retryAt) {
		t.Fatalf("provider minimum = %s, want %s", providerErr.RetryNotBefore, retryAt)
	}
}

func TestMapResponsesRequestError_UsesFractionalRetryAfterForOfficialOpenAI(t *testing.T) {
	for _, test := range []struct {
		providerID string
		wantAdvice bool
	}{
		{providerID: string(ProviderOpenAI), wantAdvice: true},
		{providerID: "openai-compatible", wantAdvice: false},
		{providerID: "chatgpt-codex", wantAdvice: true},
	} {
		t.Run(test.providerID, func(t *testing.T) {
			startedAt := time.Now()
			rawResp := &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     http.Header{"Retry-After": []string{"45.5"}},
				Body: io.NopCloser(strings.NewReader(
					`{"error":{"type":"server_error","code":"server_is_overloaded","message":"busy"}}`,
				)),
			}
			err := newResponsesRequestErrorMapper(test.providerID).Map(nil, rawResp, "Responses request failed")
			var providerErr *ProviderAPIError
			if !errors.As(err, &providerErr) {
				t.Fatalf("expected provider error, got %v", err)
			}
			if (providerErr.RetryNotBefore != nil) != test.wantAdvice {
				t.Fatalf("provider retry minimum = %v, want advice=%t", providerErr.RetryNotBefore, test.wantAdvice)
			}
			if test.wantAdvice {
				if delay := providerErr.RetryNotBefore.Sub(startedAt); delay < 45*time.Second+500*time.Millisecond || delay > 46*time.Second {
					t.Fatalf("provider minimum delay = %s, want about 45.5s", delay)
				}
			}
		})
	}
}

func TestMapResponsesRequestError_UsesOfficialRetryAfterMilliseconds(t *testing.T) {
	for _, test := range []struct {
		providerID  string
		wantMinimum time.Duration
	}{
		{providerID: string(ProviderOpenAI), wantMinimum: 46 * time.Second},
		{providerID: "openai-compatible", wantMinimum: 45 * time.Second},
	} {
		t.Run(test.providerID, func(t *testing.T) {
			startedAt := time.Now()
			rawResp := &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header: http.Header{
					"Retry-After-Ms": []string{"46000"},
					"Retry-After":    []string{"45"},
				},
				Body: io.NopCloser(strings.NewReader(
					`{"error":{"type":"server_error","code":"server_is_overloaded","message":"busy"}}`,
				)),
			}
			err := newResponsesRequestErrorMapper(test.providerID).Map(nil, rawResp, "Responses request failed")
			var providerErr *ProviderAPIError
			if !errors.As(err, &providerErr) || providerErr.RetryNotBefore == nil {
				t.Fatalf("expected provider retry minimum, got %v", err)
			}
			if delay := providerErr.RetryNotBefore.Sub(startedAt); delay < test.wantMinimum || delay > test.wantMinimum+time.Second {
				t.Fatalf("provider minimum delay = %s, want about %s", delay, test.wantMinimum)
			}
		})
	}
}

func TestChatGPTStreamErrorUsesRetryAfterFromErrorHeaders(t *testing.T) {
	startedAt := time.Now()
	providerErr, ok := newChatGPTErrorReducer("chatgpt-codex").Reduce(
		&ssestream.StreamError{Event: ssestream.Event{Data: []byte(
			`{"type":"error","error":{"code":"server_is_overloaded","message":"busy","headers":{"Retry-After":"45"}}}`,
		)}},
		nil,
	)
	if !ok || providerErr.Code != UnifiedErrorCodeProviderOverload {
		t.Fatalf("expected Codex provider overload, got %+v", providerErr)
	}
	if providerErr.RetryNotBefore == nil {
		t.Fatal("expected Codex error header to provide a retry minimum")
	}
	if delay := providerErr.RetryNotBefore.Sub(startedAt); delay < 45*time.Second || delay > 46*time.Second {
		t.Fatalf("provider minimum delay = %s, want about 45s", delay)
	}
}

func TestChatGPTStreamErrorUsesLaterEventHeaderMinimum(t *testing.T) {
	startedAt := time.Now()
	providerErr, ok := newChatGPTErrorReducer("chatgpt-codex").Reduce(
		&ssestream.StreamError{Event: ssestream.Event{Data: []byte(
			`{"type":"error","error":{"code":"server_is_overloaded","headers":{"Retry-After":"45"}},"headers":{"Retry-After":"60"}}`,
		)}},
		nil,
	)
	if !ok || providerErr.RetryNotBefore == nil {
		t.Fatalf("expected Codex provider retry minimum, got %+v", providerErr)
	}
	if delay := providerErr.RetryNotBefore.Sub(startedAt); delay < 60*time.Second || delay > 61*time.Second {
		t.Fatalf("provider minimum delay = %s, want about 60s", delay)
	}
}

func TestChatGPTResponseFailedUsesRetryAfterFromResponseErrorHeaders(t *testing.T) {
	startedAt := time.Now()
	providerErr, ok := newChatGPTErrorReducer("chatgpt-codex").Reduce(
		&ssestream.StreamError{Event: ssestream.Event{Data: []byte(
			`{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","message":"busy","headers":{"Retry-After":"75"}}}}`,
		)}},
		nil,
	)
	if !ok || providerErr.Code != UnifiedErrorCodeProviderOverload || providerErr.RetryNotBefore == nil {
		t.Fatalf("expected Codex provider overload with retry minimum, got %+v", providerErr)
	}
	if delay := providerErr.RetryNotBefore.Sub(startedAt); delay < 75*time.Second || delay > 76*time.Second {
		t.Fatalf("provider minimum delay = %s, want about 75s", delay)
	}
}

func TestChatGPTStreamIgnoresUndocumentedNumericRetryHints(t *testing.T) {
	for _, event := range []string{
		`{"type":"error","error":{"code":"server_is_overloaded","headers":{"Retry-After":"45.5"}}}`,
		`{"type":"error","error":{"code":"server_is_overloaded","headers":{"Retry-After-Ms":75000}}}`,
		`{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","headers":{"Retry-After-Ms":75000}}}}`,
	} {
		providerErr, ok := newChatGPTErrorReducer("chatgpt-codex").Reduce(
			&ssestream.StreamError{Event: ssestream.Event{Data: []byte(event)}},
			nil,
		)
		if !ok || providerErr.Code != UnifiedErrorCodeProviderOverload {
			t.Fatalf("Codex provider overload = %+v", providerErr)
		}
		if providerErr.RetryNotBefore != nil {
			t.Fatalf("Codex accepted an undocumented numeric retry hint: %+v", providerErr.RetryNotBefore)
		}
	}
}

func TestMapResponsesRequestErrorSaturatesOverflowingRetryAfterDelta(t *testing.T) {
	for _, test := range []struct {
		name             string
		value            string
		wantMinimumDelay bool
	}{
		{name: "valid overflowing decimal", value: "18446744073709551616", wantMinimumDelay: true},
		{name: "invalid overflowing value", value: "18446744073709551616x"},
	} {
		t.Run(test.name, func(t *testing.T) {
			startedAt := time.Now()
			rawResp := &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     http.Header{"Retry-After": []string{test.value}},
				Body: io.NopCloser(strings.NewReader(
					`{"error":{"type":"server_error","code":"server_is_overloaded","message":"busy"}}`,
				)),
			}
			err := newResponsesRequestErrorMapper("openai-compatible").Map(nil, rawResp, "Responses request failed")
			var providerErr *ProviderAPIError
			if !errors.As(err, &providerErr) || providerErr.Code != UnifiedErrorCodeProviderOverload {
				t.Fatalf("expected structured provider overload, got %v", err)
			}
			if test.wantMinimumDelay {
				if providerErr.RetryNotBefore == nil || providerErr.RetryNotBefore.Sub(startedAt) <= overloadRetryWindow {
					t.Fatalf("overflowing Retry-After was dropped or wrapped: %v", providerErr.RetryNotBefore)
				}
				decision, waitErr := (&OverloadRetryPolicy{}).Wait(t.Context(), providerErr)
				if waitErr != nil || decision != OverloadRetryStop {
					t.Fatalf("retry policy decision=%v err=%v, want cutoff stop", decision, waitErr)
				}
			} else if providerErr.RetryNotBefore != nil {
				t.Fatalf("invalid Retry-After created a provider minimum: %v", providerErr.RetryNotBefore)
			}
		})
	}
}

func TestChatGPTStreamDiagnosticsSurviveInvalidOptionalRetryHeaders(t *testing.T) {
	for _, test := range []struct {
		name             string
		event            string
		wantCode         UnifiedErrorCode
		wantMinimumDelay time.Duration
	}{
		{
			name:             "overload keeps nested retry advice",
			event:            `{"type":"error","headers":false,"error":{"code":"server_is_overloaded","message":"busy","headers":{"Retry-After":"120"}}}`,
			wantCode:         UnifiedErrorCodeProviderOverload,
			wantMinimumDelay: 120 * time.Second,
		},
		{
			name:     "quota diagnostic survives wrong-kind advice",
			event:    `{"type":"error","error":{"code":"usage_limit_reached","message":"limit reached","headers":[]}}`,
			wantCode: UnifiedErrorCodeUsageExhausted,
		},
		{
			name:     "overload ignores invalid header field value",
			event:    `{"type":"error","error":{"code":"server_is_overloaded","headers":{"Retry-After":"\u000b1800\u000b"}}}`,
			wantCode: UnifiedErrorCodeProviderOverload,
		},
		{
			name:     "overload ignores non-HTTP unicode whitespace",
			event:    "{\"type\":\"error\",\"error\":{\"code\":\"server_is_overloaded\",\"headers\":{\"Retry-After\":\"\\u00a01800\\u00a0\"}}}",
			wantCode: UnifiedErrorCodeProviderOverload,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			startedAt := time.Now()
			providerErr, ok := newChatGPTErrorReducer("chatgpt-codex").Reduce(
				&ssestream.StreamError{Event: ssestream.Event{Data: []byte(test.event)}},
				nil,
			)
			if !ok || providerErr.Code != test.wantCode {
				t.Fatalf("provider error = %+v, want %s", providerErr, test.wantCode)
			}
			if test.wantMinimumDelay > 0 {
				if providerErr.RetryNotBefore == nil {
					t.Fatal("valid nested retry advice was discarded")
				}
				if delay := providerErr.RetryNotBefore.Sub(startedAt); delay < test.wantMinimumDelay || delay > test.wantMinimumDelay+time.Second {
					t.Fatalf("retry minimum delay = %s, want about %s", delay, test.wantMinimumDelay)
				}
			} else if providerErr.RetryNotBefore != nil {
				t.Fatalf("invalid or unrelated retry advice was accepted: %v", providerErr.RetryNotBefore)
			}
		})
	}
}

func TestMapResponsesRequestError_UnknownProviderIDFailsFast(t *testing.T) {
	rawResp := &http.Response{
		StatusCode: 400,
		Body: io.NopCloser(strings.NewReader(
			`{"error":{"type":"invalid_request_error","code":"context_length_exceeded","param":"input","message":"too many tokens"}}`,
		)),
	}
	err := newResponsesRequestErrorMapper("ollama").Map(nil, rawResp, "openai responses compact request failed")
	if err == nil {
		t.Fatal("expected missing provider reducer error")
	}
	var providerErr *ProviderAPIError
	if !errors.As(err, &providerErr) {
		t.Fatalf("expected ProviderAPIError, got %T err=%v", err, err)
	}
	if providerErr.Code != UnifiedErrorCodeProviderContract || providerErr.ProviderID != "ollama" {
		t.Fatalf("expected provider contract error for ollama, got %+v", providerErr)
	}
	if rawResp.Body != nil {
		t.Fatal("expected response body to be closed and cleared on reducer registration failure")
	}
	if !IsNonRetriableModelError(err) {
		t.Fatalf("expected provider contract error to be non-retriable, got err=%v", err)
	}
}

func TestMapResponsesRequestError_HandlesNilResponseBody(t *testing.T) {
	rawResp := &http.Response{StatusCode: 500, Body: nil}
	err := newResponsesRequestErrorMapper("openai").Map(nil, rawResp, "openai responses compact request failed")

	var providerErr *ProviderAPIError
	if !errors.As(err, &providerErr) {
		t.Fatalf("expected ProviderAPIError, got %T", err)
	}
	if providerErr.Raw != "<empty error body>" {
		t.Fatalf("expected empty body sentinel, got %+v", providerErr)
	}
}

func TestMapResponsesRequestError_RepopulatesRawResponseBody(t *testing.T) {
	body := `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","param":"input","message":"too many tokens"}}`
	rawResp := &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(body))}
	_ = newResponsesRequestErrorMapper("openai").Map(nil, rawResp, "openai responses compact request failed")
	if rawResp.Body == nil {
		t.Fatal("expected response body to be re-populated")
	}
	defer rawResp.Body.Close()
	buf, err := io.ReadAll(rawResp.Body)
	if err != nil {
		t.Fatalf("read re-populated body: %v", err)
	}
	if strings.TrimSpace(string(buf)) != body {
		t.Fatalf("expected original body to remain available, got %q", string(buf))
	}
}

func TestMapResponsesRequestError_UnwrapStabilityAcrossWrappingLayers(t *testing.T) {
	err := newResponsesRequestErrorMapper("openai").Map(&openai.Error{StatusCode: 400, Code: "context_length_exceeded", Type: "invalid_request_error", Message: "prompt too long"},
		nil,
		"openai responses compact request failed")

	err = fmt.Errorf("openai compact: %w", err)

	var providerErr *ProviderAPIError
	if !errors.As(err, &providerErr) {
		t.Fatalf("expected ProviderAPIError in unwrap chain, got %T", err)
	}
	if providerErr.Code != UnifiedErrorCodeContextLengthOverflow {
		t.Fatalf("expected overflow code in unwrap chain, got %+v", providerErr)
	}
}

func TestCompactErrorPath_ReturnsProviderAPIErrorForOpenAIV2(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"context_length_exceeded","param":"input","message":"too many tokens"}}`))
	}))
	defer server.Close()

	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	transport.Client = newRewritingHTTPClient(t, server)

	_, err := transport.Compact(context.Background(), ResponsesRequest{
		Model:          "gpt-6-sol",
		SessionID:      textutil.Value("s1"),
		ToolChoiceMode: ToolChoiceModeAutomatic,
		Items:          PrepareResponsesInputItems([]ResponseItem{{Type: ResponseItemTypeMessage, Role: textutil.Value(RoleUser), Content: textutil.Value("hello")}}), ReasoningEffort: "high",
	})
	if err == nil {
		t.Fatal("expected compact error")
	}
	var providerErr *ProviderAPIError
	if !errors.As(err, &providerErr) {
		t.Fatalf("expected ProviderAPIError from transport path, got %T err=%v", err, err)
	}
	if providerErr.ProviderID != "openai" || providerErr.Code != UnifiedErrorCodeContextLengthOverflow {
		t.Fatalf("expected openai overflow classification on V1 transport, got %+v", providerErr)
	}
	if !IsNonRetriableModelError(err) {
		t.Fatalf("expected 400 overflow response to remain non-retriable, got %v", err)
	}
}

func TestBuildResponsesInput_CanonicalToolOutputPromotesStructuredInputFileItems(t *testing.T) {
	const pdfDataURL = "data:application/pdf;base64,Zm9v"
	prepared := PrepareResponsesInputItems([]ResponseItem{
		{
			Type:   ResponseItemTypeFunctionCallOutput,
			CallID: textutil.Value("call_1"),
			Name:   textutil.Value(string(toolspec.ToolViewImage)),
			Output: json.RawMessage(`[{"type":"input_file","file_data":"data:application/pdf;base64,Zm9v","filename":"doc.pdf"}]`),
		},
	})
	if len(prepared) != 2 {
		t.Fatalf("expected provider lifecycle to materialize 2 items, got %d", len(prepared))
	}
	items := mustBuildResponsesInput(t, prepared)
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}

	jsonItems := mustMarshalItems(t, items)
	if got := jsonItems[0]["type"]; got != "function_call_output" {
		t.Fatalf("expected function_call_output item, got %#v", got)
	}
	if output, ok := jsonItems[0]["output"].([]any); ok {
		for _, partRaw := range output {
			part, partOK := partRaw.(map[string]any)
			if !partOK {
				continue
			}
			if got := part["type"]; got == "input_file" {
				t.Fatalf("did not expect input_file inside function_call_output.output after promotion")
			}
		}
	}
	if output, ok := jsonItems[0]["output"].(string); !ok || strings.TrimSpace(output) == "" {
		t.Fatalf("expected non-empty string output for promoted file item, got %#v", jsonItems[0]["output"])
	}
	if got := jsonItems[1]["role"]; got != "user" {
		t.Fatalf("expected promoted user role, got %#v", got)
	}
	content, ok := jsonItems[1]["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("expected one promoted content item, got %#v", jsonItems[1]["content"])
	}
	part, ok := content[0].(map[string]any)
	if !ok {
		t.Fatalf("expected promoted content object, got %#v", content[0])
	}
	if got := part["type"]; got != "input_file" {
		t.Fatalf("expected promoted input_file content, got %#v", got)
	}
	if got := part["file_data"]; got != pdfDataURL {
		t.Fatalf("unexpected file_data in promoted content: %#v", got)
	}
	if got := part["filename"]; got != "doc.pdf" {
		t.Fatalf("unexpected filename in promoted content: %#v", got)
	}
}

func TestBuildResponsesInputRejectsUnpreparedItemsWithTypedDiagnostics(t *testing.T) {
	tests := []struct {
		name      string
		item      ResponseItem
		state     ResponsesInputPreparationDetail
		invariant ResponsesInputPreparationDetail
	}{
		{
			name: "view image output missing raw",
			item: ResponseItem{
				Type:   ResponseItemTypeFunctionCallOutput,
				CallID: textutil.Value("call_1"),
				Name:   textutil.Value(string(toolspec.ToolViewImage)),
				Output: json.RawMessage(`[{"type":"input_file","file_data":"data:application/pdf;base64,Zm9v","filename":"doc.pdf"}]`),
			},
			state:     ResponsesInputPreparationMissingRaw,
			invariant: ResponsesInputPreparationMissingRaw,
		},
		{
			name:      "message missing content",
			item:      ResponseItem{Type: ResponseItemTypeMessage, Role: textutil.Value(RoleUser)},
			state:     ResponsesInputPreparationMissingRaw,
			invariant: ResponsesInputInvariantEmptyContent,
		},
		{
			name:      "invalid raw",
			item:      ResponseItem{Type: ResponseItemTypeMessage, Role: textutil.Value(RoleUser), Content: textutil.Value("hello"), Raw: json.RawMessage(`{`)},
			state:     ResponsesInputPreparationInvalidRaw,
			invariant: ResponsesInputPreparationInvalidRaw,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := buildResponsesInput([]ResponseItem{tt.item})
			if !errors.Is(err, ErrResponsesInputItemUnprepared) {
				t.Fatalf("expected unprepared input error, got %v", err)
			}
			var preparationErr *ResponsesInputItemPreparationError
			if !errors.As(err, &preparationErr) {
				t.Fatalf("expected typed preparation error, got %T", err)
			}
			var expectedName, expectedCallID *string
			if tt.item.Name != nil {
				expectedName = textutil.OptionalTrimmedString(*tt.item.Name)
			}
			if tt.item.CallID != nil {
				expectedCallID = textutil.OptionalTrimmedString(*tt.item.CallID)
			}
			if preparationErr.Index != 0 ||
				preparationErr.Type != tt.item.Type ||
				!reflect.DeepEqual(preparationErr.Name, expectedName) ||
				!reflect.DeepEqual(preparationErr.CallID, expectedCallID) ||
				preparationErr.State != tt.state ||
				preparationErr.Invariant != tt.invariant {
				t.Fatalf("unexpected preparation error: %+v", preparationErr)
			}
		})
	}
}

func TestBuildResponsesInput_MessageToolOutputPromotesPDFToInputMessage(t *testing.T) {
	const pdfDataURL = "data:application/pdf;base64,Zm9v"
	items := mustBuildResponsesInput(t, ItemsFromMessages([]Message{
		{
			Role:       RoleTool,
			ToolCallID: (*runtimeids.ToolCallID)(textutil.Value("call_1")),
			Name:       textutil.Value(string(toolspec.ToolViewImage)),
			Content:    textutil.Value(`[{"type":"input_file","file_data":"data:application/pdf;base64,Zm9v","filename":"doc.pdf"}]`),
		},
	}))
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}

	jsonItems := mustMarshalItems(t, items)
	if got := jsonItems[0]["type"]; got != "function_call_output" {
		t.Fatalf("expected function_call_output item, got %#v", got)
	}
	if _, ok := jsonItems[0]["output"].([]any); ok {
		t.Fatalf("expected string output for promoted view_image PDF, got array")
	}
	if got := jsonItems[1]["role"]; got != "user" {
		t.Fatalf("expected promoted user role, got %#v", got)
	}
	content, ok := jsonItems[1]["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("expected one promoted content item, got %#v", jsonItems[1]["content"])
	}
	part, ok := content[0].(map[string]any)
	if !ok {
		t.Fatalf("expected promoted content object, got %#v", content[0])
	}
	if got := part["type"]; got != "input_file" {
		t.Fatalf("expected promoted input_file content, got %#v", got)
	}
	if got := part["file_data"]; got != pdfDataURL {
		t.Fatalf("unexpected promoted file_data: %#v", got)
	}
	if got := part["filename"]; got != "doc.pdf" {
		t.Fatalf("unexpected promoted filename: %#v", got)
	}
}

func TestBuildResponsesInput_CanonicalNonViewImageToolOutputKeepsStructuredInputFileItems(t *testing.T) {
	items := mustBuildResponsesInput(t, PrepareResponsesInputItems([]ResponseItem{
		{
			Type:   ResponseItemTypeFunctionCallOutput,
			CallID: textutil.Value("call_1"),
			Name:   textutil.Value(string(toolspec.ToolExecCommand)),
			Output: json.RawMessage(`[{"type":"input_file","file_data":"Zm9v","filename":"doc.pdf"}]`),
		},
	}))
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(items))
	}

	jsonItems := mustMarshalItems(t, items)
	if got := jsonItems[0]["type"]; got != "function_call_output" {
		t.Fatalf("expected function_call_output item, got %#v", got)
	}
	output, ok := jsonItems[0]["output"].([]any)
	if !ok || len(output) != 1 {
		t.Fatalf("expected structured output array, got %#v", jsonItems[0]["output"])
	}
	part, ok := output[0].(map[string]any)
	if !ok {
		t.Fatalf("expected structured output object, got %#v", output[0])
	}
	if got := part["type"]; got != "input_file" {
		t.Fatalf("expected input_file output content, got %#v", got)
	}
}

func TestServiceBaseURLUsesResolvedSubscription(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionChatGPT}))
	got := transport.serviceBaseURL()
	if got != strings.TrimSuffix(codexResponsesEndpoint, "/responses") {
		t.Fatalf("expected oauth base endpoint %q, got %q", strings.TrimSuffix(codexResponsesEndpoint, "/responses"), got)
	}
}

func TestServiceBaseURL_ExplicitBaseURLOverridesOAuthEndpoint(t *testing.T) {
	transport := newTestHTTPTransport(t, oauthStaticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value("http://localhost:8001/v1")}))
	got := transport.serviceBaseURL()
	if got != "http://localhost:8001/v1" {
		t.Fatalf("expected explicit base url to override oauth endpoint, got %q", got)
	}
}

func TestNewOpenAIProviderClientCanonicalizesBareDefaultOpenAIBaseURL(t *testing.T) {
	client, err := newResponsesProviderClient(ProviderClientOptions{Auth: staticAuth{}, Registration: testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value("https://api.openai.com")})})
	if err != nil {
		t.Fatalf("new openai provider client: %v", err)
	}
	openAIClient := openAIClientFromProvider(t, client)
	transport, ok := openAIClient.transport.(*HTTPTransport)
	if !ok {
		t.Fatalf("expected *HTTPTransport, got %T", openAIClient.transport)
	}
	if got := transport.serviceBaseURL(); got != defaultOpenAIBaseURL {
		t.Fatalf("service base url = %q, want %q", got, defaultOpenAIBaseURL)
	}
}

func TestGenerateSendsConfiguredProviderIdentityHeaders(t *testing.T) {
	requestHeaders := make(chan http.Header, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestHeaders <- r.Header.Clone()
		serveResponsesTestWebsocket(t, w, r, func(json.RawMessage) []string { return []string{completedResponseSSEJSON} })
	}))
	defer server.Close()

	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	transport.Client = newRewritingHTTPClient(t, server)
	transport.ProviderIdentifier = "acme_agent"

	if _, err := transport.Generate(context.Background(), ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic, Model: "gpt-6-sol", SessionID: textutil.Value("session-1"), ReasoningEffort: "high"}, StreamCallbacks{}); err != nil {
		t.Fatalf("generate: %v", err)
	}
	headers := <-requestHeaders
	if got := headers.Get("originator"); got != "acme_agent" {
		t.Fatalf("originator = %q, want acme_agent", got)
	}
	if got, want := headers.Get("User-Agent"), "acme_agent/"+config.Version; got != want {
		t.Fatalf("User-Agent = %q, want %q", got, want)
	}
	if got := headers.Get("session-id"); got != "session-1" {
		t.Fatalf("session-id = %q, want session-1", got)
	}
}

func TestNewOpenAIProviderContractErrorPreservesMissingResponseStatus(t *testing.T) {
	cause := errors.New("invalid provider response")
	err := newOpenAIProviderContractError("openai-compatible", nil, cause)
	if !errors.Is(err, cause) {
		t.Fatalf("provider contract error does not preserve cause: %v", err)
	}
	var missingStatus *ProviderAPIError
	if !errors.As(err, &missingStatus) || missingStatus.StatusCode != nil {
		t.Fatalf("error = %T, want typed missing-status provider contract error", err)
	}
}

func openaiTestOptionalString(value string) *string {
	return &value
}

func TestResolveAuth_RejectsMissingCredentialsAtExplicitEndpoint(t *testing.T) {
	transport := newTestHTTPTransport(t, missingAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value("http://127.0.0.1:8080/v1")}))

	_, _, err := transport.resolveAuth(context.Background())
	if !errors.Is(err, auth.ErrAuthNotConfigured) {
		t.Fatalf("missing credentials must fail: %v", err)
	}
}

func TestGenerate_ExplicitBaseURLAllowsAnonymousRequests(t *testing.T) {
	authHeaderErrs := make(chan error, 1)
	var capturedHeaders http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedHeaders = r.Header.Clone()
		if r.URL.Path != "/v1/responses" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if got := strings.TrimSpace(r.Header.Get("Authorization")); got != "" {
			authHeaderErrs <- fmt.Errorf("expected anonymous request without Authorization header, got %q", got)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_anon_1\",\"role\":\"assistant\",\"status\":\"completed\",\"phase\":\"final_answer\",\"content\":[{\"type\":\"output_text\",\"text\":\"hello from anonymous compatible server\"}]}}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_anon_1\",\"object\":\"response\",\"output\":[{\"type\":\"message\",\"id\":\"msg_anon_1\",\"role\":\"assistant\",\"status\":\"completed\",\"phase\":\"final_answer\",\"content\":[{\"type\":\"output_text\",\"text\":\"hello from anonymous compatible server\"}]}],\"usage\":{\"input_tokens\":11,\"output_tokens\":7,\"total_tokens\":18}}}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	transport := newTestHTTPTransport(t, anonymousAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value("https://example.openrouter.ai/v1")}))
	transport.Client = newRewritingHTTPClient(t, server)

	providerCaps, err := transport.ProviderCapabilities(context.Background())
	if err != nil {
		t.Fatalf("provider capabilities: %v", err)
	}
	if providerCaps.ProviderID != "openai-compatible" {
		t.Fatalf("expected openai-compatible provider capabilities, got %+v", providerCaps)
	}

	resp, err := transport.Generate(context.Background(), ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic,
		Model:     "vendor-custom-model",
		SessionID: textutil.Value("session-1"),
		Items:     PrepareResponsesInputItems([]ResponseItem{{Type: ResponseItemTypeMessage, Role: textutil.Value(RoleUser), Content: textutil.Value("hello")}}),
	}, StreamCallbacks{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	select {
	case err := <-authHeaderErrs:
		t.Fatal(err)
	default:
	}
	if optionalStringValue(resp.AssistantText) != "hello from anonymous compatible server" {
		t.Fatalf("assistant text = %q", optionalStringValue(resp.AssistantText))
	}
	if originator, userAgent, sessionID := capturedHeaders.Get("originator"), capturedHeaders.Get("User-Agent"), capturedHeaders.Get("session-id"); originator != transport.ProviderIdentifier || userAgent != transport.providerUserAgent() || sessionID != "session-1" {
		t.Fatalf("common identity headers = (%q, %q, %q), want originator, User-Agent, and session-1", originator, userAgent, sessionID)
	}
}

func TestBuildPayload_UsesTransportStoreSetting(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	transport.Store = true
	payload, err := transport.buildPayload(ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic, Model: "gpt-6-sol", ReasoningEffort: "high"}, OpenAIAuthMode{}, requireProviderCapabilities(t, transport, OpenAIAuthMode{}))
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}
	jsonPayload := mustMarshalObject(t, payload)
	if got, ok := jsonPayload["store"].(bool); !ok || !got {
		t.Fatalf("expected store=true in payload, got %#v", jsonPayload["store"])
	}
}

func TestBuildPayload_AddsNativeWebSearchToolWhenEnabled(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	payload, err := transport.buildPayload(ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic,
		Model:                   "gpt-6-sol",
		EnableNativeWebSearch:   true,
		SupportsReasoningEffort: true,
		ReasoningEffort:         "high",
	}, OpenAIAuthMode{}, requireProviderCapabilities(t, transport, OpenAIAuthMode{}))
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}

	jsonPayload := mustMarshalObject(t, payload)
	tools, ok := jsonPayload["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("expected one native tool, got %#v", jsonPayload["tools"])
	}
	tool, ok := tools[0].(map[string]any)
	if !ok {
		t.Fatalf("expected web search tool object, got %#v", tools[0])
	}
	if got := tool["type"]; got != "web_search" {
		t.Fatalf("expected web_search tool, got %#v", got)
	}
	if !reflect.DeepEqual(payload.Include, []responses.ResponseIncludable{
		responses.ResponseIncludableWebSearchCallResults,
		responses.ResponseIncludableWebSearchCallActionSources,
		responses.ResponseIncludableReasoningEncryptedContent,
	}) {
		t.Fatalf("unexpected hosted search includes: %v", payload.Include)
	}
}

func TestBuildPayloadRejectsRequiredToolChoiceForNonResponsesAdapter(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	_, err := transport.buildPayload(ResponsesRequest{
		Model:          "gpt-6-sol",
		ToolChoiceMode: ToolChoiceModeRequired,
		Tools:          []Tool{{Name: "shell", Schema: mustTestFunctionSchema(t, struct{}{})}}, ReasoningEffort: "high",
	}, OpenAIAuthMode{}, ProviderCapabilities{ProviderID: "anthropic"})
	if !errors.Is(err, ErrUnsupportedToolChoicePolicy) {
		t.Fatalf("buildPayload() error = %v, want ErrUnsupportedToolChoicePolicy", err)
	}
}

func TestBuildPayloadSerializesRequiredToolChoice(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	payload, err := transport.buildPayload(ResponsesRequest{
		Model:          "gpt-6-sol",
		ToolChoiceMode: ToolChoiceModeRequired,
		Tools:          []Tool{{Name: "shell", Schema: mustTestFunctionSchema(t, struct{}{})}}, ReasoningEffort: "high",
	}, OpenAIAuthMode{}, requireProviderCapabilities(t, transport, OpenAIAuthMode{}))
	if err != nil {
		t.Fatalf("buildPayload: %v", err)
	}
	jsonPayload := mustMarshalObject(t, payload)
	if got := jsonPayload["tool_choice"]; got != "required" {
		t.Fatalf("tool_choice = %#v, want required", got)
	}
}

func TestBuildPayloadSerializesAutomaticToolChoice(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	payload, err := transport.buildPayload(ResponsesRequest{
		Model:          "gpt-6-sol",
		ToolChoiceMode: ToolChoiceModeAutomatic,
		Tools:          []Tool{{Name: "shell", Schema: mustTestFunctionSchema(t, struct{}{})}}, ReasoningEffort: "high",
	}, OpenAIAuthMode{}, requireProviderCapabilities(t, transport, OpenAIAuthMode{}))
	if err != nil {
		t.Fatalf("buildPayload: %v", err)
	}
	jsonPayload := mustMarshalObject(t, payload)
	if got := jsonPayload["tool_choice"]; got != "auto" {
		t.Fatalf("tool_choice = %#v, want auto", got)
	}
}

func TestBuildPayloadRequiredToolChoicePreservesEffectiveToolsAndParallelSetting(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	caps := requireProviderCapabilities(t, transport, OpenAIAuthMode{})
	base := ResponsesRequest{
		Model:                 "gpt-6-sol",
		EnableNativeWebSearch: true,
		Tools: []Tool{
			{Name: "shell", Schema: mustTestFunctionSchema(t, struct{}{})},
			{Name: "patch", Schema: mustTestFunctionSchema(t, struct{}{})},
		}, ReasoningEffort: "high",
	}
	base.ToolChoiceMode = ToolChoiceModeAutomatic
	automatic, err := transport.buildPayload(base, OpenAIAuthMode{}, caps)
	if err != nil {
		t.Fatalf("build automatic payload: %v", err)
	}
	base.ToolChoiceMode = ToolChoiceModeRequired
	required, err := transport.buildPayload(base, OpenAIAuthMode{}, caps)
	if err != nil {
		t.Fatalf("build required payload: %v", err)
	}
	automaticJSON := mustMarshalObject(t, automatic)
	requiredJSON := mustMarshalObject(t, required)
	if !reflect.DeepEqual(automaticJSON["tools"], requiredJSON["tools"]) {
		t.Fatalf("tool declarations changed across modes\nautomatic=%#v\nrequired=%#v", automaticJSON["tools"], requiredJSON["tools"])
	}
	if automaticJSON["parallel_tool_calls"] != true || requiredJSON["parallel_tool_calls"] != true {
		t.Fatalf("parallel tool settings = automatic:%#v required:%#v", automaticJSON["parallel_tool_calls"], requiredJSON["parallel_tool_calls"])
	}
}

func TestBuildPayloadAcceptsRequiredToolChoiceWithHostedWebSearchOnly(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	payload, err := transport.buildPayload(ResponsesRequest{
		Model:                 "gpt-6-sol",
		ToolChoiceMode:        ToolChoiceModeRequired,
		EnableNativeWebSearch: true, ReasoningEffort: "high",
	}, OpenAIAuthMode{}, requireProviderCapabilities(t, transport, OpenAIAuthMode{}))
	if err != nil {
		t.Fatalf("buildPayload: %v", err)
	}
	jsonPayload := mustMarshalObject(t, payload)
	tools, ok := jsonPayload["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("tools = %#v, want hosted web search only", jsonPayload["tools"])
	}
}

func TestBuildPayloadRejectsRequiredToolChoiceWithoutMaterializedTools(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	_, err := transport.buildPayload(ResponsesRequest{
		Model:          "gpt-6-sol",
		ToolChoiceMode: ToolChoiceModeRequired, ReasoningEffort: "high",
	}, OpenAIAuthMode{}, requireProviderCapabilities(t, transport, OpenAIAuthMode{}))
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("buildPayload() error = %v, want ErrInvalidRequest", err)
	}
}

func TestBuildPayload_SerializesPatchAsCustomGrammarTool(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	payload, err := transport.buildPayload(ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic,
		Model: "gpt-6-sol",
		Tools: []Tool{{
			Name:        string(toolspec.ToolPatch),
			Description: "Apply edits to files using freeform patch syntax.",
			Custom:      &CustomToolFormat{Type: "grammar", Syntax: "lark", Definition: "start: \"x\""},
		}}, ReasoningEffort: "high",
	}, OpenAIAuthMode{}, requireProviderCapabilities(t, transport, OpenAIAuthMode{}))
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}

	jsonPayload := mustMarshalObject(t, payload)
	tools, ok := jsonPayload["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("expected one tool, got %#v", jsonPayload["tools"])
	}
	tool, ok := tools[0].(map[string]any)
	if !ok {
		t.Fatalf("expected tool object, got %#v", tools[0])
	}
	if got := tool["type"]; got != "custom" {
		t.Fatalf("expected custom tool type, got %#v", got)
	}
	if got := tool["name"]; got != string(toolspec.ToolPatch) {
		t.Fatalf("expected patch tool name, got %#v", got)
	}
	if _, ok := tool["parameters"]; ok {
		t.Fatalf("custom patch tool must not include JSON parameters: %#v", tool)
	}
	format, ok := tool["format"].(map[string]any)
	if !ok {
		t.Fatalf("expected custom format object, got %#v", tool["format"])
	}
	if format["type"] != "grammar" || format["syntax"] != "lark" || format["definition"] != "start: \"x\"" {
		t.Fatalf("unexpected custom format: %#v", format)
	}
}

func TestBuildPayload_UsesExplicitPatchCustomGrammarTool(t *testing.T) {
	transport := newTestHTTPTransport(t, oauthStaticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionChatGPT}))

	mode := OpenAIAuthMode{IsOAuth: true, AccountID: "acc-1"}
	payload, err := transport.buildPayload(ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic,
		Model: "gpt-6-astra",
		Tools: []Tool{
			{Name: string(toolspec.ToolExecCommand), Description: "shell", Schema: mustTestFunctionSchema(t, struct{}{})},
			{Name: string(toolspec.ToolPatch), Description: "patch", Custom: &CustomToolFormat{Type: "grammar", Syntax: "lark", Definition: PatchToolLarkGrammar}},
		}, ReasoningEffort: "high",
	}, mode, requireProviderCapabilities(t, transport, mode))
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}

	jsonPayload := mustMarshalObject(t, payload)
	if got, ok := jsonPayload["parallel_tool_calls"].(bool); !ok || !got {
		t.Fatalf("expected parallel_tool_calls=true, got %#v", jsonPayload["parallel_tool_calls"])
	}
	tools, ok := jsonPayload["tools"].([]any)
	if !ok || len(tools) != 2 {
		t.Fatalf("expected two tools, got %#v", jsonPayload["tools"])
	}
	names := make([]string, 0, len(tools))
	for idx, raw := range tools {
		tool, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("expected tool object, got %#v", raw)
		}
		if idx == 0 {
			if got := tool["type"]; got != "function" {
				t.Fatalf("expected shell function tool, got %#v", got)
			}
		}
		name, ok := tool["name"].(string)
		if !ok {
			t.Fatalf("expected function name, got %#v", tool["name"])
		}
		names = append(names, name)
	}
	if !reflect.DeepEqual(names, []string{string(toolspec.ToolExecCommand), string(toolspec.ToolPatch)}) {
		t.Fatalf("tool names = %+v, want raw requested names only", names)
	}
	patchTool, ok := tools[1].(map[string]any)
	if !ok {
		t.Fatalf("expected patch tool object, got %#v", tools[1])
	}
	if got := patchTool["type"]; got != "custom" {
		t.Fatalf("expected patch custom tool, got %#v", got)
	}
	format, ok := patchTool["format"].(map[string]any)
	if !ok || format["type"] != "grammar" || format["syntax"] != "lark" {
		t.Fatalf("expected patch grammar format, got %#v", patchTool["format"])
	}
	if _, ok := patchTool["parameters"]; ok {
		t.Fatalf("custom patch tool must not include legacy JSON parameters: %#v", patchTool)
	}
}

func TestBuildFunctionToolParamRejectsBlankCustomToolName(t *testing.T) {
	_, err := buildFunctionToolParam(Tool{
		Name:   "   ",
		Custom: &CustomToolFormat{Type: "grammar", Syntax: "lark", Definition: "start: \"x\""},
	})
	if !errors.Is(err, ErrCustomToolNameRequired) {
		t.Fatalf("error = %v, want blank custom tool name rejection", err)
	}
}

func TestBuildPayload_DoesNotAddNativeWebSearchToolWhenDisabled(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	payload, err := transport.buildPayload(ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic,
		Model:                 "gpt-6-sol",
		EnableNativeWebSearch: false, ReasoningEffort: "high",
	}, OpenAIAuthMode{}, requireProviderCapabilities(t, transport, OpenAIAuthMode{}))
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}

	jsonPayload := mustMarshalObject(t, payload)
	if _, ok := jsonPayload["tools"]; ok {
		t.Fatalf("expected no tools in payload, got %#v", jsonPayload["tools"])
	}
	for _, include := range payload.Include {
		if include == responses.ResponseIncludableWebSearchCallResults || include == responses.ResponseIncludableWebSearchCallActionSources {
			t.Fatalf("unexpected search include without hosted search: %v", payload.Include)
		}
	}
}

func TestBuildPayload_SetsPromptCacheKey(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	payload, err := transport.buildPayload(ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic,
		Model:          "gpt-6-sol",
		PromptCacheKey: "cache-key-1", ReasoningEffort: "high",
	}, OpenAIAuthMode{}, requireProviderCapabilities(t, transport, OpenAIAuthMode{}))
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}

	jsonPayload := mustMarshalObject(t, payload)
	if got := jsonPayload["prompt_cache_key"]; got != "cache-key-1" {
		t.Fatalf("expected prompt_cache_key=cache-key-1, got %#v", got)
	}
}

func TestBuildPayload_DoesNotSetPromptCacheKeyForOpenAICompatibleProvider(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	payload, err := transport.buildPayload(ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic,
		Model:          "gpt-6-sol",
		PromptCacheKey: "cache-key-1", ReasoningEffort: "high",
	}, OpenAIAuthMode{}, ProviderCapabilities{
		ProviderID:           "openai-compatible",
		SupportsResponsesAPI: true,
		IsOpenAIFirstParty:   false,
	})
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}

	jsonPayload := mustMarshalObject(t, payload)
	if _, ok := jsonPayload["prompt_cache_key"]; ok {
		t.Fatalf("expected prompt_cache_key omitted for openai-compatible provider, got %#v", jsonPayload["prompt_cache_key"])
	}
}

func TestPrepareResponsesInputItemsPreservesReasoningPresentationBytes(t *testing.T) {
	raw := json.RawMessage(`{"type":"reasoning","id":"reason_1","summary":[{"type":"summary_text","text":"**raw reasoning**"}],"encrypted_content":"enc"}`)
	prepared := PrepareResponsesInputItems([]ResponseItem{{
		Type: ResponseItemTypeReasoning, ID: textutil.Value("reason_1"), Raw: raw,
	}})
	if len(prepared) != 1 || string(prepared[0].Raw) != string(raw) {
		t.Fatalf("prepared reasoning bytes = %q, want %q", prepared[0].Raw, raw)
	}
}
