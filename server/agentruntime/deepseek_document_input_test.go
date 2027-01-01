package runtime

import (
	"context"
	"testing"

	"core/server/llm"
	"core/server/tools"
	"core/shared/config"
	"core/shared/textutil"
)

func TestDeepSeekDocumentInputSupportTracksCurrentConnection(t *testing.T) {
	store := mustCreateFileTestSession(t)
	deepSeekCaps := llm.ProviderCapabilities{
		ProviderID:           "deepseek-api-key",
		SupportsResponsesAPI: true,
	}
	openAICaps := llm.ProviderCapabilities{
		ProviderID:             "openai",
		SupportsResponsesAPI:   true,
		SupportsPromptCacheKey: true,
		IsOpenAIFirstParty:     true,
	}
	initial := &fakeClient{caps: deepSeekCaps}
	replacement := &fakeClient{caps: openAICaps}
	engine := mustNewTestEngine(t, store, initial, tools.NewRegistry(), Config{
		Model:        "deepseek-flash",
		ConnectionID: textutil.Value(config.ConnectionID("deepseek")),
		ResolveConnection: func(context.Context, ConnectionSelectionRequest) (*PreparedConnection, error) {
			return &PreparedConnection{
				ID:                    textutil.Value(config.ConnectionID("openai")),
				Client:                replacement,
				TokenEstimator:        llm.DefaultTokenEstimator{},
				RequestCapabilities:   openAICaps,
				TransportCapabilities: openAICaps,
			}, nil
		},
	})
	if engine.SupportsDocumentInputs() {
		t.Fatal("DeepSeek connection must reject inline PDFs")
	}
	if err := withActiveTestRun(t, engine, ActiveKindUserTurn, func(ctx context.Context, stepID string) error {
		_, err := engine.selectConnection(ctx, stepID, ConnectionSelectionRequest{Reason: ConnectionRemoved})
		return err
	}); err != nil {
		t.Fatalf("select replacement connection: %v", err)
	}
	if !engine.SupportsDocumentInputs() {
		t.Fatal("PDF-capable replacement connection must accept inline PDFs")
	}
}
