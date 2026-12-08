package llm

import (
	"context"
	"core/shared/config"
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

	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/openai/openai-go/v3/responses"
)

func TestBuildPayload_AppliesStructuredOutputJSONSchema(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	payload, err := transport.buildPayload(ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic,
		Model: "gpt-6-sol",
		StructuredOutput: &StructuredOutput{
			Name:   "reviewer_suggestions",
			Schema: mustTestStructuredSchema(t, testReviewerStructuredOutput{}),
		}, ReasoningEffort: "high",
	}, OpenAIAuthMode{}, requireProviderCapabilities(t, transport, OpenAIAuthMode{}))
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}

	jsonPayload := mustMarshalObject(t, payload)
	text, ok := jsonPayload["text"].(map[string]any)
	if !ok {
		t.Fatalf("expected text config in payload, got %#v", jsonPayload["text"])
	}
	format, ok := text["format"].(map[string]any)
	if !ok {
		t.Fatalf("expected text.format config in payload, got %#v", text["format"])
	}
	if format["type"] != "json_schema" {
		t.Fatalf("expected text.format.type=json_schema, got %#v", format["type"])
	}
	if format["name"] != "reviewer_suggestions" {
		t.Fatalf("expected text.format.name=reviewer_suggestions, got %#v", format["name"])
	}
	if strict, ok := format["strict"].(bool); !ok || !strict {
		t.Fatalf("expected text.format.strict=true, got %#v", format["strict"])
	}
}

func TestBuildPayload_ForwardsPreparedStructuredOutputSchemaUnchanged(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	prepared := mustTestStructuredSchema(t, testWorkflowStructuredOutput{})
	payload, err := transport.buildPayload(ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic,
		Model: "gpt-6-sol",
		StructuredOutput: &StructuredOutput{
			Name:   "workflow_completion",
			Schema: prepared,
		}, ReasoningEffort: "high",
	}, OpenAIAuthMode{}, requireProviderCapabilities(t, transport, OpenAIAuthMode{}))
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}

	got := structuredOutputPayloadSchema(t, mustMarshalObject(t, payload))
	want := mustDecodeSchemaObject(t, prepared.JSON())
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("structured output schema changed in transport\ngot=%#v\nwant=%#v", got, want)
	}
}

func structuredOutputPayloadSchema(t *testing.T, jsonPayload map[string]any) map[string]any {
	t.Helper()
	text, ok := jsonPayload["text"].(map[string]any)
	if !ok {
		t.Fatalf("expected text config in payload, got %#v", jsonPayload["text"])
	}
	format, ok := text["format"].(map[string]any)
	if !ok {
		t.Fatalf("expected text.format config in payload, got %#v", text["format"])
	}
	schema, ok := format["schema"].(map[string]any)
	if !ok {
		t.Fatalf("expected text.format.schema object, got %#v", format["schema"])
	}
	return schema
}

func mustDecodeSchemaObject(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("decode prepared schema: %v", err)
	}
	return schema
}

func TestBuildPayload_AppliesConfiguredModelVerbosityForSupportedModels(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	transport.ModelVerbosity = "high"
	payload, err := transport.buildPayload(ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic, Model: "gpt-6-sol", ReasoningEffort: "high"}, OpenAIAuthMode{}, requireProviderCapabilities(t, transport, OpenAIAuthMode{}))
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}

	jsonPayload := mustMarshalObject(t, payload)
	text, ok := jsonPayload["text"].(map[string]any)
	if !ok {
		t.Fatalf("expected text config in payload, got %#v", jsonPayload["text"])
	}
	if got := text["verbosity"]; got != "high" {
		t.Fatalf("expected text.verbosity=high, got %#v", got)
	}
}

func TestBuildPayload_MergesConfiguredModelVerbosityWithStructuredOutput(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	transport.ModelVerbosity = "low"
	payload, err := transport.buildPayload(ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic,
		Model: "gpt-6-sol",
		StructuredOutput: &StructuredOutput{
			Name:   "reviewer_suggestions",
			Schema: mustTestStructuredSchema(t, testReviewerStructuredOutput{}),
		}, ReasoningEffort: "high",
	}, OpenAIAuthMode{}, requireProviderCapabilities(t, transport, OpenAIAuthMode{}))
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}

	jsonPayload := mustMarshalObject(t, payload)
	text, ok := jsonPayload["text"].(map[string]any)
	if !ok {
		t.Fatalf("expected text config in payload, got %#v", jsonPayload["text"])
	}
	if got := text["verbosity"]; got != "low" {
		t.Fatalf("expected text.verbosity=low, got %#v", got)
	}
	if _, ok := text["format"].(map[string]any); !ok {
		t.Fatalf("expected text.format to remain present, got %#v", text["format"])
	}
}

func TestBuildPayload_AppliesReasoningEffortForOpenAIModels(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	payload, err := transport.buildPayload(ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic,
		Model:           "gpt-6-sol",
		ReasoningEffort: "xhigh",
	}, OpenAIAuthMode{}, requireProviderCapabilities(t, transport, OpenAIAuthMode{}))
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}
	if payload.Reasoning.Effort != "xhigh" {
		t.Fatalf("expected effort xhigh, got %q", payload.Reasoning.Effort)
	}
	if payload.Reasoning.Summary != "concise" {
		t.Fatalf("expected concise reasoning summary, got %q", payload.Reasoning.Summary)
	}
	if len(payload.Include) != 1 || payload.Include[0] != responses.ResponseIncludableReasoningEncryptedContent {
		t.Fatalf("expected reasoning.encrypted_content include, got %+v", payload.Include)
	}
}

