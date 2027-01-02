package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"

	"core/server/llm"
)

func observationFailure(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", llm.ErrProviderObservation, err)
}

func closeModelClient(client llm.Client) error {
	if closer, ok := client.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// A prepared request can be retried after a required Session write has failed,
// before cancellation reaches the Step. Check admission on each attempt.
func (request cacheObservedRequest) admitAttempt(ctx context.Context) error {
	if request.engine.closed.Load() {
		return errors.Join(ErrEngineClosed, context.Canceled)
	}
	return ctx.Err()
}

func (request cacheObservedRequest) generate(ctx context.Context, callbacks llm.StreamCallbacks, onProviderReturn func()) (llm.Response, error) {
	c := request.client
	if c == nil {
		return llm.Response{}, errors.New("model generation client is unavailable")
	}
	if err := request.admitAttempt(ctx); err != nil {
		return llm.Response{}, err
	}
	response, err := c.Generate(ctx, request.request, callbacks)
	if err := request.finishAttempt(onProviderReturn, err, response.ProviderEvidence, response.Usage); err != nil {
		return llm.Response{}, err
	}
	if err := stampProducedReasoning(&response, response.ProviderEvidence.ProviderID); err != nil {
		return llm.Response{}, err
	}
	return response, nil
}

func (request cacheObservedRequest) compact(ctx context.Context) (llm.CompactionResponse, error) {
	c, ok := request.client.(llm.CompactionClient)
	if !ok {
		return llm.CompactionResponse{}, errors.New("model compaction client is unavailable")
	}
	if err := request.admitAttempt(ctx); err != nil {
		return llm.CompactionResponse{}, err
	}
	response, err := c.Compact(ctx, request.request)
	if err := request.finishAttempt(nil, err, response.ProviderEvidence, response.Usage); err != nil {
		return llm.CompactionResponse{}, err
	}
	if err := stampProducedItems(response.OutputItems, response.ProviderEvidence.ProviderID); err != nil {
		return llm.CompactionResponse{}, err
	}
	return response, nil
}

func modelCapabilities(ctx context.Context, client llm.Client) (llm.ProviderCapabilities, error) {
	provider, ok := client.(llm.ProviderCapabilitiesClient)
	if !ok {
		return llm.ProviderCapabilities{}, errors.New("provider capabilities are unavailable")
	}
	return provider.ProviderCapabilities(ctx)
}
