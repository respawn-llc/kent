package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"core/server/authmanager"
	"core/shared/config"
	"core/shared/llmerrors"
	"core/shared/modelcontract"
	"core/shared/textutil"

	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
)

const (
	defaultOpenAIBaseURL   = "https://api.openai.com/v1"
	codexResponsesEndpoint = "https://chatgpt.com/backend-api/codex/responses"
	reasoningRoleSummary   = "reasoning"
)

const openAIResponsesStreamEndedBeforeTerminalMessage = "OpenAI-compatible Responses SSE stream ended before a terminal Responses event"

type DispatchAuthProvider interface {
	// A nil result explicitly selects auth-less access; errors never do.
	ResolveDispatchAuth(context.Context) (*DispatchAuth, error)
}

type DispatchAuth struct {
	Header string
	Mode   OpenAIAuthMode
}

type OpenAIAuthMode struct {
	IsOAuth   bool
	AccountID string
}

type responsesDispatchPreparation struct {
	authHeader   string
	mode         OpenAIAuthMode
	variant      ProviderVariantContract
	providerCaps ProviderCapabilities
	projection   *codexDispatchProjection
}

type HTTPTransport struct {
	Debug                        bool
	Client                       *http.Client
	Auth                         DispatchAuthProvider
	registration                 ProviderVariantRegistration
	ConnectionID                 *config.ConnectionID
	Store                        bool
	ModelVerbosity               string
	CyberAccess                  bool
	ContextWindowTokens          int
	ProviderIdentifier           string
	ProviderCapabilitiesOverride *ProviderCapabilities
	RequestCapabilities          *ProviderCapabilities

	generationMu sync.Mutex
	socket       *responsesGenerationSocket
}

func NewHTTPTransport(auth DispatchAuthProvider, registration ProviderVariantRegistration) (*HTTPTransport, error) {
	if registration.Provider == "" || registration.Variant.ResponsesPolicy == nil || registration.Variant.BaseURL == nil || *registration.Variant.BaseURL == "" {
		return nil, fmt.Errorf("%w: resolved Responses registration and endpoint are required", ErrInvalidRequest)
	}
	return &HTTPTransport{
		Client:              NewHTTPClient(120 * time.Second),
		Auth:                auth,
		registration:        registration,
		ProviderIdentifier:  config.Command,
		ContextWindowTokens: config.DefaultOnboardingSettings().ModelContextWindow,
	}, nil
}

func (t *HTTPTransport) providerUserAgent() string {
	return ProviderUserAgent(t.ProviderIdentifier)
}

func ProviderUserAgent(identifier string) string { return identifier + "/" + config.Version }

func (t *HTTPTransport) Generate(ctx context.Context, request ResponsesRequest, callbacks StreamCallbacks) (result ResponsesResponse, err error) {
	defer func() { t.identifyProviderError(err) }()
	if t.Client == nil {
		t.Client = NewHTTPClient(120 * time.Second)
	}
	if t.registration.Variant.generationProtocol == responsesWebsocket {
		return t.generateWebsocket(ctx, request, callbacks)
	}
	preparation, err := t.prepareDispatch(
		ctx,
		request.SessionID,
		request.Model,
		request.CodexDispatch,
		request.FastMode,
	)
	if err != nil {
		return ResponsesResponse{}, err
	}
	payload, err := t.buildDispatchPayload(request, preparation.mode, preparation.providerCaps, preparation.projection)
	if err != nil {
		return ResponsesResponse{}, err
	}
	if err := request.ObserveAttempt.beforeSend(payload); err != nil {
		return ResponsesResponse{}, err
	}
	stream := t.streamResponses(ctx, request, preparation, payload, callbacks, providerAttemptGenerate, validGenerationEvent)
	defer func() { stream.accumulator.attempt.finish(ctx, stream.raw, err) }()
	if stream.eventErr != nil {
		return ResponsesResponse{}, stream.mapError(stream.eventErr, "read responses stream events")
	}
	if err := generationStreamError(ctx, stream.providerID, stream.raw, stream.accumulator.hasCompleted(), stream.readErr); err != nil {
		return ResponsesResponse{}, err
	}
	return stream.response()
}

// The generated union decoder accepts some non-string discriminator values.
func validGenerationEvent(event responses.ResponseStreamEventUnion) bool {
	var eventType string
	return event.JSON.Type.Valid() && json.Unmarshal([]byte(event.JSON.Type.Raw()), &eventType) == nil && eventType != ""
}