func TestBuildPayload_SkipsReasoningSummaryForUnknownModels(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	payload, err := transport.buildPayload(ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic,
		Model:           "custom-model",
		ReasoningEffort: "high",
	}, OpenAIAuthMode{}, requireProviderCapabilities(t, transport, OpenAIAuthMode{}))
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}
	if payload.Reasoning.Effort != "high" {
		t.Fatalf("expected reasoning payload for unknown model, got %+v", payload.Reasoning)
	}
	if payload.Reasoning.Summary != "" {
		t.Fatalf("expected reasoning.summary to be omitted for unknown model, got %q", payload.Reasoning.Summary)
	}
	if len(payload.Include) == 0 {
		t.Fatalf("expected encrypted reasoning include for unknown model, got %+v", payload.Include)
	}

	jsonPayload := mustMarshalObject(t, payload)
	reasoning, ok := jsonPayload["reasoning"].(map[string]any)
	if !ok {
		t.Fatalf("expected reasoning to be present for unknown model, got %+v", jsonPayload)
	}
	if _, ok := reasoning["summary"]; ok {
		t.Fatalf("expected reasoning.summary omitted for unknown model, got %+v", reasoning)
	}
}

func TestBuildPayload_AppliesFastModeForOpenAIProvider(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	capabilities := ProviderCapabilities{
		ProviderID: "openai-compatible", SupportsResponsesAPI: true, SupportsFastMode: true,
	}
	payload, err := transport.buildPayload(ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic,
		Model:    "gpt-6-sol",
		FastMode: true, ReasoningEffort: "high",
	}, OpenAIAuthMode{}, capabilities)
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}
	if payload.ServiceTier != responses.ResponseNewParamsServiceTierPriority {
		t.Fatalf("expected priority service tier for a fast-mode-capable connection, got %q", payload.ServiceTier)
	}

	jsonPayload := mustMarshalObject(t, payload)
	if got := jsonPayload["service_tier"]; got != "priority" {
		t.Fatalf("expected service_tier=priority, got %#v", got)
	}

	unsupportedPayload, err := transport.buildPayload(ResponsesRequest{
		ToolChoiceMode: ToolChoiceModeAutomatic, Model: "gpt-6-sol", FastMode: true, ReasoningEffort: "high",
	}, OpenAIAuthMode{}, ProviderCapabilities{
		ProviderID: "openai", SupportsResponsesAPI: true, IsOpenAIFirstParty: true,
	})
	if err != nil {
		t.Fatalf("build payload without the fast-mode capability: %v", err)
	}
	if unsupportedPayload.ServiceTier != "" {
		t.Fatalf("service tier without fast-mode capability = %q, want omitted", unsupportedPayload.ServiceTier)
	}
}

func TestBuildResponsesInput_AssistantReasoningItemsUseEncryptedContentOnly(t *testing.T) {
	items := mustBuildResponsesInput(t, ItemsFromMessages([]Message{
		{
			Role:    RoleAssistant,
			Content: textutil.Value("a1"),
			ReasoningItems: []ReasoningItem{
				{ID: "rs_1", EncryptedContent: "enc_1"},
			},
		},
	}))
	if len(items) != 2 {
		t.Fatalf("expected assistant message + reasoning item, got %d", len(items))
	}

	jsonItems := mustMarshalItems(t, items)
	second := jsonItems[1]
	if second["type"] != "reasoning" {
		t.Fatalf("expected reasoning item type, got %#v", second["type"])
	}
	if second["id"] != "rs_1" {
		t.Fatalf("expected reasoning id rs_1, got %#v", second["id"])
	}
	if second["encrypted_content"] != "enc_1" {
		t.Fatalf("expected encrypted content enc_1, got %#v", second["encrypted_content"])
	}
	if _, present := second["content"]; present {
		t.Fatalf("encrypted-only reasoning unexpectedly included plaintext content: %#v", second["content"])
	}
	if text, ok := second["text"].(string); ok && strings.TrimSpace(text) != "" {
		t.Fatalf("expected no reasoning text to be serialized, got %q", text)
	}
}

func TestBuildPayload_ForwardsPreparedFunctionSchemaUnchanged(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	prepared := mustTestFunctionSchema(t, testNestedFunctionInput{})
	payload, err := transport.buildPayload(ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic,
		Model: "gpt-6-sol",
		Tools: []Tool{
			{
				Name:   "ask_question",
				Schema: prepared,
			},
		}, ReasoningEffort: "high",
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
		t.Fatalf("unexpected tool value: %#v", tools[0])
	}
	if strict, ok := tool["strict"].(bool); !ok || strict {
		t.Fatalf("expected function tool strict=false, got %#v", tool["strict"])
	}
	got, ok := tool["parameters"].(map[string]any)
	if !ok {
		t.Fatalf("expected parameters object, got %#v", tool["parameters"])
	}
	want := mustDecodeSchemaObject(t, prepared.JSON())
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("function schema changed in transport\ngot=%#v\nwant=%#v", got, want)
	}
}

