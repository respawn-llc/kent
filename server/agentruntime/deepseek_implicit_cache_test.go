package runtime

import (
	"context"
	"testing"

	"core/server/llm"
	"core/server/tools"
)

func TestDeepSeekImplicitPromptCacheAssignsLineageKey(t *testing.T) {
	store := mustCreateFileTestSession(t)
	client := &fakeClient{
		caps: llm.ProviderCapabilities{
			ProviderID:             "deepseek-api-key",
			SupportsResponsesAPI:   true,
			SupportsPromptCacheKey: false,
		},
		responses: []llm.Response{finalOutputItemResponse("ok")},
	}
	engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
		Model: "deepseek-flash", ThinkingLevel: "high",
	})
	if _, err := engine.SubmitUserMessage(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}
	if len(client.calls) != 1 {
		t.Fatalf("provider calls = %d, want 1", len(client.calls))
	}
	if client.calls[0].PromptCacheKey == "" || client.calls[0].PromptCacheScope != "conversation" {
		t.Fatalf("DeepSeek cache observation key/scope = %q/%q", client.calls[0].PromptCacheKey, client.calls[0].PromptCacheScope)
	}
}