type responsesHTTPStream struct {
	accumulator       *responseStreamAccumulator
	raw               *http.Response
	providerID        string
	evidence          modelcontract.ProviderUsageEvidence
	eventErr, readErr error
}

func (s responsesHTTPStream) mapError(err error, operation string) error {
	return newResponsesRequestErrorMapper(s.providerID).Map(err, s.raw, operation)
}

func (s responsesHTTPStream) response() (ResponsesResponse, error) {
	return responseFromStreamAccumulator(s.accumulator, s.providerID, s.raw, s.evidence)
}

func (t *HTTPTransport) streamResponses(
	ctx context.Context,
	request ResponsesRequest,
	preparation responsesDispatchPreparation,
	payload responses.ResponseNewParams,
	callbacks StreamCallbacks,
	operation providerAttemptOperation,
	validEvent func(responses.ResponseStreamEventUnion) bool,
) responsesHTTPStream {
	variant := preparation.variant
	service := responses.NewResponseService(
		option.WithBaseURL(t.serviceBaseURL()),
		option.WithHTTPClient(t.streamingHTTPClient()),
		option.WithMaxRetries(0),
	)
	reqOpts := t.buildRequestOptions(request, preparation)
	var rawResp *http.Response
	reqOpts = append(reqOpts, requestCompressionOption(variant), option.WithResponseInto(&rawResp))

	requestEvidence := t.providerUsageRequestEvidence(request, preparation, payload)
	attempt := t.startProviderAttempt(ctx, request, preparation, requestEvidence.RequestedServiceTier, operation)
	stream := service.NewStreaming(ctx, payload, reqOpts...)
	defer func() { _ = stream.Close() }()

	dispatch := codexTurnStateObserver(preparation.projection, request.CodexDispatch)
	providerID := variant.ProviderID
	accumulator := newResponseStreamAccumulator(callbacks, t.ContextWindowTokens, variant.ResponsesPolicy)
	accumulator.attempt = attempt
	headersObserved := false
	result := responsesHTTPStream{accumulator: accumulator, providerID: providerID, evidence: requestEvidence}
	observeCodexTurnStateResponseHeader(dispatch, rawResp, &headersObserved)
	for stream.Next() {
		observeCodexTurnStateResponseHeader(dispatch, rawResp, &headersObserved)
		if callbacks.OnStreamActivity != nil {
			callbacks.OnStreamActivity()
		}
		event := stream.Current()
		if validEvent != nil && !validEvent(event) {
			result.readErr = newOpenAIProviderContractError(
				providerID,
				rawResp,
				errors.New("OpenAI-compatible Responses stream emitted an event without a valid type"),
			)
			break
		}
		accumulator.Consume(event)
		if err := accumulator.Err(providerID, newResponsesStatus(rawResp)); err != nil {
			result.eventErr = err
			break
		}
	}
	observeCodexTurnStateResponseHeader(dispatch, rawResp, &headersObserved)
	result.raw = rawResp
	if result.readErr == nil {
		result.readErr = stream.Err()
	}
	return result
}

func generationStreamError(ctx context.Context, providerID string, rawResp *http.Response, completed bool, err error) error {
	if completed && (err == nil || !callerCanceledStreamRead(ctx)) {
		return nil
	}
	cause := errors.New(openAIResponsesStreamEndedBeforeTerminalMessage)
	if err != nil {
		if rawResp == nil || rawResp.StatusCode >= 300 ||
			(!isResponsesStreamFramingError(err) && !isResponsesStreamReadTruncation(err)) {
			return newResponsesRequestErrorMapper(providerID).Map(err, rawResp, "read responses stream events")
		}
		cause = fmt.Errorf("%s: %w", openAIResponsesStreamEndedBeforeTerminalMessage, err)
	}
	if rawResp != nil {
		if rawResp.StatusCode >= 300 || isResponsesStreamFramingError(err) {
			cause = newOpenAIProviderContractError(providerID, rawResp, cause)
		} else {
			cause = newOpenAIResponsesStreamPrematureEndError(providerID, rawResp, cause)
		}
	}
	return fmt.Errorf("read responses stream events: %w", cause)
}

