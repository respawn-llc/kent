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

type observedModelClient struct {
	close                func() error
	generate             func(context.Context, llm.Request, llm.StreamCallbacks) (llm.Response, error)
	compact              func(context.Context, llm.CompactionRequest) (llm.CompactionResponse, error)
	providerCapabilities func(context.Context) (llm.ProviderCapabilities, error)
}

func newObservedModelClient(client llm.Client) *observedModelClient {
	if client == nil {
		return nil
	}
	observed := &observedModelClient{generate: client.Generate}
	if compactor, ok := client.(llm.CompactionClient); ok {
		observed.compact = compactor.Compact
	}
	if provider, ok := client.(llm.ProviderCapabilitiesClient); ok {
		observed.providerCapabilities = provider.ProviderCapabilities
	}
	if closer, ok := client.(io.Closer); ok {
		observed.close = closer.Close
	}
	return observed
}

func (c *observedModelClient) Close() error {
	if c == nil || c.close == nil {
		return nil
	}
	return c.close()
}

func (request cacheObservedRequest) generate(ctx context.Context, callbacks llm.StreamCallbacks, onProviderReturn func()) (llm.Response, error) {
	c := request.client
	if c == nil || c.generate == nil {
		return llm.Response{}, errors.New("model generation client is unavailable")
	}
	response, err := c.generate(ctx, request.request, callbacks)
	if err := request.finishAttempt(onProviderReturn, err, response.ProviderEvidence, response.Usage); err != nil {
		return llm.Response{}, err
	}
	if err := stampProducedReasoning(&response, response.ProviderEvidence.ProviderID); err != nil {
		return llm.Response{}, err
	}
	return response, nil
}

func (request cacheObservedRequest) compact(ctx context.Context, onProviderReturn func()) (llm.CompactionResponse, error) {
	c := request.client
	if c == nil || c.compact == nil {
		return llm.CompactionResponse{}, errors.New("model compaction client is unavailable")
	}
	response, err := c.compact(ctx, request.request)
	if err := request.finishAttempt(onProviderReturn, err, response.ProviderEvidence, response.Usage); err != nil {
		return llm.CompactionResponse{}, err
	}
	if err := stampProducedItems(response.OutputItems, response.ProviderEvidence.ProviderID); err != nil {
		return llm.CompactionResponse{}, err
	}
	return response, nil
}

func (c *observedModelClient) supportsCompaction() bool {
	return c != nil && c.compact != nil
}

func (c *observedModelClient) capabilities(ctx context.Context) (llm.ProviderCapabilities, error) {
	if c == nil || c.providerCapabilities == nil {
		return llm.ProviderCapabilities{}, errors.New("provider capabilities are unavailable")
	}
	return c.providerCapabilities(ctx)
}
