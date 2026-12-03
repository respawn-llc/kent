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
	decode                      func([]byte) (responsesErrorPayload, bool)
	classify                    func(*int, string, string) UnifiedErrorCode
	pollableOverload            func(*ProviderAPIError, ProviderErrorSource) bool
	eventRetryAfter             func(string, []byte) *time.Time
	honorRetryVeto              bool
	honorRetryAfterMilliseconds bool
}

type opaqueProviderErrorReducer struct {
	providerID string
}

func newOpenAICompatibleErrorReducer(providerID string) ProviderErrorReducer {
	return responsesErrorReducer{
		providerID: strings.TrimSpace(providerID),
		decode:     decodeResponsesErrorPayload, classify: classifyOpenAIUnifiedErrorCode,
		pollableOverload:            isOpenAIResponsesPollableOverload,
		honorRetryAfterMilliseconds: providerID == "openai",
	}
}

func newChatGPTErrorReducer(providerID string) ProviderErrorReducer {
	return responsesErrorReducer{
		providerID: providerID, decode: decodeResponsesErrorPayload,
		classify: func(status *int, code, typ string) UnifiedErrorCode {
			category := classifyOpenAIUnifiedErrorCode(status, code, typ)
			if category == UnifiedErrorCodeUnknown && (code == "usage_limit_reached" || typ == "usage_limit_reached") {
				return UnifiedErrorCodeUsageExhausted
			}
			return category
		},
		pollableOverload:            isOpenAIResponsesPollableOverload,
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
	if reduced, ok := r.reduceFromSDK(err); ok {
		return r.applyHTTPRetryMetadata(reduced, rawResp, ProviderErrorSourceHTTPResponse), true
	}
	if reduced, ok := r.reduceFromResponse(rawResp); ok {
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
		return r.providerError(status, responsesErrorPayload{Message: raw}, raw, err, ProviderErrorSourceStreamEvent), true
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
	payload, ok := r.decode(data)
	if !ok {
		return nil, false
	}
	providerErr := r.providerError(status, payload, string(data), cause, source)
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
) *ProviderAPIError {
	providerErr := &ProviderAPIError{
		ProviderID: r.providerID, StatusCode: status, Code: r.classify(status, payload.Code, payload.Type),
		ProviderCode: payload.Code, ProviderType: payload.Type, ProviderParam: payload.Param,
		Message: payload.Message, Raw: raw, Err: cause,
	}
	if r.IsPollableOverload(providerErr, source) {
		providerErr.Code = UnifiedErrorCodeProviderOverload
	}
	return providerErr
}

func (r responsesErrorReducer) reduceFromSDK(err error) (*ProviderAPIError, bool) {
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
		return reduced, true
	}
	return r.providerError(&sdkErr.StatusCode, responsesErrorPayload{
		Code: sdkErr.Code, Type: sdkErr.Type, Param: sdkErr.Param, Message: sdkErr.Message,
	}, sdkErr.RawJSON(), err, ProviderErrorSourceHTTPResponse), true
}

func (r responsesErrorReducer) reduceFromResponse(rawResp *http.Response) (*ProviderAPIError, bool) {
	if rawResp == nil || rawResp.StatusCode < 300 {
		return nil, false
	}
	if rawResp.Body == nil {
		message := http.StatusText(rawResp.StatusCode)
		return r.providerError(
			&rawResp.StatusCode,
			responsesErrorPayload{Message: message},
			"<empty error body>",
			nil,
			ProviderErrorSourceHTTPResponse,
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
			readErr,
			ProviderErrorSourceHTTPResponse,
		), true
	}
	if reduced, ok := r.reducePayload(
		body,
		nil,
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
		nil,
		ProviderErrorSourceHTTPResponse,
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

type responsesErrorPayload struct {
	Type    string
	Code    string
	Param   string
	Message string
}

func decodeResponsesErrorPayload(data []byte) (responsesErrorPayload, bool) {
	if len(bytes.TrimSpace(data)) == 0 || !json.Valid(data) {
		return responsesErrorPayload{}, false
	}
	var envelope struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Param   string `json:"param"`
		Message string `json:"message"`
		Error   struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Param   string `json:"param"`
			Message string `json:"message"`
		} `json:"error"`
		Response struct {
			IncompleteDetails struct {
				Reason string `json:"reason"`
			} `json:"incomplete_details"`
			Error struct {
				Type    string `json:"type"`
				Code    string `json:"code"`
				Param   string `json:"param"`
				Message string `json:"message"`
			} `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return responsesErrorPayload{}, false
	}
	eventType := strings.TrimSpace(envelope.Type)
	payload := responsesErrorPayload{
		Type:    eventType,
		Code:    strings.TrimSpace(envelope.Code),
		Param:   strings.TrimSpace(envelope.Param),
		Message: strings.TrimSpace(envelope.Message),
	}
	if strings.TrimSpace(envelope.Error.Code) != "" || strings.TrimSpace(envelope.Error.Message) != "" || strings.TrimSpace(envelope.Error.Type) != "" {
		payload = responsesErrorPayload{
			Type:    strings.TrimSpace(envelope.Error.Type),
			Code:    strings.TrimSpace(envelope.Error.Code),
			Param:   strings.TrimSpace(envelope.Error.Param),
			Message: strings.TrimSpace(envelope.Error.Message),
		}
	}
	if strings.TrimSpace(envelope.Response.Error.Code) != "" || strings.TrimSpace(envelope.Response.Error.Message) != "" || strings.TrimSpace(envelope.Response.Error.Type) != "" {
		payload = responsesErrorPayload{
			Type:    strings.TrimSpace(envelope.Response.Error.Type),
			Code:    strings.TrimSpace(envelope.Response.Error.Code),
			Param:   strings.TrimSpace(envelope.Response.Error.Param),
			Message: strings.TrimSpace(envelope.Response.Error.Message),
		}
	}
	if eventType == "response.incomplete" {
		reason := strings.TrimSpace(envelope.Response.IncompleteDetails.Reason)
		if reason != "" {
			payload = responsesErrorPayload{
				Type:    eventType,
				Code:    reason,
				Param:   "response.incomplete_details.reason",
				Message: "response incomplete: " + reason,
			}
		}
	}
	if payload.Code == "" && payload.Message == "" && payload.Type == "" {
		return responsesErrorPayload{}, false
	}
	return payload, true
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
