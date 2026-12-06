package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"core/shared/llmerrors"
	"core/shared/textutil"

	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"
)

type responsesErrorReducer struct {
	providerID                  string
	classify                    func(ProviderErrorEvidence) UnifiedErrorCode
	validateStreamError         func(responsesErrorPayload, string) (ProviderErrorEventKind, error)
	adaptPayload                func(responsesErrorPayload) responsesErrorPayload
	eventRetryAfter             func(ProviderErrorEventKind, responsesErrorPayload) *time.Time
	honorRetryVeto              bool
	honorRetryAfterMilliseconds bool
}

type opaqueProviderErrorReducer struct {
	providerID string
}

func newOpenAICompatibleErrorReducer(providerID string) ProviderErrorReducer {
	return responsesErrorReducer{
		providerID:                  strings.TrimSpace(providerID),
		classify:                    classifyOpenAIResponsesError,
		validateStreamError:         validateOpenAIResponsesStreamError,
		honorRetryAfterMilliseconds: providerID == "openai",
	}
}

func newChatGPTErrorReducer(providerID string) ProviderErrorReducer {
	return responsesErrorReducer{
		providerID: providerID,
		classify: func(evidence ProviderErrorEvidence) UnifiedErrorCode {
			category := classifyOpenAIResponsesError(evidence)
			if category == UnifiedErrorCodeUnknown &&
				(responsesErrorCodeText(evidence.Code) == "usage_limit_reached" || evidence.ProviderType == "usage_limit_reached") {
				return UnifiedErrorCodeUsageExhausted
			}
			return category
		},
		validateStreamError:         validateOpenAIResponsesStreamError,
		eventRetryAfter:             chatGPTEventRetryNotBefore,
		honorRetryAfterMilliseconds: true,
	}
}

func newOpaqueProviderErrorReducer(providerID string) ProviderErrorReducer {
	return opaqueProviderErrorReducer{providerID: strings.TrimSpace(providerID)}
}

func (r responsesErrorReducer) Reduce(err error, rawResp *http.Response) (*ProviderAPIError, bool) {
	if reduced, ok := r.reduceFromStreamError(err, newResponsesStatus(rawResp)); ok {
		reduced = r.applyHTTPRetryMetadata(reduced, rawResp, ProviderErrorSourceStreamEvent)
		enrichProviderAPIErrorFromResponseHeaders(reduced, rawResp)
		return reduced, true
	}
	selectedResponse := selectHTTPErrorResponse(err, rawResp)
	reduced, ok := r.reduceHTTPError(err, selectedResponse)
	if !ok {
		return nil, false
	}
	reduced = r.applyHTTPRetryMetadata(reduced, selectedResponse, ProviderErrorSourceHTTPResponse)
	enrichProviderAPIErrorFromResponseHeaders(reduced, selectedResponse)
	return reduced, true
}

func (r responsesErrorReducer) reduceHTTPError(
	err error,
	selectedResponse *http.Response,
) (*ProviderAPIError, bool) {
	if isFullHTTPErrorResponse(selectedResponse) {
		return r.reduceFromResponse(selectedResponse, err)
	}
	var sdkErr *openai.Error
	if errors.As(err, &sdkErr) {
		return r.reduceFromSDK(sdkErr, selectedResponse, err), true
	}
	if isHTTPErrorResponse(selectedResponse) {
		return r.reduceFromResponse(selectedResponse, err)
	}
	return nil, false
}

func selectHTTPErrorResponse(err error, capturedResponse *http.Response) *http.Response {
	var sdkErr *openai.Error
	if !errors.As(err, &sdkErr) || sdkErr.Response == nil {
		return capturedResponse
	}
	attachedResponse := sdkErr.Response
	if isFullHTTPErrorResponse(capturedResponse) {
		return capturedResponse
	}
	if isFullHTTPErrorResponse(attachedResponse) {
		return attachedResponse
	}
	if isHTTPErrorResponse(capturedResponse) {
		return capturedResponse
	}
	if isHTTPErrorResponse(attachedResponse) {
		return attachedResponse
	}
	return capturedResponse
}

func isHTTPErrorResponse(response *http.Response) bool {
	return response != nil && response.StatusCode >= http.StatusMultipleChoices
}

