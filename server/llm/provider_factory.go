package llm

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"core/server/httpcompression"
	"core/shared/config"
	"core/shared/modelcontract"
	"core/shared/runtimeids"
	"core/shared/textutil"
)

var ErrUnsupportedProvider = errors.New("unsupported llm provider")

type Provider string

const (
	ProviderOpenAI    Provider = "openai"
	ProviderAnthropic Provider = "anthropic"
	ProviderGrok      Provider = "grok"
	ProviderDeepSeek  Provider = "deepseek"
	ProviderOpenCode  Provider = "opencode"
)

type ProviderClientOptions struct {
	Debug        bool
	Registration ProviderVariantRegistration
	Model        string
	ConnectionID *config.ConnectionID
	SessionID    *runtimeids.SessionID

	Auth                         DispatchAuthProvider
	HTTPClient                   *http.Client
	ModelVerbosity               string
	CyberAccess                  bool
	ProviderIdentifier           *string
	Store                        bool
	ContextWindowTokens          int
	ProviderCapabilitiesOverride *ProviderCapabilities
	RequestCapabilities          *ProviderCapabilities
	UsageObserver                UsageObserver
}

type ProviderClientFactory func(opts ProviderClientOptions) (Client, error)

type ProviderErrorReducerFactory func(providerID string) ProviderErrorReducer

type ProviderModelMatcher func(model string) bool

type ProviderTransportEndpoint struct {
	URL      *url.URL
	Explicit bool
}

type ProviderTransportVariantResolver func(endpoint ProviderTransportEndpoint, mode OpenAIAuthMode) (string, error)

type responsesGenerationProtocol uint8

const (
	responsesSSE responsesGenerationProtocol = iota
	responsesWebsocket
)

type ProviderVariantContract struct {
	generationProtocol responsesGenerationProtocol
	Speech             *SpeechProfile
	DefaultModel       *string
	ReasoningType      *modelcontract.ReasoningType
	ProviderID         string
	BaseURL            *string
	ResponsesPolicy    responsesPolicy
	TokenEstimator     TokenEstimator
	RequestCompression httpcompression.RequestContentCoding
	Capabilities       ProviderCapabilities
	NewErrorReducer    ProviderErrorReducerFactory
}

type ProviderContract struct {
	Provider                Provider
	MatchModel              ProviderModelMatcher
	ResolveTransportVariant ProviderTransportVariantResolver
	NewClient               ProviderClientFactory
	ProviderVariants        []ProviderVariantContract
	ModelContracts          []ModelCapabilityContract
}

type ProviderVariantRegistration struct {
	Provider Provider
	Variant  ProviderVariantContract
}

type modelCapabilityRegistration struct {
	Provider Provider
	Contract ModelCapabilityContract
}

type providerRegistry struct {
	contractsByProvider  map[Provider]ProviderContract
	providerVariantsByID map[string]ProviderVariantRegistration
	modelContractsByName map[string]modelCapabilityRegistration
	modelContracts       []ModelCapabilityContract
	modelMatchers        []ProviderContract
}

var globalProviderRegistry = mustBuildProviderRegistry(providerContracts())

