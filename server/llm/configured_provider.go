package llm

import (
	"fmt"
	"net/url"
	"strings"

	"core/server/sessionstore"
	"core/shared/config"
	"core/shared/textutil"
)

// ResolveEffectiveProviderCapabilities preserves the historical request
// contract independently of the selected connection's actual transport.
func ResolveEffectiveProviderCapabilities(locked *session.LockedContract, settings config.Settings) (ProviderCapabilities, error) {
	provider, err := ResolveRuntimeProvider(settings)
	if err != nil {
		return ProviderCapabilities{}, err
	}
	return provider.RequestCapabilities(locked, nil), nil
}

func (p ResolvedProvider) RequestCapabilities(locked *session.LockedContract, override *ProviderCapabilities) ProviderCapabilities {
	if override == nil {
		if contract, present := ProviderCapabilitiesFromLocked(locked); present {
			override = &contract
		}
	}
	return EffectiveProviderCapabilities(override, p.Capabilities)
}

func EffectiveProviderCapabilities(contract *ProviderCapabilities, actual ProviderCapabilities) ProviderCapabilities {
	effective := actual
	if contract != nil {
		effective = *contract
		effective.SupportsNativeThinkingUpdates = actual.SupportsNativeThinkingUpdates
		effective.SupportsFastMode = actual.SupportsFastMode
		effective.ReasoningType = actual.ReasoningType
	}
	return effective
}

func ResolveRuntimeProviderCapabilities(settings config.Settings) (ProviderCapabilities, error) {
	provider, err := ResolveRuntimeProvider(settings)
	return provider.Capabilities, err
}

type ResolvedProvider struct {
	Registration   ProviderVariantRegistration
	Capabilities   ProviderCapabilities
	TokenEstimator TokenEstimator
}

func ResolveRuntimeProvider(settings config.Settings) (ResolvedProvider, error) {
	connection, err := settings.SelectedConnection()
	if err != nil {
		return ResolvedProvider{}, err
	}
	return ResolveProviderConnection(connection)
}

func ResolveProviderConnection(connection config.ProviderConnection) (ResolvedProvider, error) {
	selected, err := ResolveConnectionVariant(connection)
	if err != nil {
		return ResolvedProvider{}, err
	}
	resolved := ResolvedProvider{Registration: selected, TokenEstimator: selected.Variant.TokenEstimator}
	if resolved.TokenEstimator == nil {
		resolved.TokenEstimator = DefaultTokenEstimator{}
	}
	var override *ProviderCapabilities
	if value, ok := ProviderCapabilitiesFromOverride(connection.Capabilities); ok {
		override = &value
	}
	resolved.Capabilities = selected.Variant.capabilitiesWithOverride(override)
	return resolved, nil
}

func (variant ProviderVariantContract) capabilitiesWithOverride(override *ProviderCapabilities) ProviderCapabilities {
	caps := variant.Capabilities
	if override != nil {
		caps = *override
	}
	caps.SupportsNativeThinkingUpdates = variant.Capabilities.SupportsNativeThinkingUpdates
	caps.SupportsSpeechToText = variant.Speech != nil
	caps.ReasoningType = textutil.Pointer(variant.ReasoningType)
	return caps
}

func ResolveConnectionVariant(connection config.ProviderConnection) (ProviderVariantRegistration, error) {
	if err := connection.Validate(); err != nil {
		return ProviderVariantRegistration{}, err
	}
	switch connection.Protocol {
	case config.ConnectionGrokCLIProxy, config.ConnectionGrokOAuthAPI, config.ConnectionGrokAPIKey, config.ConnectionOpenCodeGo, config.ConnectionOpenCodeConsole:
		registration, ok := lookupProviderVariantContract(string(connection.Protocol))
		if !ok {
			return ProviderVariantRegistration{}, fmt.Errorf("unregistered connection protocol %q", connection.Protocol)
		}
		return registration, nil
	case config.ConnectionDeepSeekAPIKey:
		registration, ok := lookupProviderVariantContract(string(connection.Protocol))
		if !ok {
			return ProviderVariantRegistration{}, fmt.Errorf("unregistered connection protocol %q", connection.Protocol)
		}
		base, err := config.DeepSeekBase(connection.Endpoint)
		if err != nil {
			return ProviderVariantRegistration{}, err
		}
		registration.Variant.BaseURL = textutil.Value(base)
		return registration, nil
	}
	rawURL := ""
	if connection.Endpoint != nil {
		rawURL = *connection.Endpoint
	}
	endpoint, err := newProviderTransportEndpoint(rawURL, connection.Endpoint != nil)
	if err != nil {
		return ProviderVariantRegistration{}, err
	}
	variant, err := resolveProviderTransportVariant(ProviderOpenAI, endpoint, OpenAIAuthMode{IsOAuth: connection.Protocol == config.ConnectionChatGPT})
	if err != nil {
		return ProviderVariantRegistration{}, err
	}
	if connection.Protocol == config.ConnectionChatGPT {
		variant.BaseURL = textutil.Value(strings.TrimSuffix(codexResponsesEndpoint, "/responses"))
	} else {
		variant.BaseURL = textutil.Value(normalizeOpenAIBaseURL(endpoint.URL))
	}
	return ProviderVariantRegistration{Provider: ProviderOpenAI, Variant: variant}, nil
}

func newProviderTransportEndpoint(rawURL string, explicit bool) (ProviderTransportEndpoint, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		if explicit {
			return ProviderTransportEndpoint{}, fmt.Errorf("explicit provider endpoint URL is empty")
		}
		return ProviderTransportEndpoint{Explicit: false}, nil
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return ProviderTransportEndpoint{}, fmt.Errorf("parse provider endpoint URL: %w", err)
	}
	return ProviderTransportEndpoint{URL: parsed, Explicit: explicit}, nil
}
