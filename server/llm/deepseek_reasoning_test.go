package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"core/server/sessionstore"
	"core/shared/config"
	"core/shared/modelcontract"
	"core/shared/textutil"
)

func newDeepSeekTestTransport(t *testing.T, handler http.HandlerFunc) (*HTTPTransport, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	registration := testConnectionRegistration(t, config.ProviderConnection{
		Protocol:            config.ConnectionDeepSeekAPIKey,
		EnvironmentVariable: textutil.Value("DEEPSEEK_API_KEY"),
		Endpoint:            textutil.Value(server.URL),
	})
	transport := newTestHTTPTransport(t, staticAuthHeader{}, registration)
	transport.Client = newRewritingHTTPClient(t, server)
	return transport, server
}

func deepSeekCompletedEvent(output string, usage string) string {
	return fmt.Sprintf(`{"type":"response.completed","response":{"id":"r","status":"completed","model":"deepseek-flash","usage":%s,"output":%s}}`, usage, output)
}

func TestDeepSeekReasoningTextStreamsAndPersists(t *testing.T) {
	usage := `{"input_tokens":1000,"input_tokens_details":{"cached_tokens":400},"output_tokens":100,"output_tokens_details":{"reasoning_tokens":60},"total_tokens":1100}`
	output := `[{"type":"reasoning","id":"rs_1","content":[{"type":"reasoning_text","text":"Plan step"}]},{"type":"message","id":"msg_1","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Answer"}]}]`
	events := []string{
		`{"type":"response.reasoning_text.delta","output_index":0,"content_index":0,"item_id":"rs_1","delta":"Plan "}`,
		`{"type":"response.reasoning_text.delta","output_index":0,"content_index":0,"item_id":"rs_1","delta":"step"}`,
		`{"type":"response.reasoning_text.done","output_index":0,"content_index":0,"item_id":"rs_1","text":"Plan step"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1","content":[{"type":"reasoning_text","text":"Plan step"}]}}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Answer"}]}}`,
		deepSeekCompletedEvent(output, usage),
	}
	transport, _ := newDeepSeekTestTransport(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range events {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
		}
	})

	var deltas []ReasoningSummaryDelta
	response, err := NewResponsesClient(transport, nil).Generate(context.Background(), Request{
		Model: "deepseek-flash", SessionID: textutil.Value("session"),
		ReasoningEffort: "high", SupportsReasoningEffort: true, ToolChoiceMode: ToolChoiceModeAutomatic,
	}, StreamCallbacks{OnReasoningSummaryDelta: func(delta ReasoningSummaryDelta) {
		deltas = append(deltas, delta)
	}})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(deltas) == 0 || deltas[len(deltas)-1].Text != "Plan step" {
		t.Fatalf("reasoning deltas = %+v", deltas)
	}
	if len(response.Reasoning) != 1 || response.Reasoning[0].Text != "Plan step" {
		t.Fatalf("reasoning = %+v", response.Reasoning)
	}
	if response.Usage.InputTokens == nil || *response.Usage.InputTokens != 1000 ||
		response.Usage.CachedInputTokens == nil || *response.Usage.CachedInputTokens != 400 ||
		response.Usage.OutputTokens == nil || *response.Usage.OutputTokens != 100 {
		t.Fatalf("usage = %+v", response.Usage)
	}
	if response.Usage.ContextUsage == nil || response.Usage.ContextUsage.Tokens != 1000 {
		t.Fatalf("context usage = %+v", response.Usage.ContextUsage)
	}
	if response.Assistant.NativeResponse == nil {
		t.Fatal("missing native response")
	}
	record := response.Assistant.NativeResponse.WithReasoningType(textutil.Value(modelcontract.ReasoningTypeUnencrypted)).Record()
	if record.Format != session.NativeResponseOpenAI {
		t.Fatalf("native format = %q, want openai-responses", record.Format)
	}
	restored, err := MessageFromNativeResponse(*record)
	if err != nil {
		t.Fatalf("MessageFromNativeResponse: %v", err)
	}
	foundReasoning := false
	for _, item := range restored.NativeResponse.PresentationItems() {
		if item.Type != ResponseItemTypeReasoning {
			continue
		}
		for _, entry := range item.ReasoningSummary {
			if entry.Text == "Plan step" {
				foundReasoning = true
			}
		}
	}
	if !foundReasoning {
		t.Fatalf("restored presentation missing plaintext reasoning: %+v", restored.NativeResponse.PresentationItems())
	}
	if cost, err := EstimateConsumption("deepseek-flash", response.Usage); err != nil || cost != 302400 {
		t.Fatalf("consumption = %d, %v; want 302400", cost, err)
	}
}