func TestBuildResponsesInput_CanonicalCompactionItemRoundTrip(t *testing.T) {
	items := mustBuildResponsesInput(t, PrepareResponsesInputItems([]ResponseItem{
		{Type: ResponseItemTypeMessage, Role: textutil.Value(RoleUser), Content: textutil.Value("u1")},
		{Type: ResponseItemTypeCompaction, ID: textutil.Value("cmp_1"), EncryptedContent: textutil.Value("enc_1")},
	}))
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
	jsonItems := mustMarshalItems(t, items)
	if got := contentTypeAt(t, jsonItems[0]); got != "input_text" {
		t.Fatalf("expected user input text content, got %q", got)
	}
	if got := jsonItems[0]["role"]; got != "user" {
		t.Fatalf("expected user role, got %#v", got)
	}
	if got := jsonItems[1]["type"]; got != "compaction" {
		t.Fatalf("expected compaction item, got %#v", got)
	}
	if got := jsonItems[1]["encrypted_content"]; got != "enc_1" {
		t.Fatalf("unexpected compaction encrypted content: %#v", got)
	}
}

func TestParseOutputItems_PreservesCompactionItem(t *testing.T) {
	raw := []byte(`[
		{
			"type":"message",
			"role":"user",
			"id":"msg_1",
			"content":[{"type":"input_text","text":"hello"}]
		},
		{
			"type":"compaction",
			"id":"cmp_1",
			"encrypted_content":"enc_1"
		}
	]`)
	var output []responses.ResponseOutputItemUnion
	if err := json.Unmarshal(raw, &output); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	items, assistantText, assistantPhase, _, toolCalls, reasoning, reasoningItems, err := parseOutputItems(output, openAIResponsesPolicy{})
	if err != nil {
		t.Fatalf("parse output: %v", err)
	}
	if assistantText != nil {
		t.Fatalf("expected no assistant text, got %#v", assistantText)
	}
	if assistantPhase != "" {
		t.Fatalf("expected empty assistant phase, got %q", assistantPhase)
	}
	if len(toolCalls) != 0 || len(reasoning) != 0 || len(reasoningItems) != 0 {
		t.Fatalf("expected no tool/reasoning outputs, got calls=%d reasoning=%d encrypted=%d", len(toolCalls), len(reasoning), len(reasoningItems))
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 canonical items, got %d", len(items))
	}
	if items[1].Type != ResponseItemTypeCompaction || items[1].EncryptedContent == nil || *items[1].EncryptedContent != "enc_1" {
		t.Fatalf("unexpected compaction item: %+v", items[1])
	}
}

func TestParseOutputItems_UsesLastAssistantMessageWhenMultipleUnphased(t *testing.T) {
	raw := []byte(`[
		{
			"type":"message",
			"role":"assistant",
			"id":"msg_1",
			"content":[{"type":"output_text","text":"working..."}]
		},
		{
			"type":"message",
			"role":"assistant",
			"id":"msg_2",
			"content":[{"type":"output_text","text":"done"}]
		}
	]`)
	var output []responses.ResponseOutputItemUnion
	if err := json.Unmarshal(raw, &output); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	_, assistantText, assistantPhase, _, _, _, _, err := parseOutputItems(output, openAIResponsesPolicy{})
	if err != nil {
		t.Fatalf("parse output: %v", err)
	}
	if optionalStringValue(assistantText) != "done" {
		t.Fatalf("assistantText = %#v, want done", assistantText)
	}
	if assistantPhase != "" {
		t.Fatalf("assistantPhase = %q, want empty", assistantPhase)
	}
}

func TestParseOutputItems_UsesTrailingAssistantPhaseBlock(t *testing.T) {
	raw := []byte(`[
		{
			"type":"message",
			"role":"assistant",
			"id":"msg_1",
			"phase":"commentary",
			"content":[{"type":"output_text","text":"prep"}]
		},
		{
			"type":"message",
			"role":"assistant",
			"id":"msg_2",
			"phase":"final_answer",
			"content":[{"type":"output_text","text":"final-1"}]
		},
		{
			"type":"message",
			"role":"assistant",
			"id":"msg_3",
			"phase":"final_answer",
			"content":[{"type":"output_text","text":"final-2"}]
		}
	]`)
	var output []responses.ResponseOutputItemUnion
	if err := json.Unmarshal(raw, &output); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	_, assistantText, assistantPhase, _, _, _, _, err := parseOutputItems(output, openAIResponsesPolicy{})
	if err != nil {
		t.Fatalf("parse output: %v", err)
	}
	if optionalStringValue(assistantText) != "final-1final-2" {
		t.Fatalf("assistantText = %#v, want final-1final-2", assistantText)
	}
	if assistantPhase != MessagePhaseFinal {
		t.Fatalf("assistantPhase = %q, want %q", assistantPhase, MessagePhaseFinal)
	}
}