func isFullHTTPErrorResponse(response *http.Response) bool {
	return isHTTPErrorResponse(response) && response.Body != nil && response.Body != http.NoBody
}

func (r responsesErrorReducer) applyHTTPRetryMetadata(
	providerErr *ProviderAPIError,
	rawResp *http.Response,
	source ProviderErrorSource,
) *ProviderAPIError {
	if providerErr.Code == UnifiedErrorCodeProviderOverload && rawResp != nil {
		providerErr.RetryNotBefore = laterRetryNotBefore(
			providerErr.RetryNotBefore,
			retryNotBeforeFromHTTPHeaders(rawResp.Header, r.honorRetryAfterMilliseconds),
		)
	}
	if r.honorRetryVeto && source == ProviderErrorSourceHTTPResponse &&
		rawResp != nil && rawResp.StatusCode >= http.StatusBadRequest &&
		rawResp.Header.Get("x-should-retry") == "false" &&
		providerErr.Code == UnifiedErrorCodeProviderOverload {
		providerErr.RetryVeto = true
	}
	return providerErr
}

func (r opaqueProviderErrorReducer) Reduce(err error, rawResp *http.Response) (*ProviderAPIError, bool) {
	if reduced, ok := r.reduceFromResponse(rawResp); ok {
		enrichProviderAPIErrorFromResponseHeaders(reduced, rawResp)
		return reduced, true
	}
	if err != nil {
		message := strings.TrimSpace(err.Error())
		return &ProviderAPIError{
			ProviderID: r.providerID,
			StatusCode: nil,
			Code:       UnifiedErrorCodeUnknown,
			Message:    message,
			Raw:        message,
			Err:        err,
		}, true
	}
	return nil, false
}

func (opaqueProviderErrorReducer) Classify(evidence ProviderErrorEvidence) UnifiedErrorCode {
	if evidence.StatusCode != nil && *evidence.StatusCode == http.StatusUnauthorized {
		return UnifiedErrorCodeAuthentication
	}
	return UnifiedErrorCodeUnknown
}

func (r responsesErrorReducer) Classify(evidence ProviderErrorEvidence) UnifiedErrorCode {
	return r.classify(evidence)
}

func (r responsesErrorReducer) reduceFromStreamError(err error, responseStatus *responsesStatus) (*ProviderAPIError, bool) {
	if err == nil {
		return nil, false
	}
	var streamErr *ssestream.StreamError
	if !errors.As(err, &streamErr) {
		return nil, false
	}
	var status *int
	if responseStatus != nil {
		status = &responseStatus.Code
	}
	reduced, ok := r.reducePayload(
		streamErr.Event.Data,
		err,
		status,
		ProviderErrorSourceStreamEvent,
		streamErr.Event.Type,
	)
	if !ok {
		raw := truncateError(streamErr.Event.Data)
		return r.providerError(
			status, responsesErrorPayload{Message: raw}, raw, err,
			ProviderErrorSourceStreamEvent, resolveResponsesEventKind("", streamErr.Event.Type),
		), true
	}
	return reduced, true
}

func (r responsesErrorReducer) reducePayload(
	data []byte,
	cause error,
	status *int,
	source ProviderErrorSource,
	eventKind string,
) (*ProviderAPIError, bool) {
	payload, ok := decodeResponsesErrorPayload(data)
	if !ok {
		if source == ProviderErrorSourceStreamEvent && r.validateStreamError != nil {
			return r.providerContractError(data, cause, status), true
		}
		return nil, false
	}
	resolvedEventKind := ProviderErrorEventKindUnknown
	if source == ProviderErrorSourceStreamEvent && r.validateStreamError != nil {
		var validationErr error
		resolvedEventKind, validationErr = r.validateStreamError(payload, eventKind)
		if validationErr != nil {
			return r.providerContractError(data, errors.Join(validationErr, cause), status), true
		}
	} else if source == ProviderErrorSourceStreamEvent {
		resolvedEventKind = resolveResponsesEventKind(payload.EventType, eventKind)
	}
	if r.adaptPayload != nil {
		payload = r.adaptPayload(payload)
	}
	providerErr := r.providerError(status, payload, string(data), cause, source, resolvedEventKind)
	if source == ProviderErrorSourceStreamEvent &&
		providerErr.Code == UnifiedErrorCodeProviderOverload &&
		r.eventRetryAfter != nil {
		providerErr.RetryNotBefore = r.eventRetryAfter(resolvedEventKind, payload)
	}
	return providerErr, true
}