func TestDeepSeekReasoningEstimatorCountsPlaintextOnce(t *testing.T) {
	item := ResponseItem{
		Type:              ResponseItemTypeReasoning,
		ID:                textutil.Value("rs_1"),
		VerbatimReasoning: []string{"Plan step"},
		ReasoningSummary:  []ReasoningEntry{{Text: "Plan step"}},
	}
	if tokens := (DeepSeekTokenEstimator{}).EstimateItem(item); tokens != 3 {
		t.Fatalf("plaintext reasoning estimate = %d, want 3 (counted once)", tokens)
	}
}

func TestDeepSeekImageEstimatorUsesDocumentedUpperBound(t *testing.T) {
	estimator := DeepSeekTokenEstimator{}
	if got := estimator.EstimateImageBytes(ImageEstimateInput{Reference: "data:image/png;base64,AA=="}); got != deepSeekMaxImageTokens*4 {
		t.Fatalf("image bytes estimate = %d, want %d", got, deepSeekMaxImageTokens*4)
	}
	content := `[{"type":"input_image","image_url":"data:image/png;base64,AAA="}]`
	item := ResponseItem{Type: ResponseItemTypeMessage, Raw: json.RawMessage(`{"type":"message","role":"user","content":` + content + `}`)}
	if got := estimator.EstimateItem(item); got != deepSeekMaxImageTokens {
		t.Fatalf("image token estimate = %d, want %d", got, deepSeekMaxImageTokens)
	}
}

func TestDeepSeekLegacyModelAliasesResolveToFlashCapabilities(t *testing.T) {
	for _, model := range []string{"deepseek-v4-flash", "deepseek-v4-flash-vision-exp"} {
		contract, ok := LookupModelCapabilityContract(model)
		if !ok || contract.Model != "deepseek-flash" {
			t.Fatalf("alias %q contract = %+v, ok=%v", model, contract, ok)
		}
		if contract.ContextWindowTokens != 1_000_000 || contract.TokenPricing == nil || *contract.TokenPricing != (TokenPricing{300, 6, 1_200}) || !contract.SupportsVisionInputs {
			t.Fatalf("alias %q lost Flash capabilities: %+v", model, contract)
		}
		if provider, err := InferProviderFromModel(model); err != nil || provider != ProviderDeepSeek {
			t.Fatalf("alias %q provider = %q, %v", model, provider, err)
		}
	}
	if err := ValidateModelReasoningEffort("deepseek-v4-flash", "none"); err != nil {
		t.Fatal(err)
	}
}

func TestDeepSeekImplicitPromptCacheObservation(t *testing.T) {
	caps := ProviderCapabilities{
		ProviderID: "deepseek-api-key", SupportsResponsesAPI: true, SupportsPromptCacheKey: false,
	}
	if SupportsPromptCacheKeyProvider(caps) {
		t.Fatal("DeepSeek must not advertise explicit prompt_cache_key support")
	}
	if !SupportsImplicitPromptCacheProvider(caps) || !SupportsPromptCacheObservationProvider(caps) {
		t.Fatal("DeepSeek implicit cache must be observable")
	}
}