func TestCompactRequestUsesSelectedProtocol(t *testing.T) {
	for _, protocol := range []config.ConnectionProtocol{config.ConnectionResponses, config.ConnectionGrokCLIProxy, config.ConnectionGrokOAuthAPI, config.ConnectionGrokAPIKey} {
		t.Run(string(protocol), func(t *testing.T) {
			standard := protocol != config.ConnectionResponses
			var captured map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path := "/v1/responses"
				if standard {
					path += "/compact"
				}
				if r.URL.Path != path {
					http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
					return
				}
				if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				response := `{"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15},"output":[{"type":"compaction","id":"cmp_1","encrypted_content":"enc_1","opaque_extension":{"keep":true}}]}`
				if standard {
					response = `{"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15},"output":[{"type":"message","role":"user","content":[{"type":"input_text","text":"retained"}],"opaque_extension":{"keep":true}},{"type":"compaction","id":"cmp_1","encrypted_content":"enc_1","opaque_extension":{"keep":true}},{"type":"compaction","id":"cmp_2","encrypted_content":"enc_2"}]}`
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, response)
				} else {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, `data: {"type":"response.output_item.done","output_index":0,"item":{"type":"compaction","id":"cmp_1","encrypted_content":"enc_1","opaque_extension":{"keep":true}}}`+"\n\n")
					_, _ = io.WriteString(w, `data: {"type":"response.completed","response":`+response+"}\n\n")
				}
			}))
			t.Cleanup(server.Close)

			transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

			transport.Client = newRewritingHTTPClient(t, server)
			if standard {
				definition := config.ProviderConnection{Protocol: protocol}
				if protocol == config.ConnectionGrokAPIKey {
					definition.EnvironmentVariable = textutil.Value("GROK_KEY")
				}
				selected, err := ResolveConnectionVariant(definition)
				if err != nil {
					t.Fatal(err)
				}
				transport = newTestHTTPTransport(t, staticAuth{}, selected)
				transport.Client = newRewritingHTTPClient(t, server)
			}

			resp, err := transport.Compact(context.Background(), ResponsesRequest{
				Model:                   "gpt-6-sol",
				SessionID:               textutil.Value("test-session"),
				PromptCacheKey:          "session-cache-key",
				FastMode:                true,
				SystemPrompt:            "system instructions",
				ReasoningEffort:         "high",
				SupportsReasoningEffort: true,
				Temperature:             0.4,
				MaxTokens:               128,
				ToolChoiceMode:          ToolChoiceModeAutomatic,
				Tools:                   []Tool{{Name: "exec_command", Schema: mustTestFunctionSchema(t, struct{}{})}},
				Items: PrepareResponsesInputItems([]ResponseItem{
					{Type: ResponseItemTypeMessage, Role: textutil.Value(RoleUser), Content: textutil.Value("u1")},
				}),
			})
			if protocol == config.ConnectionGrokCLIProxy {
				if err == nil || captured != nil {
					t.Fatalf("unsupported proxy compaction must fail without dispatch: %v, %+v", err, captured)
				}
				return
			}
			if err != nil {
				t.Fatalf("compact request failed: %v", err)
			}
			checkpointIndex := 0
			if standard {
				checkpointIndex = 1
				if len(resp.OutputItems) != 3 || resp.OutputItems[0].Type != ResponseItemTypeMessage ||
					optionalStringValue(resp.OutputItems[2].EncryptedContent) != "enc_2" {
					t.Fatalf("provider bundle changed: %+v", resp)
				}
			} else if len(resp.OutputItems) != 1 {
				t.Fatalf("OpenAI checkpoint count = %d", len(resp.OutputItems))
			}
			if resp.OutputItems[checkpointIndex].Type != ResponseItemTypeCompaction {
				t.Fatalf("expected compact output item, got %+v", resp.OutputItems)
			}
			var raw struct {
				Extension *struct{ Keep bool } `json:"opaque_extension"`
			}
			if err := json.Unmarshal(resp.OutputItems[checkpointIndex].Raw, &raw); err != nil || raw.Extension == nil || !raw.Extension.Keep {
				t.Fatalf("lost opaque checkpoint: %s, %v", resp.OutputItems[checkpointIndex].Raw, err)
			}
			if resp.ProviderEvidence.Usage == nil {
				t.Fatal("compaction omitted provider usage evidence")
			}
			if resp.ProviderEvidence.RequestedServiceTier == nil || *resp.ProviderEvidence.RequestedServiceTier != "priority" {
				t.Fatal("compaction omitted requested priority evidence")
			}
			if standard {
				if captured["prompt_cache_key"] != "session-cache-key" || captured["service_tier"] != "priority" ||
					captured["instructions"] != "system instructions" || captured["max_output_tokens"] != float64(128) ||
					captured["temperature"] != 0.4 || captured["context_management"] != nil {
					t.Fatalf("standard compaction controls changed: %+v", captured)
				}
				if _, present := captured["stream"]; present {
					t.Fatal("standard compaction must not stream")
				}
			} else if captured["stream"] != true {
				t.Fatalf("stream = %#v, want true", captured["stream"])
			}
			input, ok := captured["input"].([]any)
			tools, okTools := captured["tools"].([]any)
			if !okTools || len(tools) != 1 || captured["instructions"] != "system instructions" || captured["tool_choice"] != "auto" {
				t.Fatalf("compaction changed cache-snapshotted instructions/tools: %+v", captured)
			}
			expectedInputs := 2
			if standard {
				expectedInputs = 1
			}
			if !ok || len(input) != expectedInputs {
				t.Fatalf("input = %#v, want history plus trigger", captured["input"])
			}
			if standard {
				return
			}
			trigger, _ := input[len(input)-1].(map[string]any)
			if len(trigger) != 1 || trigger["type"] != "compaction_trigger" {
				t.Fatalf("final input = %#v, want exact compaction trigger", trigger)
			}
		})
	}
}

