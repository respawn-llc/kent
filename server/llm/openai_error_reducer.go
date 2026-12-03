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
	classify                    func(*int, string, string) UnifiedErrorCode
	pollableOverload            func(*ProviderAPIError, ProviderErrorSource) bool
	validOverloadEnvelope       func(responsesErrorPayload, ProviderErrorSource, string) bool
	adaptPayload                func(responsesErrorPayload) responsesErrorPayload
	eventRetryAfter             func(string, []byte) *time.Time
	honorRetryVeto              bool
	honorRetryAfterMilliseconds bool
}

type opaqueProviderErrorReducer struct {
	providerID string
}

func newOpenAICompatibleErrorReducer(providerID string) ProviderErrorReducer {
	return responsesErrorReducer{
		providerID:                  strings.TrimSpace(providerID),
		classify:                    classifyOpenAIUnifiedErrorCode,
		pollableOverload:            isOpenAIResponsesPollableOverload,
		validOverloadEnvelope:       isOpenAIResponsesOverloadEnvelope,
		honorRetryAfterMilliseconds: providerID == "openai",
	}
}

func newChatGPTErrorReducer(providerID string) ProviderErrorReducer {
	return responsesErrorReducer{
		providerID: providerID,
		classify: func(status *int, code, typ string) UnifiedErrorCode {
			category := classifyOpenAIUnifiedErrorCode(status, code, typ)
			if category == UnifiedErrorCodeUnknown && (code == "usage_limit_reached" || typ == "usage_limit_reached") {
				return UnifiedErrorCodeUsageExhausted
			}
			return category
		},
		pollableOverload:            isOpenAIResponsesPollableOverload,
		validOverloadEnvelope:       isOpenAIResponsesOverloadEnvelope,
		eventRetryAfter:             chatGPTEventRetryNotBefore,
		honorRetryAfterMilliseconds: true,
	}
}

func newOpaqueProviderErrorReducer(providerID string) ProviderErrorReducer {
	return opaqueProviderErrorReducer{providerID: strings.TrimSpace(providerID)}
}

func (r responsesErrorReducer) Reduce(err error, rawResp *http.Response) (*ProviderAPIError, bool) {
	if reduced, ok := r.reduceFromStreamError(err, newResponsesStatus(rawResp)); ok {
		return r.applyHTTPRetryMetadata(reduced, rawResp, ProviderErrorSourceStreamEvent), true
	}
	if reduced, ok := r.reduceFromSDK(err, rawResp); ok {
		return r.applyHTTPRetryMetadata(reduced, rawResp, ProviderErrorSourceHTTPResponse), true
	}
	if reduced, ok := r.reduceFromResponse(rawResp, nil); ok {
		return r.applyHTTPRetryMetadata(reduced, rawResp, ProviderErrorSourceHTTPResponse), true
	}
	return nil, false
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
		r.IsPollableOverload(providerErr, ProviderErrorSourceHTTPResponse) {
		providerErr.RetryVeto = true
	}
	return providerErr
}

