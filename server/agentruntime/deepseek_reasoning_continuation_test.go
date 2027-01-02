package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/config"
	"core/shared/textutil"
	"core/shared/toolspec"
)

func TestDeepSeekReasoningReplaysThroughToolLoop(t *testing.T) {
	var requests []struct {
		Input []json.RawMessage `json:"input"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var request struct {
			Input []json.RawMessage `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests = append(requests, request)
		w.Header().Set("Content-Type", "text/event-stream")
		if len(requests) == 1 {
			for _, event := range []string{
				`{"type":"response.reasoning_text.delta","output_index":0,"content_index":0,"item_id":"rs_1","delta":"Plan"}`,
				`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1","content":[{"type":"reasoning_text","text":"Plan"}]}}`,
				`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"exec_command","arguments":"{}"}}`,
				`{"type":"response.completed","response":{"model":"deepseek-flash","usage":{"input_tokens":10,"output_tokens":5},"output":[{"type":"reasoning","id":"rs_1","content":[{"type":"reasoning_text","text":"Plan"}]},{"type":"function_call","id":"fc_1","call_id":"call_1","name":"exec_command","arguments":"{}"}]}}`,
			} {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
			}
			return
		}
		for _, event := range []string{
			`{"type":"response.reasoning_text.delta","output_index":0,"content_index":0,"item_id":"rs_2","delta":"Finish"}`,
			`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_2","content":[{"type":"reasoning_text","text":"Finish"}]}}`,
			`{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Done"}]}}`,
			`{"type":"response.completed","response":{"model":"deepseek-flash","output":[{"type":"reasoning","id":"rs_2","content":[{"type":"reasoning_text","text":"Finish"}]},{"type":"message","id":"msg_1","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Done"}]}]}}`,
		} {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
		}
	}))
	t.Cleanup(server.Close)

	registration, err := llm.ResolveConnectionVariant(config.ProviderConnection{
		Protocol:            config.ConnectionDeepSeekAPIKey,
		EnvironmentVariable: textutil.Value("DEEPSEEK_API_KEY"),
		Endpoint:            textutil.Value(server.URL),
	})
	if err != nil {
		t.Fatal(err)
	}
	client, err := llm.NewProviderClient(llm.ProviderClientOptions{
		Registration: registration, Auth: transportStaticAuth{},
		HTTPClient: server.Client(), Model: "deepseek-flash", ContextWindowTokens: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	registry := newTestToolRegistry(t, tools.HandlerRegistration{
		ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand},
	})
	store := mustCreateFileTestSession(t)
	engine := mustNewTestEngine(t, store, client, registry, Config{
		Model: "deepseek-flash", ThinkingLevel: "high", ContextWindowTokens: 1_000_000,
		EnabledTools: []toolspec.ID{toolspec.ToolExecCommand},
	})
	answer, err := engine.SubmitUserMessage(context.Background(), "inspect")
	if err != nil {
		t.Fatalf("SubmitUserMessage: %v", err)
	}
	if answer.Content == nil || *answer.Content != "Done" {
		t.Fatalf("answer = %+v", answer.Content)
	}
	if len(requests) != 2 {
		t.Fatalf("provider requests = %d, want 2", len(requests))
	}
	foundReasoning := false
	for _, raw := range requests[1].Input {
		var item struct {
			Type      string          `json:"type"`
			Content   json.RawMessage `json:"content"`
			Summary   json.RawMessage `json:"summary"`
			Encrypted json.RawMessage `json:"encrypted_content"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			t.Fatal(err)
		}
		if item.Type != "reasoning" {
			continue
		}
		foundReasoning = true
		if len(item.Encrypted) != 0 {
			t.Fatalf("DeepSeek replay sent encrypted_content: %s", raw)
		}
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(item.Content, &parts); err != nil || len(parts) != 1 || parts[0].Type != "reasoning_text" || parts[0].Text != "Plan" {
			t.Fatalf("DeepSeek reasoning replay content = %s", raw)
		}
	}
	if !foundReasoning {
		t.Fatalf("second request omitted reasoning: %+v", requests[1].Input)
	}
	window, err := mustMaterializeTestEventLog(t, store).ReadRecentRecords(128)
	if err != nil {
		t.Fatal(err)
	}
	foundNative := false
	for _, record := range window.Records {
		message, ok := mustSessionEventPayload(record).(session.MessageRecord)
		if !ok || message.NativeResponse == nil {
			continue
		}
		if message.NativeResponse.Format == session.NativeResponseOpenAI {
			foundNative = true
		}
	}
	if !foundNative {
		t.Fatal("persisted transcript has no native response")
	}
	foundTrace := false
	for _, row := range mustNewestTranscriptFacts(t, engine) {
		if row.Kind == TranscriptCommittedRowFactReasoningTrace && row.ReasoningTrace != nil && row.ReasoningTrace.Text == "Plan" {
			foundTrace = true
		}
	}
	if !foundTrace {
		t.Fatal("DeepSeek reasoning was not persisted to the transcript")
	}
}