func (r responsesErrorReducer) providerContractError(data []byte, cause error, status *int) *ProviderAPIError {
	contractErr := llmerrors.NewProviderContractError(
		r.providerID,
		status,
		cause,
	)
	contractErr.Raw = truncateError(data)
	return contractErr
}

func (r responsesErrorReducer) providerError(
	status *int,
	payload responsesErrorPayload,
	raw string,
	cause error,
	source ProviderErrorSource,
	eventKind ProviderErrorEventKind,
) *ProviderAPIError {
	providerErr := &ProviderAPIError{
		ProviderID: r.providerID, StatusCode: status, Code: r.Classify(ProviderErrorEvidence{
			StatusCode: status, Code: payload.Code, ProviderType: payload.Type, Source: source,
			EnvelopeOrigin: payload.Origin, ErrorFieldKind: payload.ErrorFieldKind, EventKind: eventKind,
		}),
		ProviderCode: responsesErrorCodeText(payload.Code), ProviderType: payload.Type, ProviderParam: payload.Param,
		Message: payload.Message, Raw: raw, Err: cause,
	}
	return providerErr
}

func (r responsesErrorReducer) reduceFromSDK(
	sdkErr *openai.Error,
	selectedResponse *http.Response,
	cause error,
) *ProviderAPIError {
	status := sdkErr.StatusCode
	if isHTTPErrorResponse(selectedResponse) {
		status = selectedResponse.StatusCode
	}
	return r.providerError(&status, responsesErrorPayload{
		Code: responsesErrorCodeFromString(sdkErr.Code), Type: sdkErr.Type, Param: sdkErr.Param,
		Message: sdkErr.Message, Origin: ProviderErrorEnvelopeOriginSDKProjection,
	}, sdkErr.RawJSON(), cause, ProviderErrorSourceHTTPResponse, ProviderErrorEventKindUnknown)
}

func (r responsesErrorReducer) reduceFromResponse(rawResp *http.Response, cause error) (*ProviderAPIError, bool) {
	if rawResp == nil || rawResp.StatusCode < 300 {
		return nil, false
	}
	if rawResp.Body == nil {
		message := http.StatusText(rawResp.StatusCode)
		return r.providerError(
			&rawResp.StatusCode,
			responsesErrorPayload{Message: message},
			"<empty error body>",
			cause,
			ProviderErrorSourceHTTPResponse,
			ProviderErrorEventKindUnknown,
		), true
	}
	body, readErr := io.ReadAll(rawResp.Body)
	rawResp.Body.Close()
	rawResp.Body = io.NopCloser(bytes.NewReader(body))
	raw := truncateError(body)
	if readErr != nil {
		return r.providerError(
			&rawResp.StatusCode,
			responsesErrorPayload{Message: raw},
			raw,
			errors.Join(cause, readErr),
			ProviderErrorSourceHTTPResponse,
			ProviderErrorEventKindUnknown,
		), true
	}
	if reduced, ok := r.reducePayload(
		body,
		cause,
		&rawResp.StatusCode,
		ProviderErrorSourceHTTPResponse,
		"",
	); ok {
		return reduced, true
	}

	return r.providerError(
		&rawResp.StatusCode,
		responsesErrorPayload{Message: raw},
		raw,
		cause,
		ProviderErrorSourceHTTPResponse,
		ProviderErrorEventKindUnknown,
	), true
}