func (r opaqueProviderErrorReducer) Reduce(err error, rawResp *http.Response) (*ProviderAPIError, bool) {
	if reduced, ok := r.reduceFromResponse(rawResp); ok {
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

func (r opaqueProviderErrorReducer) IsPollableOverload(*ProviderAPIError, ProviderErrorSource) bool {
	return false
}

func (r responsesErrorReducer) IsPollableOverload(providerErr *ProviderAPIError, source ProviderErrorSource) bool {
	if providerErr == nil {
		return false
	}
	if providerErr.Code == UnifiedErrorCodeProviderOverload {
		return true
	}
	return r.pollableOverload != nil && r.pollableOverload(providerErr, source)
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
		return r.providerError(status, responsesErrorPayload{Message: raw}, raw, err, ProviderErrorSourceStreamEvent, streamErr.Event.Type), true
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
		return nil, false
	}
	if source == ProviderErrorSourceStreamEvent &&
		r.validOverloadEnvelope != nil &&
		payload.ErrorFieldKind == responsesErrorFieldMalformed {
		contractErr := llmerrors.NewProviderContractError(
			r.providerID,
			status,
			errors.Join(errors.New("Responses stream error field has an invalid JSON kind"), cause),
		)
		contractErr.Raw = string(data)
		return contractErr, true
	}
	if r.adaptPayload != nil {
		payload = r.adaptPayload(payload)
	}
	providerErr := r.providerError(status, payload, string(data), cause, source, eventKind)
	if source == ProviderErrorSourceStreamEvent &&
		providerErr.Code == UnifiedErrorCodeProviderOverload &&
		r.eventRetryAfter != nil {
		providerErr.RetryNotBefore = r.eventRetryAfter(eventKind, data)
	}
	return providerErr, true
}

func (r responsesErrorReducer) providerError(
	status *int,
	payload responsesErrorPayload,
	raw string,
	cause error,
	source ProviderErrorSource,
	eventKind string,
) *ProviderAPIError {
	providerCode := responsesErrorCodeText(payload.Code)
	providerErr := &ProviderAPIError{
		ProviderID: r.providerID, StatusCode: status, Code: r.classify(status, providerCode, payload.Type),
		ProviderCode: providerCode, ProviderType: payload.Type, ProviderParam: payload.Param,
		Message: payload.Message, Raw: raw, Err: cause,
	}
	validEnvelope := r.validOverloadEnvelope == nil || r.validOverloadEnvelope(payload, source, eventKind)
	if validEnvelope && r.IsPollableOverload(providerErr, source) {
		providerErr.Code = UnifiedErrorCodeProviderOverload
	}
	return providerErr
}

func (r responsesErrorReducer) reduceFromSDK(err error, rawResp *http.Response) (*ProviderAPIError, bool) {
	if err == nil {
		return nil, false
	}
	var sdkErr *openai.Error
	if !errors.As(err, &sdkErr) {
		return nil, false
	}
	if reduced, ok := r.reducePayload(
		[]byte(sdkErr.RawJSON()),
		err,
		&sdkErr.StatusCode,
		ProviderErrorSourceHTTPResponse,
		"",
	); ok {
		if r.validOverloadEnvelope != nil &&
			reduced.Code == UnifiedErrorCodeUnknown &&
			reduced.ProviderCode == "server_is_overloaded" &&
			rawResp != nil {
			if responseReduced, responseOK := r.reduceFromResponse(rawResp, err); responseOK {
				return responseReduced, true
			}
		}
		return reduced, true
	}
	if reduced, ok := r.reduceFromResponse(rawResp, err); ok {
		return reduced, true
	}
	return r.providerError(&sdkErr.StatusCode, responsesErrorPayload{
		Code: responsesErrorCodeFromString(sdkErr.Code), Type: sdkErr.Type, Param: sdkErr.Param, Message: sdkErr.Message,
	}, sdkErr.RawJSON(), err, ProviderErrorSourceHTTPResponse, ""), true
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
			"",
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
			"",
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
		"",
	), true
}

func (r opaqueProviderErrorReducer) reduceFromResponse(rawResp *http.Response) (*ProviderAPIError, bool) {
	if rawResp == nil || rawResp.StatusCode < 300 {
		return nil, false
	}
	if rawResp.Body == nil {
		code := UnifiedErrorCodeUnknown
		if rawResp.StatusCode == 401 {
			code = UnifiedErrorCodeAuthentication
		}
		return &ProviderAPIError{
			ProviderID: r.providerID,
			StatusCode: textutil.Value(rawResp.StatusCode),
			Code:       code,
			Message:    http.StatusText(rawResp.StatusCode),
			Raw:        "<empty error body>",
		}, true
	}
	body, _ := io.ReadAll(rawResp.Body)
	rawResp.Body.Close()
	rawResp.Body = io.NopCloser(bytes.NewReader(body))
	raw := truncateError(body)
	code := UnifiedErrorCodeUnknown
	if rawResp.StatusCode == 401 {
		code = UnifiedErrorCodeAuthentication
	}
	return &ProviderAPIError{
		ProviderID: r.providerID,
		StatusCode: textutil.Value(rawResp.StatusCode),
		Code:       code,
		Message:    raw,
		Raw:        raw,
	}, true
}

type responsesErrorOrigin uint8

const (
	responsesErrorOriginTopLevel responsesErrorOrigin = iota + 1
	responsesErrorOriginError
	responsesErrorOriginResponseError
	responsesErrorOriginIncomplete
	responsesErrorOriginFlatError
)

type responsesErrorCodeKind uint8

const (
	responsesErrorCodeString responsesErrorCodeKind = iota + 1
	responsesErrorCodeNumber
)

type responsesErrorCode struct {
	kind responsesErrorCodeKind
	text string
}

type responsesErrorFieldKind uint8

const (
	responsesErrorFieldMissing responsesErrorFieldKind = iota
	responsesErrorFieldNull
	responsesErrorFieldObject
	responsesErrorFieldString
	responsesErrorFieldMalformed
)

type responsesErrorPayload struct {
	EventType      string
	Type           string
	Code           *responsesErrorCode
	Param          string
	Message        string
	Origin         responsesErrorOrigin
	ErrorFieldKind responsesErrorFieldKind
	flatError      *string
}