func responseFromStreamAccumulator(
	accumulator *responseStreamAccumulator,
	providerID string,
	rawResp *http.Response,
	requestEvidence modelcontract.ProviderUsageEvidence,
) (ResponsesResponse, error) {
	response, err := accumulator.Response()
	if err != nil {
		return ResponsesResponse{}, fmt.Errorf(
			"read responses stream events: %w",
			newOpenAIProviderContractError(providerID, rawResp, err),
		)
	}
	response.ProviderEvidence.ServedModel = servedModelMetadata(rawResp, optionalStringValue(response.ProviderEvidence.ServedModel))
	response.attemptDiagnostic = accumulator.attempt
	response.ReasoningIncluded = reasoningIncludedMetadata(rawResp)
	response.ProviderEvidence.ProviderID = requestEvidence.ProviderID
	response.ProviderEvidence.RequestedModel = requestEvidence.RequestedModel
	response.ProviderEvidence.RequestedServiceTier = requestEvidence.RequestedServiceTier
	response.ProviderEvidence.RequestedHostedTools = requestEvidence.RequestedHostedTools
	return response, nil
}

func (t *HTTPTransport) providerUsageRequestEvidence(
	request ResponsesRequest,
	preparation responsesDispatchPreparation,
	payload responses.ResponseNewParams,
) modelcontract.ProviderUsageEvidence {
	evidence := modelcontract.ProviderUsageEvidence{
		ProviderID:     textutil.Value(preparation.variant.ProviderID),
		RequestedModel: request.Model,
	}
	if tier := strings.TrimSpace(string(payload.ServiceTier)); tier != "" {
		evidence.RequestedServiceTier = textutil.Value(tier)
	}
	for _, tool := range payload.Tools {
		if tool.OfWebSearch == nil {
			continue
		}
		evidence.RequestedHostedTools = append(evidence.RequestedHostedTools, modelcontract.HostedToolConfiguration{
			Type: string(tool.OfWebSearch.Type),
		})
	}
	return evidence
}

func isResponsesStreamFramingError(err error) bool {
	if err == nil {
		return false
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return true
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return true
	}
	return false
}

func isResponsesStreamReadTruncation(err error) bool {
	return errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
}

type responsesStatus struct {
	Code int
}

func newResponsesStatus(rawResp *http.Response) *responsesStatus {
	if rawResp == nil {
		return nil
	}
	return &responsesStatus{Code: rawResp.StatusCode}
}

func newOpenAIProviderContractError(providerID string, rawResp *http.Response, cause error) error {
	var status *int
	if rawResp != nil && rawResp.StatusCode != http.StatusSwitchingProtocols {
		status = &rawResp.StatusCode
	}
	providerErr := llmerrors.NewProviderContractError(providerID, status, cause)
	enrichProviderAPIErrorFromResponseHeaders(providerErr, rawResp)
	return providerErr
}

func newOpenAIResponsesStreamPrematureEndError(providerID string, rawResp *http.Response, cause error) *ProviderAPIError {
	message := cause.Error()
	providerErr := &ProviderAPIError{
		ProviderID: providerID,
		StatusCode: textutil.Value(rawResp.StatusCode),
		Code:       UnifiedErrorCodeUnknown,
		Message:    message,
		Raw:        message,
		Err:        cause,
	}
	enrichProviderAPIErrorFromResponseHeaders(providerErr, rawResp)
	return providerErr
}

func callerCanceledStreamRead(ctx context.Context) bool {
	if ctx.Err() == nil {
		return false
	}
	return !errors.Is(context.Cause(ctx), ErrModelStreamStalled)
}

func (t *HTTPTransport) streamingHTTPClient() *http.Client {
	transport := t.Client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	return &http.Client{Transport: transport}
}

func (t *HTTPTransport) Compact(ctx context.Context, request ResponsesRequest) (result ResponsesCompactionResponse, err error) {
	defer func() { t.identifyProviderError(err) }()
	if t.Client == nil {
		t.Client = NewHTTPClient(120 * time.Second)
	}
	preparation, err := t.prepareDispatch(
		ctx,
		request.SessionID,
		request.Model,
		request.CodexDispatch,
		request.FastMode,
	)
	if err != nil {
		return ResponsesCompactionResponse{}, err
	}
	if !preparation.variant.Capabilities.SupportsResponsesCompact {
		return ResponsesCompactionResponse{}, fmt.Errorf("provider %s does not support remote compaction", preparation.providerCaps.ProviderID)
	}
	return preparation.variant.ResponsesPolicy.compact(ctx, t, request, preparation)
}

func (t *HTTPTransport) identifyProviderError(err error) {
	var providerErr *ProviderAPIError
	if errors.As(err, &providerErr) {
		providerErr.ConnectionID = textutil.Pointer(t.ConnectionID)
	}
}