func TestDeepSeekReasoningTextStalledWatchdogUsesKeepAliveComments(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("response writer is not a flusher")
			return
		}
		flusher.Flush()
		for i := 0; i < 6; i++ {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(30 * time.Millisecond):
			}
			_, _ = fmt.Fprint(w, ": keep-alive\n\n")
			flusher.Flush()
		}
		for _, event := range []string{
			`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"m","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Done"}]}}`,
			`{"type":"response.completed","response":{"model":"deepseek-flash","usage":{"input_tokens":1,"output_tokens":1},"output":[{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Done"}]}]}}`,
		} {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
		}
		flusher.Flush()
	}))
	t.Cleanup(server.Close)
	registration := testConnectionRegistration(t, config.ProviderConnection{
		Protocol:            config.ConnectionDeepSeekAPIKey,
		EnvironmentVariable: textutil.Value("DEEPSEEK_API_KEY"),
		Endpoint:            textutil.Value(server.URL),
	})
	transport := newTestHTTPTransport(t, staticAuthHeader{}, registration)
	transport.Client = newRewritingHTTPClient(t, server)
	client := newIdleWatchdogClient(NewResponsesClient(transport, nil), 80*time.Millisecond)
	response, err := client.Generate(context.Background(), Request{
		Model: "deepseek-flash", SessionID: textutil.Value("session"),
		ReasoningEffort: "high", ToolChoiceMode: ToolChoiceModeAutomatic,
	}, StreamCallbacks{})
	if err != nil {
		t.Fatalf("keep-alive stream failed: %v", err)
	}
	if response.Assistant.Content == nil || *response.Assistant.Content != "Done" {
		t.Fatalf("assistant = %+v", response.Assistant.Content)
	}
}

func TestDeepSeek422IsNonRetriableAndRetryAfterIsExtracted(t *testing.T) {
	var mu sync.Mutex
	status := http.StatusUnprocessableEntity
	headers := http.Header{}
	transport, _ := newDeepSeekTestTransport(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		for name, values := range headers {
			w.Header()[name] = values
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid parameter"}}`))
	})
	_, err := transport.Generate(context.Background(), Request{
		Model: "deepseek-flash", SessionID: textutil.Value("session"),
		ReasoningEffort: "high", ToolChoiceMode: ToolChoiceModeAutomatic,
	}, StreamCallbacks{})
	if err == nil || !IsNonRetriableModelError(err) {
		t.Fatalf("422 error = %v, non-retriable = %v", err, IsNonRetriableModelError(err))
	}

	mu.Lock()
	status = http.StatusTooManyRequests
	headers = http.Header{"Retry-After": []string{"3"}}
	mu.Unlock()
	_, err = transport.Generate(context.Background(), Request{
		Model: "deepseek-flash", SessionID: textutil.Value("session"),
		ReasoningEffort: "high", ToolChoiceMode: ToolChoiceModeAutomatic,
	}, StreamCallbacks{})
	if err == nil {
		t.Fatal("expected 429 error")
	}
	var providerErr *ProviderAPIError
	if !errors.As(err, &providerErr) || providerErr.RetryAfter == nil || *providerErr.RetryAfter != 3*time.Second {
		t.Fatalf("429 error = %#v", err)
	}
	if got := RetryDelay(err, time.Second); got != 3*time.Second {
		t.Fatalf("retry delay = %s, want 3s", got)
	}
}

func TestNativePlaintextReasoningPresentationOnReload(t *testing.T) {
	for _, tc := range []struct {
		name string
		typ  *modelcontract.ReasoningType
		text string
		want string
	}{
		{"heading and body", textutil.Value(modelcontract.ReasoningTypeUnencrypted), "**Check**\nPlan", "**Check**\nPlan"},
		{"heading only", textutil.Value(modelcontract.ReasoningTypeUnencrypted), "**Check**", "**Check**"},
		{"generic compatible", nil, "**Check**\nPlan", "Plan"},
		{"untagged plaintext", nil, "Plan", "Plan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{"type":"reasoning","id":"r","content":[{"type":"reasoning_text","text":%q}]}`, tc.text))
			msg, err := MessageFromNativeResponse(session.NativeResponseBody{
				Format: session.NativeResponseOpenAI, ReasoningType: tc.typ, Items: [][]byte{raw},
			})
			if err != nil {
				t.Fatal(err)
			}
			items := msg.NativeResponse.PresentationItems()
			if len(items) != 1 || len(items[0].ReasoningSummary) != 1 || items[0].ReasoningSummary[0].Text != tc.want {
				t.Fatalf("presentation = %+v, want %q", items, tc.want)
			}
			if got := msg.NativeResponse.Record().Items[0]; string(got) != string(raw) {
				t.Fatalf("restoration changed retained provider item: %s", got)
			}
		})
	}
}