func (r opaqueProviderErrorReducer) reduceFromResponse(rawResp *http.Response) (*ProviderAPIError, bool) {
	if rawResp == nil || rawResp.StatusCode < 300 {
		return nil, false
	}
	if rawResp.Body == nil {
		return &ProviderAPIError{
			ProviderID: r.providerID,
			StatusCode: textutil.Value(rawResp.StatusCode),
			Code:       r.Classify(ProviderErrorEvidence{StatusCode: &rawResp.StatusCode, Source: ProviderErrorSourceHTTPResponse}),
			Message:    http.StatusText(rawResp.StatusCode),
			Raw:        "<empty error body>",
		}, true
	}
	body, _ := io.ReadAll(rawResp.Body)
	rawResp.Body.Close()
	rawResp.Body = io.NopCloser(bytes.NewReader(body))
	raw := truncateError(body)
	return &ProviderAPIError{
		ProviderID: r.providerID,
		StatusCode: textutil.Value(rawResp.StatusCode),
		Code:       r.Classify(ProviderErrorEvidence{StatusCode: &rawResp.StatusCode, Source: ProviderErrorSourceHTTPResponse}),
		Message:    raw,
		Raw:        raw,
	}, true
}

type responsesErrorPayload struct {
	EventType      string
	Type           string
	Code           *ProviderErrorCode
	Param          string
	Message        string
	Origin         ProviderErrorEnvelopeOrigin
	ErrorFieldKind ProviderErrorFieldKind
	flatError      *string
	RetryAdvice    responsesRetryAdvice
}

type responsesErrorEnvelope struct {
	Type     string                    `json:"type"`
	Code     json.RawMessage           `json:"code"`
	Param    string                    `json:"param"`
	Message  string                    `json:"message"`
	Headers  responsesRetryAfterAdvice `json:"headers"`
	Error    responsesErrorField       `json:"error"`
	Response json.RawMessage           `json:"response"`
}

type responsesErrorObject struct {
	Type    string                    `json:"type"`
	Code    json.RawMessage           `json:"code"`
	Param   string                    `json:"param"`
	Message string                    `json:"message"`
	Headers responsesRetryAfterAdvice `json:"headers"`
}

type responsesRetryAfterAdvice struct {
	RetryAfter json.RawMessage
}

func (a *responsesRetryAfterAdvice) UnmarshalJSON(data []byte) error {
	var headers struct {
		RetryAfter json.RawMessage `json:"Retry-After"`
	}
	if err := json.Unmarshal(data, &headers); err != nil {
		a.RetryAfter = nil
		return nil
	}
	a.RetryAfter = headers.RetryAfter
	return nil
}

type responsesRetryAdvice struct {
	TopLevel      json.RawMessage
	Error         json.RawMessage
	ResponseError json.RawMessage
}

type responsesErrorField struct {
	Kind   ProviderErrorFieldKind
	Object *responsesErrorObject
	Text   *string
}

func (f *responsesErrorField) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("null")) {
		f.Kind = ProviderErrorFieldKindNull
		return nil
	}
	if len(data) == 0 {
		f.Kind = ProviderErrorFieldKindMalformed
		return nil
	}
	switch data[0] {
	case '{':
		var object responsesErrorObject
		if err := json.Unmarshal(data, &object); err != nil {
			f.Kind = ProviderErrorFieldKindMalformed
			return nil
		}
		f.Kind = ProviderErrorFieldKindObject
		f.Object = &object
	case '"':
		var text string
		if err := json.Unmarshal(data, &text); err != nil {
			f.Kind = ProviderErrorFieldKindMalformed
			return nil
		}
		f.Kind = ProviderErrorFieldKindString
		f.Text = &text
	default:
		f.Kind = ProviderErrorFieldKindMalformed
	}
	return nil
}

type responsesErrorIncompleteDetails struct {
	Reason string `json:"reason"`
}

type responsesErrorResponse struct {
	IncompleteDetails json.RawMessage     `json:"incomplete_details"`
	Error             responsesErrorField `json:"error"`
}