func codexTurnStateObserver(projection *codexDispatchProjection, dispatch *CodexDispatchContext) *CodexDispatchContext {
	if projection == nil {
		return nil
	}
	return dispatch
}

func (t *HTTPTransport) prepareDispatch(
	ctx context.Context,
	sessionID *string,
	model string,
	dispatch *CodexDispatchContext,
	fastMode bool,
) (responsesDispatchPreparation, error) {
	if err := validateResponsesDispatchIdentity(sessionID, dispatch); err != nil {
		return responsesDispatchPreparation{}, err
	}
	authHeader, mode, err := t.resolveAuth(ctx)
	if err != nil {
		return responsesDispatchPreparation{}, err
	}
	preparation, err := t.projectDispatch(*sessionID, model, dispatch, fastMode, mode)
	preparation.authHeader = authHeader
	return preparation, err
}

func validateResponsesDispatchIdentity(sessionID *string, dispatch *CodexDispatchContext) error {
	if sessionID == nil {
		return fmt.Errorf("%w: Session identity is required for dispatch", ErrInvalidRequest)
	}
	return validateSessionDispatchPairing(sessionID, dispatch)
}

func (t *HTTPTransport) projectDispatch(sessionID string, model string, dispatch *CodexDispatchContext, fastMode bool, mode OpenAIAuthMode) (responsesDispatchPreparation, error) {
	variant := t.registration.Variant
	providerCaps := t.providerCapabilitiesForVariant(variant)
	projection, err := variant.ResponsesPolicy.prepareDispatch(
		sessionID,
		model,
		dispatch,
		effectiveServiceTier(fastMode, t.effectiveRequestCapabilities(providerCaps)),
		variant,
	)
	if err != nil {
		return responsesDispatchPreparation{}, err
	}
	if projection != nil {
		var accountID *string
		if mode.IsOAuth && mode.AccountID != "" {
			accountID = &mode.AccountID
		}
		dispatch.bindTurnState(accountID, t.serviceBaseURL())
	}
	return responsesDispatchPreparation{
		mode:         mode,
		variant:      variant,
		providerCaps: providerCaps,
		projection:   projection,
	}, nil
}

func requireSingleEncryptedCompactionOutput(items []ResponseItem) (ResponseItem, error) {
	counts := make(map[ResponseItemType]int)
	compactions := make([]ResponseItem, 0, 1)
	for _, item := range items {
		counts[item.Type]++
		if item.Type == ResponseItemTypeCompaction {
			compactions = append(compactions, item)
		}
	}
	if len(compactions) != 1 {
		reason := CompactionCheckpointReasonZero
		if len(compactions) > 1 {
			reason = CompactionCheckpointReasonMultiple
		}
		return ResponseItem{}, &CompactionCheckpointContractError{
			Reason:           reason,
			CompactionCount:  len(compactions),
			OutputCount:      len(items),
			OutputTypeCounts: counts,
		}
	}
	if _, ok := textutil.OptionalTrimmed(compactions[0].EncryptedContent); !ok {
		return ResponseItem{}, &CompactionCheckpointContractError{
			Reason:           CompactionCheckpointReasonMissingEncryptedContent,
			CompactionCount:  len(compactions),
			OutputCount:      len(items),
			OutputTypeCounts: counts,
		}
	}
	return compactions[0], nil
}

func (t *HTTPTransport) ProviderCapabilities(context.Context) (ProviderCapabilities, error) {
	return t.providerCapabilitiesForVariant(t.registration.Variant), nil
}

func (t *HTTPTransport) resolveAuth(ctx context.Context) (string, OpenAIAuthMode, error) {
	if t.Auth == nil {
		return "", OpenAIAuthMode{}, &AuthError{Err: auth.ErrAuthNotConfigured}
	}
	result, err := t.Auth.ResolveDispatchAuth(ctx)
	if err != nil {
		var authErr *AuthError
		if errors.As(err, &authErr) {
			return "", OpenAIAuthMode{}, err
		}
		return "", OpenAIAuthMode{}, &AuthError{Err: err}
	}
	if result == nil {
		return "", OpenAIAuthMode{}, nil
	}
	if strings.TrimSpace(result.Header) == "" {
		return "", OpenAIAuthMode{}, &AuthError{Err: errors.New("dispatch credential is empty")}
	}
	return result.Header, result.Mode, nil
}