func TestOAuthCompactRequestTargetsStreamingResponsesWithFinalTrigger(t *testing.T) {
	var captured map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/backend-api/codex/responses" {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: response.completed\n" +
			"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"compaction\",\"id\":\"cmp_1\",\"encrypted_content\":\"enc_1\"}}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15},\"output\":[{\"type\":\"compaction\",\"id\":\"cmp_1\",\"encrypted_content\":\"enc_1\"}]}}" + "\n\n"))
	}))
	t.Cleanup(server.Close)

	transport := newTestHTTPTransport(t, oauthStaticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionChatGPT}))

	transport.Client = newRewritingHTTPClient(t, server)

	request := ResponsesRequest{
		Model:          "gpt-5.6-sol",
		SystemPrompt:   "stable system prompt",
		PromptCacheKey: "session-cache-lineage",
		SessionID:      textutil.Value("test-session"),
		ToolChoiceMode: ToolChoiceModeAutomatic,
		Tools: []Tool{{
			Name:   "exec_command",
			Schema: mustTestFunctionSchema(t, struct{}{}),
		}}, ReasoningEffort: "high",
	}
	dispatch, err := NewCodexDispatchContext(CodexDispatchFacts{
		SessionID:   "test-session",
		StepID:      "test-step",
		RequestKind: CodexRequestKindCompaction.Optional(),
	})
	if err != nil {
		t.Fatalf("dispatch context: %v", err)
	}
	request.CodexDispatch = dispatch
	request.PromptCacheKey = "session-cache-lineage"
	request.Items = PrepareResponsesInputItems([]ResponseItem{
		{Type: ResponseItemTypeMessage, Role: textutil.Value(RoleUser), Content: textutil.Value("history first")},
		{Type: ResponseItemTypeMessage, Role: textutil.Value(RoleDeveloper), Content: textutil.Value("compact this conversation")},
	})
	resp, err := transport.Compact(context.Background(), request)
	if err != nil {
		t.Fatalf("oauth compact request failed: %v", err)
	}
	checkpoint := resp.OutputItems[0]
	if checkpoint.Type != ResponseItemTypeCompaction || optionalStringValue(checkpoint.ID) != "cmp_1" || optionalStringValue(checkpoint.EncryptedContent) != "enc_1" || !json.Valid(checkpoint.Raw) {
		t.Fatalf("checkpoint = %+v, want canonical encrypted compaction with raw JSON", checkpoint)
	}
	if resp.Usage.InputTokens == nil || resp.Usage.OutputTokens == nil || *resp.Usage.InputTokens != 10 || *resp.Usage.OutputTokens != 5 {
		t.Fatalf("usage = %+v, want completed response usage", resp.Usage)
	}
	if got := captured["stream"]; got != true {
		t.Fatalf("stream = %#v, want true", got)
	}
	if got := captured["instructions"]; got != "stable system prompt" {
		t.Fatalf("instructions = %#v, want stable system prompt", got)
	}
	if got := captured["prompt_cache_key"]; got != "session-cache-lineage" {
		t.Fatalf("prompt_cache_key = %#v, want existing session lineage", got)
	}
	input, ok := captured["input"].([]any)
	if !ok || len(input) != 3 {
		t.Fatalf("input = %#v, want history, compaction instructions, and final trigger", captured["input"])
	}
	first, _ := input[0].(map[string]any)
	if first["type"] != "message" {
		t.Fatalf("first input = %#v, want preserved history item", first)
	}
	compactionPrompt, _ := input[1].(map[string]any)
	if compactionPrompt["role"] != "developer" {
		t.Fatalf("compaction prompt = %#v, want trailing developer message", compactionPrompt)
	}
	tools, _ := captured["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %#v, want stable advertised tools", captured["tools"])
	}
	trigger, _ := input[2].(map[string]any)
	if len(trigger) != 1 || trigger["type"] != "compaction_trigger" {
		t.Fatalf("final input = %#v, want exact compaction trigger", trigger)
	}
}

