package llm

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/responses"
)

// The registry selects protocol differences; the Responses engine owns ordered
// input serialization, streaming, cancellation, and tool-call reconciliation.
type responsesPolicy interface {
	compact(context.Context, *HTTPTransport, ResponsesRequest, responsesDispatchPreparation, int) (ResponsesCompactionResponse, error)
	usage(responses.ResponseUsage, int) (Usage, error)
	configurePayload(responsesRequestPayloadBuilder, responsesPayloadControls, OpenAIAuthMode, *responses.ResponseNewParams) error
	requestHeaders(string, ResponsesRequest, responsesDispatchPreparation) http.Header
	prepareDispatch(string, string, *CodexDispatchContext, *responses.ResponseNewParamsServiceTier, ProviderVariantContract) (*codexDispatchProjection, error)
	reasoningDelta(*streamingReasoningEntry) ReasoningSummaryDelta
	reasoningEntries([]ReasoningEntry) []ReasoningEntry
	isHostedCustomToolCall(string) bool
}

type openAIResponsesPolicy struct{}

func (openAIResponsesPolicy) isHostedCustomToolCall(string) bool { return false }

func (openAIResponsesPolicy) usage(raw responses.ResponseUsage, window int) (Usage, error) {
	usage := usageFromSDK(raw, window)
	if usage.InputTokens != nil {
		usage.ContextUsage = &ContextUsage{Tokens: *usage.InputTokens, MeasurementPoint: ContextMeasurementInput}
	}
	return usage, nil
}

func (openAIResponsesPolicy) compact(ctx context.Context, transport *HTTPTransport, request ResponsesRequest, preparation responsesDispatchPreparation, windowTokens int) (ResponsesCompactionResponse, error) {
	return transport.compactResponsesTriggerV2(ctx, request, preparation.authHeader, preparation.mode, preparation.variant, preparation.providerCaps, windowTokens, preparation.projection)
}

func (openAIResponsesPolicy) reasoningDelta(entry *streamingReasoningEntry) ReasoningSummaryDelta {
	return entry.summaryDelta(entry.status.partition(entry.Text))
}

func (openAIResponsesPolicy) reasoningEntries(entries []ReasoningEntry) []ReasoningEntry {
	return normalizeReasoningEntries(entries)
}

func (openAIResponsesPolicy) prepareDispatch(sessionID, model string, dispatch *CodexDispatchContext, tier *responses.ResponseNewParamsServiceTier, variant ProviderVariantContract) (*codexDispatchProjection, error) {
	return validateOpenAIDispatch(sessionID, model, dispatch, variant.ProviderID == "chatgpt-codex", tier)
}

func (openAIResponsesPolicy) requestHeaders(identifier string, request ResponsesRequest, preparation responsesDispatchPreparation) http.Header {
	headers := http.Header{}
	headers.Set("originator", identifier)
	if request.SessionID != nil {
		headers.Set("session-id", *request.SessionID)
	}
	if preparation.mode.IsOAuth && preparation.mode.AccountID != "" {
		headers.Set("ChatGPT-Account-Id", preparation.mode.AccountID)
	}
	if projection := preparation.projection; projection != nil {
		headers.Set("x-codex-routing-hint", projection.RoutingHint)
		if turnState, present := request.CodexDispatch.turnStateForRequest(); present {
			headers.Set(codexTurnStateHeader, turnState)
		}
	}
	return headers
}

func (openAIResponsesPolicy) configurePayload(b responsesRequestPayloadBuilder, request responsesPayloadControls, mode OpenAIAuthMode, out *responses.ResponseNewParams) error {
	if b.cyberAccess {
		out.AccessPrograms = responses.ResponseNewParamsAccessPrograms{Cyber: "daybreak_blue"}
	}
	out.Store = openai.Bool(b.store)
	if len(out.Tools) > 0 {
		out.ParallelToolCalls = openai.Bool(true)
	}
	if request.EnableNativeWebSearch {
		out.Include = append(out.Include, responses.ResponseIncludableWebSearchCallResults, responses.ResponseIncludableWebSearchCallActionSources)
	}
	if shouldApplyReasoningEffort(request.SupportsReasoningEffort, request.model, request.ReasoningEffort) {
		out.Reasoning = buildReasoningParam(request.model, request.ReasoningEffort)
		out.Include = append(out.Include, responses.ResponseIncludableReasoningEncryptedContent)
	}
	if !mode.IsOAuth {
		applySamplingControls(request, out)
	}
	return applyResponseTextConfig(request, configuredTextVerbosity(request.model, b.modelVerbosity, b.capabilities), out)
}

func ValidateModelReasoningEffort(model, effort string) error {
	contract, known := LookupModelCapabilityContract(model)
	if !known || (!contract.SupportsReasoningEffort && effort == "") {
		return nil
	}
	if slices.Contains(contract.SupportedReasoningEfforts, effort) {
		return nil
	}
	return fmt.Errorf("%w: model %q does not support reasoning effort %q", ErrInvalidRequest, model, effort)
}

func applySamplingControls(request responsesPayloadControls, out *responses.ResponseNewParams) {
	if request.MaxTokens > 0 {
		out.MaxOutputTokens = openai.Int(int64(request.MaxTokens))
	}
	if request.Temperature != 0 {
		out.Temperature = openai.Float(request.Temperature)
	}
}

func applyResponseTextConfig(request responsesPayloadControls, verbosity string, out *responses.ResponseNewParams) error {
	textConfig, ok, err := buildResponseTextConfig(request.output, verbosity)
	if err != nil {
		return err
	}
	if ok {
		out.Text = textConfig
	}
	return nil
}