func decodeResponsesErrorPayload(data []byte) (responsesErrorPayload, bool) {
	if len(bytes.TrimSpace(data)) == 0 {
		return responsesErrorPayload{}, false
	}
	var envelope responsesErrorEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return responsesErrorPayload{}, false
	}
	eventType := strings.TrimSpace(envelope.Type)
	payload := responsesErrorPayload{
		EventType: eventType,
		Type:      eventType,
		Code:      decodeResponsesErrorCode(envelope.Code),
		Param:     strings.TrimSpace(envelope.Param),
		Message:   strings.TrimSpace(envelope.Message),
		Origin:    ProviderErrorEnvelopeOriginTopLevel,
		RetryAdvice: responsesRetryAdvice{
			TopLevel: envelope.Headers.RetryAfter,
		},
	}
	payload.ErrorFieldKind = envelope.Error.Kind
	if nested := envelope.Error.Object; nested != nil {
		payload.RetryAdvice.Error = nested.Headers.RetryAfter
		if details, ok := decodeResponsesErrorDetails(*nested); ok {
			payload.Type = details.Type
			payload.Code = details.Code
			payload.Param = details.Param
			payload.Message = details.Message
			payload.Origin = ProviderErrorEnvelopeOriginError
		}
	}
	var response responsesErrorResponse
	if len(envelope.Response) != 0 {
		if err := json.Unmarshal(envelope.Response, &response); err != nil {
			payload.ErrorFieldKind = ProviderErrorFieldKindMalformed
		}
	}
	var incompleteDetails responsesErrorIncompleteDetails
	incompleteDetailsData := bytes.TrimSpace(response.IncompleteDetails)
	if len(incompleteDetailsData) > 0 && !bytes.Equal(incompleteDetailsData, []byte("null")) {
		if err := json.Unmarshal(incompleteDetailsData, &incompleteDetails); err != nil {
			payload.ErrorFieldKind = ProviderErrorFieldKindMalformed
		}
	}
	if nested := response.Error.Object; nested != nil {
		payload.RetryAdvice.ResponseError = nested.Headers.RetryAfter
		if details, ok := decodeResponsesErrorDetails(*nested); ok {
			payload.Type = details.Type
			payload.Code = details.Code
			payload.Param = details.Param
			payload.Message = details.Message
			payload.Origin = ProviderErrorEnvelopeOriginResponseError
		}
	}
	if eventType == "response.incomplete" {
		reason := strings.TrimSpace(incompleteDetails.Reason)
		if reason != "" {
			payload = responsesErrorPayload{
				EventType: eventType, Type: eventType,
				Code:  &ProviderErrorCode{Kind: ProviderErrorCodeKindString, Text: reason},
				Param: "response.incomplete_details.reason", Message: "response incomplete: " + reason,
				Origin:         ProviderErrorEnvelopeOriginIncomplete,
				ErrorFieldKind: payload.ErrorFieldKind,
			}
		}
	}
	if payload.Origin == ProviderErrorEnvelopeOriginTopLevel && envelope.Error.Text != nil {
		flatError := strings.TrimSpace(*envelope.Error.Text)
		payload.flatError = &flatError
	}
	if payload.Code == nil && payload.Message == "" && payload.Type == "" &&
		payload.flatError == nil && payload.ErrorFieldKind != ProviderErrorFieldKindMalformed {
		return responsesErrorPayload{}, false
	}
	return payload, true
}

type responsesErrorDetails struct {
	Type    string
	Code    *ProviderErrorCode
	Param   string
	Message string
}

func decodeResponsesErrorDetails(object responsesErrorObject) (responsesErrorDetails, bool) {
	details := responsesErrorDetails{
		Type: strings.TrimSpace(object.Type), Code: decodeResponsesErrorCode(object.Code),
		Param: strings.TrimSpace(object.Param), Message: strings.TrimSpace(object.Message),
	}
	if details.Code == nil && details.Message == "" && details.Type == "" {
		return responsesErrorDetails{}, false
	}
	return details, true
}

func decodeResponsesErrorCode(raw json.RawMessage) *ProviderErrorCode {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return nil
	}
	switch code := value.(type) {
	case string:
		return &ProviderErrorCode{Kind: ProviderErrorCodeKindString, Text: strings.TrimSpace(code)}
	case json.Number:
		return &ProviderErrorCode{Kind: ProviderErrorCodeKindNumber, Text: code.String()}
	default:
		return nil
	}
}

func responsesErrorCodeFromString(value string) *ProviderErrorCode {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &ProviderErrorCode{Kind: ProviderErrorCodeKindString, Text: value}
}

func responsesErrorCodeText(code *ProviderErrorCode) string {
	if code == nil {
		return ""
	}
	return code.Text
}

func responsesErrorCodeIsString(code *ProviderErrorCode) bool {
	return code != nil && code.Kind == ProviderErrorCodeKindString
}