func TestCompactRequestPreservesTypedCheckpointContractReasons(t *testing.T) {
	tests := []struct {
		name            string
		events          []string
		output          string
		reason          CompactionCheckpointReason
		compactionCount int
		outputCount     int
		typeCounts      map[ResponseItemType]int
	}{
		{
			name:            "zero checkpoints",
			output:          `{"type":"response.completed","response":{"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15},"output":[]}}`,
			reason:          CompactionCheckpointReasonZero,
			compactionCount: 0,
			outputCount:     0,
			typeCounts:      map[ResponseItemType]int{},
		},
		{
			name:            "multiple checkpoints",
			events:          []string{`{"type":"response.output_item.done","output_index":0,"item":{"type":"compaction","id":"cmp_1","encrypted_content":"enc_1"}}`, `{"type":"response.output_item.done","output_index":1,"item":{"type":"compaction","id":"cmp_2","encrypted_content":"enc_2"}}`},
			output:          `{"type":"response.completed","response":{"output":[{"type":"compaction","id":"cmp_1","encrypted_content":"enc_1"},{"type":"compaction","id":"cmp_2","encrypted_content":"enc_2"}]}}`,
			reason:          CompactionCheckpointReasonMultiple,
			compactionCount: 2,
			outputCount:     2,
			typeCounts:      map[ResponseItemType]int{ResponseItemTypeCompaction: 2},
		},
		{
			name:            "missing encrypted content",
			events:          []string{`{"type":"response.output_item.done","output_index":0,"item":{"type":"compaction","id":"cmp_1"}}`},
			output:          `{"type":"response.completed","response":{"output":[{"type":"compaction","id":"cmp_1"}]}}`,
			reason:          CompactionCheckpointReasonMissingEncryptedContent,
			compactionCount: 1,
			outputCount:     1,
			typeCounts:      map[ResponseItemType]int{ResponseItemTypeCompaction: 1},
		},
	}

	for _, protocol := range []config.ConnectionProtocol{config.ConnectionChatGPT, config.ConnectionGrokOAuthAPI} {
		for _, test := range tests {
			t.Run(string(protocol)+"/"+test.name, func(t *testing.T) {
				var transport *HTTPTransport
				if protocol == config.ConnectionChatGPT {
					server := newOAuthCompactStreamServer(t, append(test.events, test.output))
					transport = newCanonicalOAuthTestTransport(t, server)
				} else {
					var event struct {
						Response json.RawMessage `json:"response"`
					}
					if err := json.Unmarshal([]byte(test.output), &event); err != nil {
						t.Fatal(err)
					}
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write(event.Response)
					}))
					t.Cleanup(server.Close)
					selected, err := ResolveConnectionVariant(config.ProviderConnection{Protocol: protocol})
					if err != nil {
						t.Fatal(err)
					}
					transport = newTestHTTPTransport(t, oauthStaticAuth{}, selected)

					transport.Client = newRewritingHTTPClient(t, server)
				}

				result, err := transport.Compact(context.Background(), testOAuthCompactionRequest(t, "gpt-5.6-sol"))
				if protocol == config.ConnectionGrokOAuthAPI {
					if err != nil || len(result.OutputItems) != test.outputCount {
						t.Fatalf("Grok output must not use OpenAI checkpoint validation: %+v, %v", result, err)
					}
					return
				}
				if err == nil {
					t.Fatal("compact request unexpectedly succeeded")
				}
				var contractErr *CompactionCheckpointContractError
				if !errors.As(err, &contractErr) {
					t.Fatalf("error = %T %v, want typed checkpoint contract error", err, err)
				}
				if contractErr.Reason != test.reason ||
					contractErr.CompactionCount != test.compactionCount ||
					contractErr.OutputCount != test.outputCount ||
					!reflect.DeepEqual(contractErr.OutputTypeCounts, test.typeCounts) {
					t.Fatalf("checkpoint contract error = %+v, want reason=%q compaction_count=%d output_count=%d type_counts=%v",
						contractErr, test.reason, test.compactionCount, test.outputCount, test.typeCounts)
				}
				var providerErr *ProviderAPIError
				if !errors.As(err, &providerErr) {
					t.Fatalf("error = %T %v, want provider-contract wrapper", err, err)
				}
				if providerErr.Code != UnifiedErrorCodeProviderContract {
					t.Fatalf("provider error code = %q, want provider contract", providerErr.Code)
				}
			})
		}
	}
}

func TestOAuthCompactRequestUsesStreamedCompactionWhenCompletedOutputIsEmpty(t *testing.T) {
	server := newOAuthCompactStreamServer(t, []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"compaction","id":"cmp_streamed","encrypted_content":"enc_streamed"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"compaction","id":"cmp_streamed","encrypted_content":"enc_streamed"}}`,
		`{"type":"response.completed","response":{"usage":{"input_tokens":9,"output_tokens":4,"total_tokens":13},"output":[]}}`,
	})
	resp, err := newCanonicalOAuthTestTransport(t, server).Compact(context.Background(), testOAuthCompactionRequest(t, "gpt-5.6-sol"))
	if err != nil {
		t.Fatalf("compact request failed: %v", err)
	}
	if optionalStringValue(resp.OutputItems[0].ID) != "cmp_streamed" || optionalStringValue(resp.OutputItems[0].EncryptedContent) != "enc_streamed" {
		t.Fatalf("checkpoint = %+v, want streamed compaction checkpoint", resp.OutputItems[0])
	}
	if resp.Usage.InputTokens == nil || resp.Usage.OutputTokens == nil || *resp.Usage.InputTokens != 9 || *resp.Usage.OutputTokens != 4 {
		t.Fatalf("usage = %+v, want terminal completed usage", resp.Usage)
	}
}

func TestOAuthCompactRequestKeepsFinalizedCheckpoint(t *testing.T) {
	for _, test := range []struct {
		name        string
		streamedID  *string
		completedID *string
	}{
		{name: "different IDs", streamedID: textutil.Value("cmp_streamed"), completedID: textutil.Value("cmp_completed")},
		{name: "streamed ID absent", completedID: textutil.Value("cmp_completed")},
		{name: "completed ID absent", streamedID: textutil.Value("cmp_streamed")},
	} {
		t.Run(test.name, func(t *testing.T) {
			checkpoint := func(id *string, encrypted string) string {
				t.Helper()
				data, err := json.Marshal(struct {
					Type             string  `json:"type"`
					ID               *string `json:"id,omitempty"`
					EncryptedContent string  `json:"encrypted_content"`
				}{Type: "compaction", ID: id, EncryptedContent: encrypted})
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			server := newOAuthCompactStreamServer(t, []string{
				fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":%s}`, checkpoint(test.streamedID, "enc_streamed")),
				fmt.Sprintf(`{"type":"response.completed","response":{"output":[%s]}}`, checkpoint(test.completedID, "enc_completed")),
			})
			resp, err := newCanonicalOAuthTestTransport(t, server).Compact(context.Background(), testOAuthCompactionRequest(t, "gpt-5.6-sol"))
			if err != nil {
				t.Fatal(err)
			}
			if !textutil.EqualOptional(resp.OutputItems[0].ID, test.streamedID) ||
				!textutil.EqualOptional(resp.OutputItems[0].EncryptedContent, textutil.Value("enc_streamed")) {
				t.Fatalf("checkpoint = %+v, want finalized checkpoint", resp.OutputItems[0])
			}
		})
	}
}

