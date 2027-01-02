package llm

import (
	"fmt"
	"strings"

	"core/shared/config"
)

func InferProviderCapabilities(providerID string) (ProviderCapabilities, error) {
	normalizedID := strings.TrimSpace(providerID)
	contract, ok := LookupProviderCapabilityContract(normalizedID)
	if !ok {
		return ProviderCapabilities{}, fmt.Errorf("%w: unknown provider_id %q", ErrUnsupportedProvider, normalizedID)
	}
	return contract, nil
}

func SupportsFastModeProvider(caps ProviderCapabilities) bool {
	return caps.SupportsFastMode
}

func SupportsPromptCacheKeyProvider(caps ProviderCapabilities) bool {
	return caps.SupportsResponsesAPI && caps.SupportsPromptCacheKey
}

// SupportsImplicitPromptCacheProvider reports providers that cache request
// prefixes automatically without accepting a client cache key.
func SupportsImplicitPromptCacheProvider(caps ProviderCapabilities) bool {
	return caps.SupportsResponsesAPI && caps.ProviderID == string(config.ConnectionDeepSeekAPIKey) && !caps.SupportsPromptCacheKey
}

// SupportsPromptCacheObservationProvider covers both explicit prompt-cache keys
// and providers with automatic prefix caching observed from reported usage.
func SupportsPromptCacheObservationProvider(caps ProviderCapabilities) bool {
	return SupportsPromptCacheKeyProvider(caps) || SupportsImplicitPromptCacheProvider(caps)
}

func SupportsInlineDocumentInputs(caps ProviderCapabilities) bool {
	return caps.ProviderID != string(config.ConnectionDeepSeekAPIKey)
}
