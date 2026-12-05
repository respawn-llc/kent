package runtime

import (
	"context"
	"errors"
	"testing"

	"core/server/llm"
)

func TestGenerateWithRetryPropagatesContextCancellation(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	started := make(chan struct{})
	engine := mustNewTestEngine(
		t,
		store,
		cancellationAwareModelClient{started: started},
		newTestToolRegistry(t),
		Config{Model: "gpt-6-sol"},
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := engine.generateWithRetryMode(ctx,
			"step",
			engine.connectionSnapshot().client,
			llm.RetryModeOrdinary,
			llm.Request{ToolChoiceMode: llm.ToolChoiceModeAutomatic, Model: "gpt-6-sol", ReasoningEffort: "high"}, llm.StreamCallbacks{}, nil)
		done <- err
	}()

	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("generate with retry error = %v, want context cancellation", err)
	}
}

type cancellationAwareModelClient struct {
	started chan struct{}
}

func (cancellationAwareModelClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return defaultTestProviderCapabilities(), nil
}

func (c cancellationAwareModelClient) Generate(ctx context.Context, _ llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	close(c.started)
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}