func TestOAuthCompactRequestRejectsStreamWithoutResponseCompleted(t *testing.T) {
	server := newOAuthCompactStreamServer(t, []string{
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"compaction","id":"cmp_1","encrypted_content":"enc_1"}}`,
	})
	_, err := newCanonicalOAuthTestTransport(t, server).Compact(context.Background(), testOAuthCompactionRequest(t, "gpt-5.6-sol"))
	if err == nil || !strings.Contains(err.Error(), openAIResponsesStreamEndedBeforeTerminalMessage) {
		t.Fatalf("error = %v, want missing response.completed failure", err)
	}
}

func TestOAuthCompactRequestPreservesProviderHTTPErrorDiagnostics(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"compaction trigger rejected","type":"invalid_request_error","code":"invalid_trigger"}}`))
	}))
	t.Cleanup(server.Close)

	_, err := newCanonicalOAuthTestTransport(t, server).Compact(context.Background(), testOAuthCompactionRequest(t, "gpt-5.6-sol"))
	var providerErr *ProviderAPIError
	if !errors.As(err, &providerErr) {
		t.Fatalf("error = %v, want ProviderAPIError", err)
	}
	if providerErr.ProviderID != "chatgpt-codex" || !HasHTTPStatus(providerErr, http.StatusBadRequest) || !strings.Contains(err.Error(), "compaction trigger rejected") {
		t.Fatalf("provider error = %+v, want provider, status, and useful body diagnostics", providerErr)
	}
}

func TestOAuthCompactRequestPreservesOverloadRetryAfter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`))
	}))
	t.Cleanup(server.Close)

	requestStarted := time.Now()
	_, err := newCanonicalOAuthTestTransport(t, server).Compact(context.Background(), testOAuthCompactionRequest(t, "gpt-5.6-sol"))
	requestCompleted := time.Now()
	var providerErr *ProviderAPIError
	if !errors.As(err, &providerErr) {
		t.Fatalf("error = %v, want ProviderAPIError", err)
	}
	if providerErr.Code != UnifiedErrorCodeProviderOverload ||
		!HasHTTPStatus(providerErr, http.StatusServiceUnavailable) ||
		providerErr.RetryNotBefore == nil {
		t.Fatalf("provider error = %+v, want overload and retry-not-before", providerErr)
	}
	assertRetryNotBeforeWithinRequestWindow(t, providerErr.RetryNotBefore, requestStarted, requestCompleted, 2*time.Minute)
}

func TestOAuthCompactRequestUsesValidatedCodexEventKindForRetryAfter(t *testing.T) {
	for _, test := range []struct {
		name    string
		label   string
		payload string
	}{
		{
			name:    "JSON error kind under message label",
			label:   "message",
			payload: `{"type":"error","error":{"code":"server_is_overloaded","headers":{"Retry-After":"120"},"message":"capacity unavailable"}}`,
		},
		{
			name:    "failed response kind under error label",
			label:   "error",
			payload: `{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","headers":{"Retry-After":"120"},"message":"capacity unavailable"}}}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", test.label, test.payload)
			}))
			t.Cleanup(server.Close)

			requestStarted := time.Now()
			_, err := newCanonicalOAuthTestTransport(t, server).Compact(
				context.Background(),
				testOAuthCompactionRequest(t, "gpt-5.6-sol"),
			)
			requestCompleted := time.Now()
			var providerErr *ProviderAPIError
			var streamErr *ssestream.StreamError
			if !errors.As(err, &providerErr) ||
				!errors.As(err, &streamErr) ||
				providerErr.Code != UnifiedErrorCodeProviderOverload ||
				!HasHTTPStatus(err, http.StatusOK) ||
				providerErr.RetryNotBefore == nil {
				t.Fatalf("provider error = %#v, want overload with a 120-second minimum", providerErr)
			}
			assertRetryNotBeforeWithinRequestWindow(t, providerErr.RetryNotBefore, requestStarted, requestCompleted, 120*time.Second)
		})
	}
}