func decodeResponsesErrorPayload(data []byte) (responsesErrorPayload, bool) {
	if len(bytes.TrimSpace(data)) == 0 || !json.Valid(data) {
		return responsesErrorPayload{}, false
	}
	var envelope struct {
		Type     string          `json:"type"`
		Code     json.RawMessage `json:"code"`
		Param    string          `json:"param"`
		Message  string          `json:"message"`
		Error    json.RawMessage `json:"error"`
		Response json.RawMessage `json:"response"`
	}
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
		Origin:    responsesErrorOriginTopLevel,
	}
	payload.ErrorFieldKind = responsesErrorField(envelope.Error)
	if nested, ok := decodeResponsesErrorObject(envelope.Error, responsesErrorOriginError); ok {
		nested.EventType = eventType
		nested.ErrorFieldKind = payload.ErrorFieldKind
		payload = nested
	}
	var response struct {
		IncompleteDetails struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Error json.RawMessage `json:"error"`
	}
	if len(envelope.Response) != 0 {
		_ = json.Unmarshal(envelope.Response, &response)
	}
	if nested, ok := decodeResponsesErrorObject(response.Error, responsesErrorOriginResponseError); ok {
		nested.EventType = eventType
		nested.ErrorFieldKind = payload.ErrorFieldKind
		payload = nested
	}
	if eventType == "response.incomplete" {
		reason := strings.TrimSpace(response.IncompleteDetails.Reason)
		if reason != "" {
			payload = responsesErrorPayload{
				EventType: eventType, Type: eventType,
				Code:  &responsesErrorCode{kind: responsesErrorCodeString, text: reason},
				Param: "response.incomplete_details.reason", Message: "response incomplete: " + reason,
				Origin: responsesErrorOriginIncomplete, ErrorFieldKind: payload.ErrorFieldKind,
			}
		}
	}
	if payload.Origin == responsesErrorOriginTopLevel &&
		payload.ErrorFieldKind == responsesErrorFieldString {
		var flatError string
		if json.Unmarshal(envelope.Error, &flatError) == nil {
			flatError = strings.TrimSpace(flatError)
			payload.flatError = &flatError
		}
	}
	if payload.Code == nil && payload.Message == "" && payload.Type == "" &&
		payload.flatError == nil && payload.ErrorFieldKind != responsesErrorFieldMalformed {
		return responsesErrorPayload{}, false
	}
	return payload, true
}

func decodeResponsesErrorObject(raw json.RawMessage, origin responsesErrorOrigin) (responsesErrorPayload, bool) {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return responsesErrorPayload{}, false
	}
	var object struct {
		Type    string          `json:"type"`
		Code    json.RawMessage `json:"code"`
		Param   string          `json:"param"`
		Message string          `json:"message"`
	}
	if err := json.Unmarshal(raw, &object); err != nil {
		return responsesErrorPayload{}, false
	}
	payload := responsesErrorPayload{
		Type: strings.TrimSpace(object.Type), Code: decodeResponsesErrorCode(object.Code),
		Param: strings.TrimSpace(object.Param), Message: strings.TrimSpace(object.Message),
		Origin: origin,
	}
	if payload.Code == nil && payload.Message == "" && payload.Type == "" {
		return responsesErrorPayload{}, false
	}
	return payload, true
}

func decodeResponsesErrorCode(raw json.RawMessage) *responsesErrorCode {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	if raw[0] == '"' {
		var code string
		if json.Unmarshal(raw, &code) != nil {
			return nil
		}
		code = strings.TrimSpace(code)
		return &responsesErrorCode{kind: responsesErrorCodeString, text: code}
	}
	var number json.Number
	if json.Unmarshal(raw, &number) != nil {
		return nil
	}
	return &responsesErrorCode{kind: responsesErrorCodeNumber, text: number.String()}
}

func responsesErrorCodeFromString(value string) *responsesErrorCode {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &responsesErrorCode{kind: responsesErrorCodeString, text: value}
}

func responsesErrorField(raw json.RawMessage) responsesErrorFieldKind {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return responsesErrorFieldMissing
	}
	switch raw[0] {
	case 'n':
		return responsesErrorFieldNull
	case '{':
		return responsesErrorFieldObject
	case '"':
		return responsesErrorFieldString
	default:
		return responsesErrorFieldMalformed
	}
}

func responsesErrorCodeText(code *responsesErrorCode) string {
	if code == nil {
		return ""
	}
	return code.text
}

func responsesErrorCodeIsString(code *responsesErrorCode) bool {
	return code != nil && code.kind == responsesErrorCodeString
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

func isOpenAIResponsesPollableOverload(providerErr *ProviderAPIError, _ ProviderErrorSource) bool {
	return providerErr.Code == UnifiedErrorCodeUnknown && providerErr.ProviderCode == "server_is_overloaded"
}

func isOpenAIResponsesOverloadEnvelope(
	payload responsesErrorPayload,
	source ProviderErrorSource,
	eventKind string,
) bool {
	if source == ProviderErrorSourceHTTPResponse {
		return payload.Origin == responsesErrorOriginError &&
			payload.ErrorFieldKind == responsesErrorFieldObject
	}
	if source != ProviderErrorSourceStreamEvent {
		return false
	}
	switch payload.Origin {
	case responsesErrorOriginTopLevel:
		return payload.EventType == "error" && payload.ErrorFieldKind == responsesErrorFieldMissing
	case responsesErrorOriginError:
		return (payload.EventType == "error" || eventKind == "error") &&
			payload.ErrorFieldKind == responsesErrorFieldObject
	case responsesErrorOriginResponseError:
		return payload.EventType == "response.failed"
	default:
		return false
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