func classifyOpenAIUnifiedErrorCode(statusCode *int, providerCode, providerType string) UnifiedErrorCode {
	if category := classifyResponsesErrorCode(statusCode, providerCode); category != UnifiedErrorCodeUnknown {
		return category
	}
	for _, value := range []string{providerCode, providerType} {
		switch value {
		case "insufficient_quota", "credit_balance_exhausted", "organization_spend_limit_exceeded",
			"project_spend_limit_exceeded", "organization_usage_limit_exceeded":
			return UnifiedErrorCodeUsageExhausted
		}
	}
	return UnifiedErrorCodeUnknown
}

func classifyOpenAIResponsesError(
	evidence ProviderErrorEvidence,
) UnifiedErrorCode {
	category := classifyOpenAIUnifiedErrorCode(evidence.StatusCode, responsesErrorCodeText(evidence.Code), evidence.ProviderType)
	if category != UnifiedErrorCodeUnknown {
		return category
	}
	if !responsesErrorCodeIsString(evidence.Code) || evidence.Code.Text != "server_is_overloaded" ||
		!isOpenAIResponsesOverloadEnvelope(evidence) {
		return UnifiedErrorCodeUnknown
	}
	return UnifiedErrorCodeProviderOverload
}

func isOpenAIResponsesOverloadEnvelope(evidence ProviderErrorEvidence) bool {
	if evidence.Source == ProviderErrorSourceHTTPResponse {
		return evidence.EnvelopeOrigin == ProviderErrorEnvelopeOriginError &&
			evidence.ErrorFieldKind == ProviderErrorFieldKindObject
	}
	if evidence.Source != ProviderErrorSourceStreamEvent {
		return false
	}
	switch evidence.EnvelopeOrigin {
	case ProviderErrorEnvelopeOriginTopLevel:
		return evidence.EventKind == ProviderErrorEventKindError &&
			evidence.ErrorFieldKind == ProviderErrorFieldKindMissing
	case ProviderErrorEnvelopeOriginError:
		return evidence.EventKind == ProviderErrorEventKindError &&
			evidence.ErrorFieldKind == ProviderErrorFieldKindObject
	case ProviderErrorEnvelopeOriginResponseError:
		return evidence.EventKind == ProviderErrorEventKindResponseFailed
	default:
		return false
	}
}

func validateOpenAIResponsesStreamError(
	payload responsesErrorPayload,
	transportKind string,
) (ProviderErrorEventKind, error) {
	if payload.ErrorFieldKind == ProviderErrorFieldKindMalformed {
		return ProviderErrorEventKindUnknown, errors.New("Responses stream error field has an invalid JSON kind")
	}
	if transportKind == "error" && payload.EventType != "" &&
		payload.EventType != "error" && payload.EventType != "response.failed" {
		return ProviderErrorEventKindOther, errors.New("Responses stream transport error conflicts with the explicit event type")
	}
	return resolveResponsesEventKind(payload.EventType, transportKind), nil
}

func resolveResponsesEventKind(eventType, transportKind string) ProviderErrorEventKind {
	switch eventType {
	case "error":
		return ProviderErrorEventKindError
	case "response.failed":
		return ProviderErrorEventKindResponseFailed
	case "":
		switch transportKind {
		case "error":
			return ProviderErrorEventKindError
		case "response.failed":
			return ProviderErrorEventKindResponseFailed
		default:
			return ProviderErrorEventKindUnknown
		}
	default:
		return ProviderErrorEventKindOther
	}
}

func classifyResponsesErrorCode(statusCode *int, providerCode string) UnifiedErrorCode {
	if statusCode != nil && *statusCode == 401 {
		return UnifiedErrorCodeAuthentication
	}
	if statusCode != nil && *statusCode == 426 {
		return llmerrors.UnifiedErrorCodeProtocolVersion
	}
	switch strings.ToLower(strings.TrimSpace(providerCode)) {
	case "context_length_exceeded",
		"context_window_exceeded",
		"max_context_length_exceeded",
		"token_limit_exceeded",
		"prompt_too_long",
		"input_too_long":
		return UnifiedErrorCodeContextLengthOverflow
	default:
		return UnifiedErrorCodeUnknown
	}
}