func providerContracts() []ProviderContract {
	// API metadata: https://developers.openai.com/api/docs/models/gpt-6.3-astra
	// Codex declares low as the fixed-effort default.
	astra63 := gpt6ModelContract("gpt-6.3-astra", time.May, []string{"low", "medium", "high", "xhigh", "max"}, TokenPricing{8_000, 400, 40_000}, 272_000)
	astra63.DefaultReasoningEffort = textutil.Value("low")
	return []ProviderContract{
		{
			Provider:  ProviderGrok,
			NewClient: newResponsesProviderClient,
			ProviderVariants: []ProviderVariantContract{
				grokVariant(config.ConnectionGrokCLIProxy, "https://cli-chat-proxy.grok.com/v1", grokCLIResponsesPolicy{}, false),
				grokVariant(config.ConnectionGrokOAuthAPI, "https://api.x.ai/v1", grokResponsesPolicy{}, true),
				grokVariant(config.ConnectionGrokAPIKey, "https://api.x.ai/v1", grokResponsesPolicy{}, true),
			},
			ModelContracts: []ModelCapabilityContract{
				grokModelContract("grok-4.6", time.February, nil),
				grokModelContract("grok-4.7", time.May, &ModelMetadata{ContextWindowTokens: 256_000, LargeContextWindowTokens: textutil.Value(500_000)}),
			},
		},
		{
			Provider:  ProviderDeepSeek,
			NewClient: newResponsesProviderClient,
			ProviderVariants: []ProviderVariantContract{
				{
					ProviderID:         string(config.ConnectionDeepSeekAPIKey),
					generationProtocol: responsesSSE,
					BaseURL:            textutil.Value(config.DefaultDeepSeekResponsesEndpoint),
					DefaultModel:       textutil.Value("deepseek-flash"),
					ReasoningType:      textutil.Value(modelcontract.ReasoningTypeUnencrypted),
					ResponsesPolicy:    deepseekResponsesPolicy{},
					TokenEstimator:     DeepSeekTokenEstimator{},
					RequestCompression: httpcompression.ContentCodingIdentity,
					Capabilities: ProviderCapabilities{
						ProviderID:                    string(config.ConnectionDeepSeekAPIKey),
						SupportsResponsesAPI:          true,
						SupportsResponsesCompact:      false,
						SupportsPromptCacheKey:        false,
						SupportsNativeWebSearch:       false,
						SupportsReasoningEncrypted:    false,
						SupportsServerSideContextEdit: false,
						SupportsProviderVerbosity:     false,
						IsOpenAIFirstParty:            false,
					},
					NewErrorReducer: newDeepSeekErrorReducer,
				},
			},
			// Peak short-context rates, verified 2026-11-05:
			// https://api-docs.deepseek.com/quick_start/pricing
			// Nanodollars per token. Off-peak discounts are excluded.
			ModelContracts: []ModelCapabilityContract{
				deepseekModelContract("deepseek-flash", TokenPricing{300, 6, 1_200}, true),
				deepseekModelContract("deepseek-v4-pro", TokenPricing{1_320, 44, 3_960}, false),
			},
		},
		{
			Provider:  ProviderOpenCode,
			NewClient: newResponsesProviderClient,
			ProviderVariants: []ProviderVariantContract{
				openCodeVariant(config.ConnectionOpenCodeGo, "https://opencode.ai/inference/go/openai/v1"),
				openCodeVariant(config.ConnectionOpenCodeConsole, "https://opencode.ai/inference/openai/v1"),
			},
		},
		{
			Provider: ProviderAnthropic,
			MatchModel: func(model string) bool {
				return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "claude")
			},
			NewClient: newUnsupportedProviderClientFactory(ProviderAnthropic),
			ProviderVariants: []ProviderVariantContract{
				{
					ProviderID:         "anthropic",
					ReasoningType:      textutil.Value(modelcontract.ReasoningTypeAnthropic),
					RequestCompression: httpcompression.ContentCodingIdentity,
					Capabilities: ProviderCapabilities{
						ProviderID:                    "anthropic",
						SupportsResponsesAPI:          false,
						SupportsResponsesCompact:      false,
						SupportsNativeWebSearch:       false,
						SupportsReasoningEncrypted:    false,
						SupportsServerSideContextEdit: false,
						SupportsProviderVerbosity:     false,
						IsOpenAIFirstParty:            false,
					},
					NewErrorReducer: newOpaqueProviderErrorReducer,
				},
			},
		},
		{
			Provider:                ProviderOpenAI,
			MatchModel:              matchOpenAIModelFamily,
			ResolveTransportVariant: resolveOpenAITransportProviderVariant,
			NewClient:               newResponsesProviderClient,
			ProviderVariants: []ProviderVariantContract{
				{
					ProviderID:         "openai",
					generationProtocol: responsesWebsocket,
					Speech: speechProfile("https://api.openai.com/v1/audio/transcriptions", textutil.Value("gpt-transcribe"), 25_000_000, []string{
						"gpt-transcribe",
						"gpt-4o-transcribe",
						"gpt-4o-mini-transcribe",
						"gpt-4o-mini-transcribe-2025-12-15",
						"whisper-1",
					}),
					ResponsesPolicy:    openAIResponsesPolicy{},
					TokenEstimator:     OpenAITokenEstimator{},
					ReasoningType:      textutil.Value(modelcontract.ReasoningTypeOpenAI),
					RequestCompression: httpcompression.ContentCodingIdentity,
					Capabilities: ProviderCapabilities{
						ProviderID:                    "openai",
						SupportsNativeThinkingUpdates: true,
						SupportsResponsesAPI:          true,
						SupportsFastMode:              true,
						SupportsResponsesCompact:      true,
						SupportsPromptCacheKey:        true,
						SupportsNativeWebSearch:       true,
						SupportsReasoningEncrypted:    true,
						SupportsServerSideContextEdit: true,
						SupportsProviderVerbosity:     true,
						IsOpenAIFirstParty:            true,
					},
					NewErrorReducer: newOpenAICompatibleErrorReducer,
				},
				{
					ProviderID:         "openai-compatible",
					ResponsesPolicy:    openAIResponsesPolicy{showPlaintextReasoning: true},
					RequestCompression: httpcompression.ContentCodingIdentity,
					Capabilities: ProviderCapabilities{
						ProviderID:                    "openai-compatible",
						SupportsResponsesAPI:          true,
						SupportsResponsesCompact:      false,
						SupportsPromptCacheKey:        false,
						SupportsNativeWebSearch:       false,
						SupportsReasoningEncrypted:    false,
						SupportsServerSideContextEdit: false,
						SupportsProviderVerbosity:     false,
						IsOpenAIFirstParty:            false,
					},
					NewErrorReducer: newOpenAICompatibleErrorReducer,
				},
				{
					ProviderID:         "chatgpt-codex",
					generationProtocol: responsesWebsocket,
					Speech:             speechProfile("https://chatgpt.com/backend-api/transcribe", nil, 25_000_000, nil),
					ResponsesPolicy:    openAIResponsesPolicy{},
					TokenEstimator:     OpenAITokenEstimator{},
					ReasoningType:      textutil.Value(modelcontract.ReasoningTypeOpenAI),
					RequestCompression: httpcompression.ContentCodingZstd,
					Capabilities: ProviderCapabilities{
						ProviderID:                    "chatgpt-codex",
						SupportsNativeThinkingUpdates: true,
						SupportsResponsesAPI:          true,
						SupportsFastMode:              true,
						SupportsResponsesCompact:      true,
						SupportsPromptCacheKey:        true,
						SupportsNativeWebSearch:       true,
						SupportsReasoningEncrypted:    true,
						SupportsServerSideContextEdit: true,
						SupportsProviderVerbosity:     true,
						IsOpenAIFirstParty:            true,
					},
					NewErrorReducer: newChatGPTErrorReducer,
				},
			},
			ModelContracts: []ModelCapabilityContract{
				astra63,
				// API metadata verified 2026-11-17:
				// https://developers.openai.com/api/docs/models/gpt-6.2-astra
				// https://developers.openai.com/api/docs/models/gpt-6.2-sol
				// Codex input budgets come from its subscription model catalog.
				gpt6ModelContract("gpt-6.2-astra", time.May, []string{"low", "medium", "high", "xhigh", "max"}, TokenPricing{8_000, 400, 40_000}, 272_000),
				gpt6ModelContract("gpt-6.2-sol", time.June, []string{"low", "medium", "high", "xhigh", "max"}, TokenPricing{2_000, 100, 10_000}, 500_000),
				// Standard short-context API rates verified 2026-10-15:
				// https://developers.openai.com/api/docs/pricing
				// https://developers.openai.com/api/docs/models/gpt-6-sol
				// https://developers.openai.com/api/docs/models/gpt-5.6-terra
				// https://developers.openai.com/api/docs/models/gpt-5.6-luna
				gpt6ModelContract("gpt-6-astra", time.April, []string{"low", "medium", "high", "xhigh", "max"}, TokenPricing{10_000, 1_000, 50_000}, 272_000),
				gpt6ModelContract("gpt-6.1-sol", time.April, []string{"low", "medium", "high", "xhigh", "max"}, TokenPricing{2_000, 100, 10_000}, 272_000),
				// API metadata: https://developers.openai.com/api/docs/models/gpt-6.1-terra
				// Codex context: codex-rs/models-manager/models.json in openai/codex.
				gpt6ModelContract("gpt-6.1-terra", time.June, []string{"none", "low", "medium", "high", "xhigh", "max"}, TokenPricing{1_000, 50, 5_000}, 500_000),
				gpt6ModelContract("gpt-6-sol", time.April, []string{"none", "low", "medium", "high", "xhigh", "max"}, TokenPricing{2_000, 200, 10_000}, 272_000),
				gpt6ModelContract("gpt-6-luna", time.May, []string{"none", "low", "medium", "high", "xhigh", "max"}, TokenPricing{100, 10, 500}, 272_000),
				{Model: "gpt-5.6-sol", TokenPricing: &TokenPricing{4_000, 400, 20_000}, ContextWindowTokens: 372_000, LargeContextWindowTokens: textutil.Value(372_000), KnowledgeCutoff: &ModelKnowledgeCutoff{Month: time.February, Year: 2026}, SupportsReasoningEffort: true, SupportedReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max", "ultra"}, SupportsReasoningSummary: true, SupportsVerbosity: true, SupportedVerbosityLevels: []string{"low", "medium", "high"}, SupportsVisionInputs: true},
				{Model: "gpt-5.6-terra", TokenPricing: &TokenPricing{2_000, 200, 12_000}, ContextWindowTokens: 372_000, LargeContextWindowTokens: textutil.Value(372_000), KnowledgeCutoff: &ModelKnowledgeCutoff{Month: time.February, Year: 2026}, SupportsReasoningEffort: true, SupportedReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max", "ultra"}, SupportsReasoningSummary: true, SupportsVerbosity: true, SupportedVerbosityLevels: []string{"low", "medium", "high"}, SupportsVisionInputs: true},
				{Model: "gpt-5.6-luna", TokenPricing: &TokenPricing{200, 20, 1_200}, ContextWindowTokens: 372_000, LargeContextWindowTokens: textutil.Value(372_000), KnowledgeCutoff: &ModelKnowledgeCutoff{Month: time.February, Year: 2026}, SupportsReasoningEffort: true, SupportedReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, SupportsReasoningSummary: true, SupportsVerbosity: true, SupportedVerbosityLevels: []string{"low", "medium", "high"}, SupportsVisionInputs: true},
			},
		},
	}
}

func grokVariant(protocol config.ConnectionProtocol, endpoint string, policy responsesPolicy, nativeCompaction bool) ProviderVariantContract {
	id := string(protocol)
	generation := responsesSSE
	switch protocol {
	case config.ConnectionGrokOAuthAPI, config.ConnectionGrokAPIKey:
		generation = responsesWebsocket
	}
	var speech *SpeechProfile
	if protocol == config.ConnectionGrokOAuthAPI || protocol == config.ConnectionGrokAPIKey {
		speech = speechProfile("https://api.x.ai/v1/stt", textutil.Value("grok-voice-transcribe-2.0"), 500_000_000, nil)
	}
	return ProviderVariantContract{
		generationProtocol: generation,
		ProviderID:         id, BaseURL: textutil.Value(endpoint),
		Speech:             speech,
		DefaultModel:       textutil.Value("grok-4.7"),
		ReasoningType:      textutil.Value(modelcontract.ReasoningTypeGrok),
		ResponsesPolicy:    policy,
		TokenEstimator:     GrokTokenEstimator{},
		RequestCompression: httpcompression.ContentCodingIdentity,
		Capabilities: ProviderCapabilities{
			ProviderID: id, SupportsResponsesAPI: true, SupportsReasoningEncrypted: true,
			SupportsPromptCacheKey: true, SupportsFastMode: true,
			SupportsResponsesCompact: nativeCompaction, SupportsNativeWebSearch: true,
		},
		NewErrorReducer: newGrokErrorReducer,
	}
}

func deepseekModelContract(model string, pricing TokenPricing, vision bool) ModelCapabilityContract {
	return ModelCapabilityContract{
		Model: model, ContextWindowTokens: 1_000_000, TokenPricing: &pricing,
		DefaultReasoningEffort: textutil.Value("high"), SupportsReasoningEffort: true,
		SupportedReasoningEfforts: []string{"none", "low", "high", "max"},
		SupportsVisionInputs:      vision,
	}
}

func grokModelContract(model string, cutoff time.Month, proxyContext *ModelMetadata) ModelCapabilityContract {
	return ModelCapabilityContract{
		Model: model, ContextWindowTokens: 500_000,
		// https://docs.x.ai/developers/pricing (standard short context, 2026-10-15).
		TokenPricing:            &TokenPricing{2_000, 500, 6_000},
		DefaultReasoningEffort:  textutil.Value("high"),
		VariantContexts:         map[string]*ModelMetadata{string(config.ConnectionGrokCLIProxy): proxyContext},
		KnowledgeCutoff:         &ModelKnowledgeCutoff{Month: cutoff, Year: 2026},
		SupportsReasoningEffort: true, SupportedReasoningEfforts: []string{"low", "medium", "high", "xhigh"},
		SupportsReasoningSummary: true, SupportsVisionInputs: true,
	}
}

func gpt6ModelContract(model string, cutoff time.Month, efforts []string, pricing TokenPricing, codexContextWindow int) ModelCapabilityContract {
	return ModelCapabilityContract{
		Model:                         model,
		DefaultReasoningEffort:        textutil.Value("medium"),
		TokenPricing:                  &pricing,
		ContextWindowTokens:           272_000,
		LargeContextWindowTokens:      textutil.Value(1_050_000),
		VariantContexts:               map[string]*ModelMetadata{"chatgpt-codex": {ContextWindowTokens: codexContextWindow, LargeContextWindowTokens: textutil.Value(872_000)}},
		KnowledgeCutoff:               &ModelKnowledgeCutoff{Month: cutoff, Year: 2026},
		SupportsReasoningEffort:       true,
		SupportsNativeThinkingUpdates: true,
		SupportedReasoningEfforts:     efforts,
		SupportsReasoningSummary:      true,
		SupportsVerbosity:             true,
		SupportedVerbosityLevels:      []string{"low", "medium", "high"},
		SupportsVisionInputs:          true,
	}
}

func mustBuildProviderRegistry(contracts []ProviderContract) providerRegistry {
	registry := providerRegistry{
		contractsByProvider:  make(map[Provider]ProviderContract, len(contracts)),
		providerVariantsByID: make(map[string]ProviderVariantRegistration),
		modelContractsByName: make(map[string]modelCapabilityRegistration),
		modelMatchers:        make([]ProviderContract, 0, len(contracts)),
	}

	for _, contract := range contracts {
		if contract.Provider == "" {
			panic("provider contract missing provider key")
		}
		if contract.NewClient == nil {
			panic(fmt.Sprintf("provider %q missing client factory", contract.Provider))
		}
		if len(contract.ProviderVariants) == 0 {
			panic(fmt.Sprintf("provider %q missing provider variants", contract.Provider))
		}
		if _, exists := registry.contractsByProvider[contract.Provider]; exists {
			panic(fmt.Sprintf("duplicate provider contract for %q", contract.Provider))
		}
		registry.contractsByProvider[contract.Provider] = contract
		if contract.MatchModel != nil {
			registry.modelMatchers = append(registry.modelMatchers, contract)
		}

		for _, variant := range contract.ProviderVariants {
			normalizedID := strings.ToLower(strings.TrimSpace(variant.ProviderID))
			if normalizedID == "" {
				panic(fmt.Sprintf("provider %q has empty provider_id variant", contract.Provider))
			}
			if variant.NewErrorReducer == nil {
				panic(fmt.Sprintf("provider %q missing reducer factory for provider_id %q", contract.Provider, normalizedID))
			}
			if strings.TrimSpace(variant.Capabilities.ProviderID) == "" {
				variant.Capabilities.ProviderID = normalizedID
			}
			if strings.ToLower(strings.TrimSpace(variant.Capabilities.ProviderID)) != normalizedID {
				panic(fmt.Sprintf("provider %q capabilities provider_id %q does not match variant key %q", contract.Provider, variant.Capabilities.ProviderID, normalizedID))
			}
			if _, exists := registry.providerVariantsByID[normalizedID]; exists {
				panic(fmt.Sprintf("duplicate provider variant registration for provider_id %q", normalizedID))
			}
			registry.providerVariantsByID[normalizedID] = ProviderVariantRegistration{Provider: contract.Provider, Variant: variant}
		}

		for _, modelContract := range contract.ModelContracts {
			if price := modelContract.TokenPricing; price != nil && (price.Input < 0 || price.CachedInput < 0 || price.Output < 0) {
				panic(fmt.Sprintf("model %q has invalid token pricing", modelContract.Model))
			}
			normalizedModel := strings.ToLower(strings.TrimSpace(modelContract.Model))
			if normalizedModel == "" {
				panic(fmt.Sprintf("provider %q has empty model contract key", contract.Provider))
			}
			if _, exists := registry.modelContractsByName[normalizedModel]; exists {
				panic(fmt.Sprintf("duplicate model contract registration for %q", normalizedModel))
			}
			registry.modelContractsByName[normalizedModel] = modelCapabilityRegistration{Provider: contract.Provider, Contract: modelContract}
			registry.modelContracts = append(registry.modelContracts, modelContract)
		}
	}

	for id, registration := range registry.providerVariantsByID {
		if model := registration.Variant.DefaultModel; model != nil {
			catalog, exists := registry.modelContractsByName[*model]
			if !exists || catalog.Provider != registration.Provider || catalog.Contract.DefaultReasoningEffort == nil {
				panic(fmt.Sprintf("provider variant %q requires a catalogued default model and reasoning effort", id))
			}
		}
	}
	return registry
}

func newUnsupportedProviderClientFactory(provider Provider) ProviderClientFactory {
	return func(_ ProviderClientOptions) (Client, error) {
		return nil, fmt.Errorf("%w: %s (not implemented)", ErrUnsupportedProvider, provider)
	}
}

func newResponsesProviderClient(opts ProviderClientOptions) (Client, error) {
	if opts.Auth == nil {
		return nil, fmt.Errorf("Responses auth provider is required")
	}
	transport, err := newResponsesHTTPTransport(opts)
	if err != nil {
		return nil, err
	}
	return newIdleWatchdogClient(NewResponsesClient(transport, opts.UsageObserver), transport.Client.Timeout), nil
}

func newResponsesHTTPTransport(opts ProviderClientOptions) (*HTTPTransport, error) {
	transport, err := NewHTTPTransport(opts.Auth, opts.Registration)
	if err != nil {
		return nil, err
	}
	transport.ConnectionID = opts.ConnectionID
	if opts.Registration.Provider == ProviderOpenCode {
		if opts.SessionID == nil || opts.SessionID.IsZero() {
			return nil, fmt.Errorf("%w: OpenCode requires a Kent Session UUID", ErrInvalidRequest)
		}
		transport.registration.Variant.ResponsesPolicy = openCodeResponsesPolicy{sessionID: *opts.SessionID}
	}
	transport.Debug = opts.Debug
	if opts.HTTPClient != nil {
		transport.Client = opts.HTTPClient
	}
	if opts.HTTPClient == nil {
		transport.Client = NewProviderHTTPClient(transport.serviceBaseURL(), transport.Client.Timeout)
	}
	transport.ModelVerbosity = strings.ToLower(strings.TrimSpace(opts.ModelVerbosity))
	transport.CyberAccess = opts.CyberAccess
	if opts.ProviderIdentifier != nil {
		transport.ProviderIdentifier = *opts.ProviderIdentifier
	}
	if opts.ContextWindowTokens > 0 {
		transport.ContextWindowTokens = opts.ContextWindowTokens
	}
	if opts.ProviderCapabilitiesOverride != nil {
		caps := *opts.ProviderCapabilitiesOverride
		transport.ProviderCapabilitiesOverride = &caps
	}
	if opts.RequestCapabilities != nil {
		caps := *opts.RequestCapabilities
		transport.RequestCapabilities = &caps
	}
	transport.Store = opts.Store
	return transport, nil
}

func NewProviderClient(opts ProviderClientOptions) (Client, error) {
	if opts.Registration.Provider == "" || opts.Registration.Variant.ProviderID == "" {
		return nil, fmt.Errorf("%w: resolved provider registration is required", ErrUnsupportedProvider)
	}
	provider := opts.Registration.Provider
	if opts.CyberAccess && (provider != ProviderOpenAI || !opts.Registration.Variant.Capabilities.IsOpenAIFirstParty) {
		return nil, fmt.Errorf("%w: cybersecurity access requires a first-party OpenAI connection", ErrUnsupportedProvider)
	}
	if opts.ContextWindowTokens <= 0 {
		if model, known := LookupModelCapabilityContract(opts.Model); known {
			if meta := model.ContextMetadata(opts.Registration.Variant.ProviderID); meta != nil {
				opts.ContextWindowTokens = meta.ContextWindowTokens
			}
		}
	}
	contract, ok := globalProviderRegistry.contractsByProvider[provider]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedProvider, provider)
	}
	return contract.NewClient(opts)
}

func InferProviderFromModel(model string) (Provider, error) {
	normalizedModel := strings.TrimSpace(model)
	if normalizedModel == "" {
		return "", fmt.Errorf("%w: model is required to infer provider", ErrUnsupportedProvider)
	}
	if model, present := lookupModelCapabilityRegistration(normalizedModel); present {
		return model.Provider, nil
	}
	for _, contract := range globalProviderRegistry.modelMatchers {
		if contract.MatchModel(normalizedModel) {
			return contract.Provider, nil
		}
	}
	return "", fmt.Errorf("%w: no provider contract matches model %q", ErrUnsupportedProvider, normalizedModel)
}

func matchOpenAIModelFamily(model string) bool {
	normalizedModel := strings.ToLower(strings.TrimSpace(model))
	if normalizedModel == "" {
		return false
	}
	if strings.HasPrefix(normalizedModel, "gpt-") {
		return true
	}
	return false
}