func TestOAuthCompactRequestHonorsCancellationWithoutTransportRetry(t *testing.T) {
	requests := make(chan struct{}, 2)
	releaseHandler := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-releaseHandler:
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(releaseHandler) })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := newCanonicalOAuthTestTransport(t, server).Compact(ctx, testOAuthCompactionRequest(t, "gpt-5.6-sol"))
		done <- err
	}()
	select {
	case <-requests:
		cancel()
	case <-time.After(time.Second):
		t.Fatal("compaction request did not start")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled compaction request did not return")
	}
	select {
	case <-requests:
		t.Fatal("transport retried canceled compaction request")
	default:
	}
}

func TestOAuthCompactRequestFailsWhenStreamStalls(t *testing.T) {
	releaseHandler := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"type":"response.created","response":{"id":"resp_stalled"}}` + "\n\n"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-releaseHandler:
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(releaseHandler) })
	transport := newCanonicalOAuthTestTransport(t, server)
	transport.Client.Timeout = 50 * time.Millisecond

	_, err := transport.Compact(context.Background(), testOAuthCompactionRequest(t, "gpt-5.6-sol"))
	if !errors.Is(err, ErrModelStreamStalled) {
		t.Fatalf("error = %v, want bounded stream stall failure", err)
	}
}

func newOAuthCompactStreamServer(t *testing.T, events []string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/backend-api/codex/responses" {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range events {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func testOAuthCompactionRequest(t *testing.T, model string) ResponsesRequest {
	t.Helper()
	dispatch, err := NewCodexDispatchContext(CodexDispatchFacts{
		SessionID:   "test-session",
		StepID:      "test-step",
		RequestKind: CodexRequestKindCompaction.Optional(),
	})
	if err != nil {
		t.Fatalf("dispatch context: %v", err)
	}
	return ResponsesRequest{
		Model:           model,
		ReasoningEffort: "high",
		SessionID:       textutil.Value("test-session"),
		CodexDispatch:   dispatch,
		ToolChoiceMode:  ToolChoiceModeAutomatic,
	}
}

func TestResponsesRequestBuildersRejectUnpreparedViewImageInputFileOutput(t *testing.T) {
	transport := newTestHTTPTransport(t, staticAuth{}, testConnectionRegistration(t, config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value(defaultOpenAIBaseURL)}))

	unpreparedItems := []ResponseItem{unmaterializedViewImageInputFileOutput()}
	caps := requireProviderCapabilities(t, transport, OpenAIAuthMode{})
	checkErr := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrResponsesInputItemUnprepared) {
			t.Fatalf("%s error = %v, want materialization failure", name, err)
		}
		var preparationErr *ResponsesInputItemPreparationError
		if !errors.As(err, &preparationErr) {
			t.Fatalf("%s error type = %T, want typed preparation error", name, err)
		}
		if preparationErr.Type != ResponseItemTypeFunctionCallOutput ||
			preparationErr.Name == nil || *preparationErr.Name != string(toolspec.ToolViewImage) ||
			preparationErr.CallID == nil || *preparationErr.CallID != "call_1" ||
			preparationErr.State != ResponsesInputPreparationMissingRaw {
			t.Fatalf("%s preparation error = %+v", name, preparationErr)
		}
	}

	_, err := transport.buildPayload(ResponsesRequest{ToolChoiceMode: ToolChoiceModeAutomatic, Model: "gpt-6-sol", Items: unpreparedItems, ReasoningEffort: "high"}, OpenAIAuthMode{}, caps)
	checkErr("buildPayload", err)

	_, err = transport.requestPayloadBuilder(caps, openAIResponsesPolicy{}).BuildCompactV2(ResponsesRequest{
		Model:          "gpt-6-sol",
		ToolChoiceMode: ToolChoiceModeAutomatic,
		Items:          unpreparedItems, ReasoningEffort: "high",
	}, OpenAIAuthMode{})
	checkErr("buildCompactPayload", err)
}

func unmaterializedViewImageInputFileOutput() ResponseItem {
	return ResponseItem{
		Type:   ResponseItemTypeFunctionCallOutput,
		CallID: textutil.Value("call_1"),
		Name:   textutil.Value(string(toolspec.ToolViewImage)),
		Output: json.RawMessage(`[{"type":"input_file","file_data":"data:application/pdf;base64,Zm9v","filename":"doc.pdf"}]`),
	}
}

func mustMarshalObject(t *testing.T, payload responses.ResponseNewParams) map[string]any {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	return out
}

func mustMarshalItems(t *testing.T, items []responses.ResponseInputItemUnionParam) []map[string]any {
	t.Helper()
	b, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("marshal input items: %v", err)
	}
	var out []map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal input items: %v", err)
	}
	return out
}

func mustMarshalJSONMap(t *testing.T, payload any) map[string]any {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	return out
}

func contentTypeAt(t *testing.T, item map[string]any) string {
	t.Helper()
	parts, ok := item["content"].([]any)
	if !ok || len(parts) == 0 {
		t.Fatalf("expected content array, got %#v", item["content"])
	}
	part, ok := parts[0].(map[string]any)
	if !ok {
		t.Fatalf("expected first content object, got %#v", parts[0])
	}
	typ, ok := part["type"].(string)
	if !ok {
		t.Fatalf("expected content type string, got %#v", part["type"])
	}
	return typ
}
