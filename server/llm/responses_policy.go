package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/responses"
)

// The registry selects protocol differences; the Responses engine owns ordered
// input serialization, streaming, cancellation, and tool-call reconciliation.
type responsesPolicy interface {
	compact(context.Context, *HTTPTransport, ResponsesRequest, responsesDispatchPreparation) (ResponsesCompactionResponse, error)
	usage(responses.ResponseUsage, int) (Usage, error)
	configurePayload(responsesRequestPayloadBuilder, ResponsesRequest, OpenAIAuthMode, *responses.ResponseNewParams) error
	requestHeaders(string, ResponsesRequest, responsesDispatchPreparation) http.Header
	prepareDispatch(string, string, *CodexDispatchContext, *responses.ResponseNewParamsServiceTier, ProviderVariantContract) (*codexDispatchProjection, error)
	reasoningDelta(ReasoningEntry) ReasoningSummaryDelta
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

func (policy openAIResponsesPolicy) compact(ctx context.Context, transport *HTTPTransport, request ResponsesRequest, preparation responsesDispatchPreparation) (result ResponsesCompactionResponse, err error) {
	payload, err := transport.requestPayloadBuilder(preparation.providerCaps, policy).BuildCompactV2(request, preparation.mode)
	if err != nil {
		return ResponsesCompactionResponse{}, err
	}
	applyCodexClientMetadata(&payload, preparation.projection, nil)
	watchdog := newStreamIdleWatchdog(ctx, transport.Client.Timeout)
	defer watchdog.stop()
	stream := transport.streamResponses(watchdog.ctx, request, preparation, payload, StreamCallbacks{OnStreamActivity: watchdog.ping}, providerAttemptCompact, nil)
	defer func() { stream.accumulator.attempt.finish(ctx, stream.raw, err) }()
	const operation = "read responses compaction stream events"
	if stream.eventErr != nil {
		return ResponsesCompactionResponse{}, stream.mapError(stream.eventErr, operation)
	}
	if stream.readErr != nil {
		if errors.Is(context.Cause(watchdog.ctx), ErrModelStreamStalled) {
			return ResponsesCompactionResponse{}, fmt.Errorf("model stream stalled: %w", ErrModelStreamStalled)
		}
		return ResponsesCompactionResponse{}, stream.mapError(stream.readErr, operation)
	}
	if !stream.accumulator.hasCompleted() {
		return ResponsesCompactionResponse{}, newOpenAIProviderContractError(stream.providerID, stream.raw, errors.New(openAIResponsesStreamEndedBeforeTerminalMessage))
	}
	response, err := stream.response()
	if err != nil {
		return ResponsesCompactionResponse{}, err
	}
	checkpoint, err := requireSingleEncryptedCompactionOutput(response.OutputItems)
	if err != nil {
		return ResponsesCompactionResponse{}, newOpenAIProviderContractError(stream.providerID, stream.raw, err)
	}
	return ResponsesCompactionResponse{
		OutputItems:      []ResponseItem{checkpoint},
		Usage:            response.Usage,
		ProviderEvidence: response.ProviderEvidence,
	}, nil
}

func (openAIResponsesPolicy) reasoningDelta(entry ReasoningEntry) ReasoningSummaryDelta {
	return reasoningSummaryDeltaFromText(entry.SourceCoordinate, entry.ItemIdentity, reasoningRoleSummary, entry.Text)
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

func (openAIResponsesPolicy) configurePayload(b responsesRequestPayloadBuilder, request ResponsesRequest, mode OpenAIAuthMode, out *responses.ResponseNewParams) error {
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
	if shouldApplyReasoningEffort(request.SupportsReasoningEffort, request.Model, request.ReasoningEffort) {
		out.Reasoning = buildReasoningParam(request.Model, request.ReasoningEffort)
		out.Include = append(out.Include, responses.ResponseIncludableReasoningEncryptedContent)
	}
	if !mode.IsOAuth {
		applySamplingControls(request, out)
	}
	return applyResponseTextConfig(request, configuredTextVerbosity(request.Model, b.modelVerbosity, b.capabilities), out)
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

func applySamplingControls(request ResponsesRequest, out *responses.ResponseNewParams) {
	if request.MaxTokens > 0 {
		out.MaxOutputTokens = openai.Int(int64(request.MaxTokens))
	}
	if request.Temperature != 0 {
		out.Temperature = openai.Float(request.Temperature)
	}
}

func applyResponseTextConfig(request ResponsesRequest, verbosity string, out *responses.ResponseNewParams) error {
	textConfig, ok, err := buildResponseTextConfig(request.StructuredOutput, verbosity)
	if err != nil {
		return err
	}
	if ok {
		out.Text = textConfig
	}
	return nil
}
