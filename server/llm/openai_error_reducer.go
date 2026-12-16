package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"core/shared/config"
	"core/shared/llmerrors"
	"core/shared/textutil"

	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"
	"golang.org/x/net/http/httpguts"
)

type responsesErrorReducer struct {
	providerID      string
	decode          func([]byte) responsesErrorDecodeResult
	classify        func(*int, responsesErrorPayload, providerErrorSource) UnifiedErrorCode
	retryVeto       func(http.Header) bool
	httpDiagnostics responsesHTTPDiagnosticAuthority
}

type responsesHTTPDiagnosticAuthority uint8

const (
	responsesHTTPDiagnosticsSDK responsesHTTPDiagnosticAuthority = iota
	responsesHTTPDiagnosticsDecoded
)

type responsesErrorDecodeResult struct {
	Payload         responsesErrorPayload
	HTTPPayload     responsesErrorPayload
	Valid           bool
	EnvelopeDecoded bool
}

type providerErrorSource uint8

const (
	providerErrorSourceHTTP providerErrorSource = iota + 1
	providerErrorSourceStream
)

type opaqueProviderErrorReducer struct {
	providerID string
}

func newOpenAICompatibleErrorReducer(providerID string) ProviderErrorReducer {
	return responsesErrorReducer{
		providerID: strings.TrimSpace(providerID), decode: decodeResponsesErrorPayload,
		classify: classifyOpenAIUnifiedErrorCode,
	}
}

func newChatGPTErrorReducer(providerID string) ProviderErrorReducer {
	return responsesErrorReducer{
		providerID: providerID, decode: decodeResponsesErrorPayload,
		classify: func(status *int, payload responsesErrorPayload, source providerErrorSource) UnifiedErrorCode {
			category := classifyOpenAIUnifiedErrorCode(status, payload, source)
			if category == UnifiedErrorCodeUnknown && (payload.Code == "usage_limit_reached" || payload.Type == "usage_limit_reached") {
				return UnifiedErrorCodeUsageExhausted
			}
			return category
		},
	}
}

func newOpaqueProviderErrorReducer(providerID string) ProviderErrorReducer {
	return opaqueProviderErrorReducer{providerID: strings.TrimSpace(providerID)}
}

func (r responsesErrorReducer) Reduce(err error, rawResp *http.Response) (*ProviderAPIError, bool) {
	if reduced, ok := r.reduceFromStreamError(err, newResponsesStatus(rawResp)); ok {
		r.applyHTTPRetryAdvice(reduced, rawResp)
		return reduced, true
	}
	response := rawResp
	if response == nil {
		var sdkErr *openai.Error
		if errors.As(err, &sdkErr) {
			response = sdkErr.Response
		}
	}
	if reduced, ok := r.reduceFromHTTPResponse(err, response); ok {
		r.applyHTTPRetryAdvice(reduced, response)
		return reduced, true
	}
	if reduced, ok := r.reduceFromSDK(err); ok {
		r.applyHTTPRetryAdvice(reduced, response)
		return reduced, true
	}
	return nil, false
}

func (r responsesErrorReducer) reduceFromHTTPResponse(
	cause error,
	rawResp *http.Response,
) (*ProviderAPIError, bool) {
	if rawResp == nil || rawResp.StatusCode < http.StatusBadRequest {
		return nil, false
	}
	bodyAvailable := rawResp.Body != nil && rawResp.Body != http.NoBody
	if bodyAvailable {
		var readErr error
		body, readErr := io.ReadAll(rawResp.Body)
		rawResp.Body.Close()
		rawResp.Body = io.NopCloser(bytes.NewReader(body))
		raw := truncateError(body)
		if readErr != nil {
			return r.providerError(&rawResp.StatusCode, responsesErrorPayload{Message: raw}, raw, errors.Join(cause, readErr), providerErrorSourceHTTP), true
		}
		decoded := r.decode(body)
		payload, sdkPayloadAvailable := sdkHTTPErrorPayload(cause)
		switch {
		case r.httpDiagnostics == responsesHTTPDiagnosticsDecoded && decoded.Valid:
			payload = decoded.Payload
		case decoded.Valid && decoded.HTTPPayload.ExactCode == "server_is_overloaded":
			payload = decoded.HTTPPayload
		case sdkPayloadAvailable:
			payload = responsesHTTPPayloadWithEnvelopeFacts(payload, decoded)
		case responsesErrorPayloadHasDiagnostic(decoded.HTTPPayload):
			payload = decoded.HTTPPayload
			if !decoded.Valid {
				payload.ExactCode = ""
			}
		case decoded.Valid:
			payload = decoded.Payload
			payload.ExactCode = ""
		}
		return r.providerError(&rawResp.StatusCode, payload, raw, cause, providerErrorSourceHTTP), true
	}
	if reduced, ok := r.reduceFromSDK(cause); ok {
		return reduced, true
	}
	return &ProviderAPIError{
		ProviderID: r.providerID,
		StatusCode: textutil.Value(rawResp.StatusCode),
		Code:       r.classify(&rawResp.StatusCode, responsesErrorPayload{}, providerErrorSourceHTTP),
		Message:    http.StatusText(rawResp.StatusCode),
		Raw:        "<empty error body>",
		Err:        cause,
	}, true
}

func (r responsesErrorReducer) applyHTTPRetryAdvice(providerErr *ProviderAPIError, response *http.Response) {
	if providerErr == nil || providerErr.Code != UnifiedErrorCodeProviderOverload || response == nil {
		return
	}
	providerErr.RetryNotBefore = laterRetryMinimum(
		providerErr.RetryNotBefore,
		parseRetryAfterMinimum(r.providerID, retryAfterValuesFromHeader(response.Header), time.Now()),
	)
	if r.retryVeto != nil && response.StatusCode >= http.StatusBadRequest && r.retryVeto(response.Header) {
		providerErr.RetryVeto = true
	}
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
	reduced, ok := r.reducePayload(streamErr.Event.Data, err, status, providerErrorSourceStream, "")
	if !ok {
		raw := truncateError(streamErr.Event.Data)
		return r.providerError(status, responsesErrorPayload{Message: raw}, raw, err, providerErrorSourceStream), true
	}
	return reduced, true
}

func (r responsesErrorReducer) reducePayload(
	data []byte,
	cause error,
	status *int,
	source providerErrorSource,
	eventKind string,
) (*ProviderAPIError, bool) {
	decoded := r.decode(data)
	if !decoded.Valid {
		return nil, false
	}
	if decoded.Payload.EventType == "" {
		decoded.Payload.EventType = eventKind
		decoded.Payload.EventTypePresent = eventKind != ""
		decoded.Payload.EventTypeValid = eventKind != ""
	}
	return r.providerError(status, decoded.Payload, string(data), cause, source), true
}

func (r responsesErrorReducer) providerError(
	status *int,
	payload responsesErrorPayload,
	raw string,
	cause error,
	source providerErrorSource,
) *ProviderAPIError {
	providerErr := &ProviderAPIError{
		ProviderID: r.providerID, StatusCode: status, Code: r.classify(status, payload, source),
		ProviderCode: payload.Code, ProviderType: payload.Type, ProviderParam: payload.Param,
		Message: payload.Message, Raw: raw, Err: cause,
	}
	if providerErr.Code == UnifiedErrorCodeProviderOverload && source == providerErrorSourceStream &&
		r.providerID == string(config.ConnectionChatGPT) {
		providerErr.RetryNotBefore = codexRetryMinimum(payload.CodexRetryAdvice, payload.EventType, time.Now())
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
	payload, _ := sdkHTTPErrorPayload(err)
	return r.providerError(&sdkErr.StatusCode, payload, sdkErr.RawJSON(), err, providerErrorSourceHTTP), true
}

func sdkHTTPErrorPayload(err error) (responsesErrorPayload, bool) {
	var sdkErr *openai.Error
	if !errors.As(err, &sdkErr) {
		return responsesErrorPayload{}, false
	}
	payload := responsesErrorPayload{
		Origin: responsesErrorOriginError, Code: strings.TrimSpace(sdkErr.Code), ExactCode: sdkErr.Code,
		Type: strings.TrimSpace(sdkErr.Type), Param: strings.TrimSpace(sdkErr.Param),
		Message:          strings.TrimSpace(sdkErr.Message),
		ErrorTypePresent: sdkErr.Type != "", ErrorTypeValid: sdkErr.Type != "",
	}
	return payload, responsesErrorPayloadHasDiagnostic(payload)
}

func responsesHTTPPayloadWithEnvelopeFacts(
	payload responsesErrorPayload,
	decoded responsesErrorDecodeResult,
) responsesErrorPayload {
	if !decoded.EnvelopeDecoded {
		payload.ExactCode = ""
		return payload
	}
	payload.EventType = decoded.HTTPPayload.EventType
	payload.EventTypePresent = decoded.HTTPPayload.EventTypePresent
	payload.EventTypeValid = decoded.HTTPPayload.EventTypeValid
	payload.Origin = decoded.HTTPPayload.Origin
	payload.ErrorTypePresent = decoded.HTTPPayload.ErrorTypePresent
	payload.ErrorTypeValid = decoded.HTTPPayload.ErrorTypeValid
	if decoded.Valid {
		payload.ExactCode = decoded.HTTPPayload.ExactCode
	} else {
		payload.ExactCode = ""
	}
	return payload
}

func responsesErrorPayloadHasDiagnostic(payload responsesErrorPayload) bool {
	return payload.Code != "" || payload.Type != "" || payload.Param != "" || payload.Message != ""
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
	Origin               responsesErrorOrigin
	EventType            string
	EventTypePresent     bool
	EventTypeValid       bool
	ErrorTypePresent     bool
	ErrorTypeValid       bool
	Type                 string
	Code                 string
	ExactCode            string
	Param                string
	Message              string
	CodexRetryAdvice     codexRetryAdvice
	GrokOverloadEvidence bool
}

type responsesErrorEnvelope struct {
	Type     json.RawMessage `json:"type"`
	Code     json.RawMessage `json:"code"`
	Param    json.RawMessage `json:"param"`
	Message  json.RawMessage `json:"message"`
	Headers  json.RawMessage `json:"headers"`
	Error    json.RawMessage `json:"error"`
	Response json.RawMessage `json:"response"`
}

type responsesResponseEnvelope struct {
	Error             json.RawMessage `json:"error"`
	IncompleteDetails struct {
		Reason json.RawMessage `json:"reason"`
	} `json:"incomplete_details"`
}

type responsesErrorDetails struct {
	Type     json.RawMessage `json:"type"`
	Code     json.RawMessage `json:"code"`
	Param    json.RawMessage `json:"param"`
	Message  json.RawMessage `json:"message"`
	Headers  json.RawMessage `json:"headers"`
	Error    json.RawMessage `json:"error"`
	Response json.RawMessage `json:"response"`
}

type responsesDecodedDetails struct {
	TypePresent    bool
	TypeValid      bool
	Type           string
	ExactType      string
	Code           string
	ExactCode      string
	Param          string
	Message        string
	Headers        json.RawMessage
	NestedError    json.RawMessage
	NestedResponse json.RawMessage
}

type responsesErrorDecodingOptions struct {
	allowGrokCodes bool
	allowFlatError bool
}

type responsesDirectErrorFacts struct {
	EventType            string
	EventTypePresent     bool
	EventTypeValid       bool
	TopLevelCodeText     string
	ErrorDetails         responsesDecodedDetails
	ResponseErrorDetails responsesDecodedDetails
	FlatError            bool
	HTTPPayload          responsesErrorPayload
}

type responsesRetryHeaders struct {
	RetryAfter json.RawMessage `json:"Retry-After"`
}

type codexRetryAdvice struct {
	ErrorHeader         string
	EventHeader         string
	ResponseErrorHeader string
}

type responsesErrorOrigin uint8

const (
	responsesErrorOriginTopLevel responsesErrorOrigin = iota + 1
	responsesErrorOriginError
	responsesErrorOriginResponseError
	responsesErrorOriginIncompleteReason
)

func decodeResponsesErrorPayload(data []byte) responsesErrorDecodeResult {
	envelope, ok := decodeResponsesErrorEnvelope(data)
	if !ok {
		return responsesErrorDecodeResult{}
	}
	payload, facts, valid := projectResponsesErrorEnvelope(envelope, responsesErrorDecodingOptions{})
	return responsesErrorDecodeResult{
		Payload: payload, HTTPPayload: facts.HTTPPayload, Valid: valid, EnvelopeDecoded: true,
	}
}

func decodeResponsesErrorEnvelope(data []byte) (responsesErrorEnvelope, bool) {
	if len(bytes.TrimSpace(data)) == 0 {
		return responsesErrorEnvelope{}, false
	}
	var envelope responsesErrorEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return responsesErrorEnvelope{}, false
	}
	return envelope, true
}

func projectResponsesErrorEnvelope(
	envelope responsesErrorEnvelope,
	options responsesErrorDecodingOptions,
) (responsesErrorPayload, responsesDirectErrorFacts, bool) {
	eventType, eventTypePresent, eventTypeValid := decodeResponsesEventType(envelope.Type)
	code, codeValid := decodeResponsesCode(envelope.Code, options.allowGrokCodes)
	param, paramValid := decodeResponsesOptionalString(envelope.Param)
	message, messageValid := decodeResponsesOptionalString(envelope.Message)
	if !codeValid || !paramValid || !messageValid {
		return responsesErrorPayload{}, responsesDirectErrorFacts{}, false
	}
	incompleteReason, incompleteReasonValid := "", true
	payload := responsesErrorPayload{
		Origin:           responsesErrorOriginTopLevel,
		EventType:        eventType,
		EventTypePresent: eventTypePresent,
		EventTypeValid:   eventTypeValid,
		Type:             eventType,
		Code:             responsesDecodedCode(code, options),
		ExactCode:        code,
		Param:            strings.TrimSpace(param),
		Message:          strings.TrimSpace(message),
	}
	errorDetails, errorIsString, errorString, errorValid := decodeResponsesDetails(envelope.Error, options)
	if !errorValid {
		return responsesErrorPayload{}, responsesDirectErrorFacts{}, false
	}
	directFacts := responsesDirectErrorFacts{
		EventType: eventType, EventTypePresent: eventTypePresent, EventTypeValid: eventTypeValid,
		ErrorDetails: errorDetails, FlatError: errorIsString,
	}
	directFacts.TopLevelCodeText, _ = decodeResponsesString(envelope.Code)
	if errorIsString && errorString != "" {
		payload = responsesErrorPayload{
			Origin:           responsesErrorOriginTopLevel,
			EventType:        eventType,
			EventTypePresent: eventTypePresent,
			EventTypeValid:   eventTypeValid,
			Type:             eventType,
			Code:             responsesDecodedCode(code, options),
			ExactCode:        code,
			Param:            strings.TrimSpace(param),
			Message:          strings.TrimSpace(errorString),
		}
	} else if errorDetails.Code != "" || errorDetails.Message != "" || errorDetails.Type != "" {
		payload = responsesErrorPayload{
			Origin:           responsesErrorOriginError,
			EventType:        eventType,
			EventTypePresent: eventTypePresent,
			EventTypeValid:   eventTypeValid,
			ErrorTypePresent: errorDetails.TypePresent,
			ErrorTypeValid:   errorDetails.TypeValid,
			Type:             errorDetails.Type,
			Code:             responsesDecodedCode(errorDetails.Code, options),
			ExactCode:        errorDetails.ExactCode,
			Param:            strings.TrimSpace(errorDetails.Param),
			Message:          strings.TrimSpace(errorDetails.Message),
		}
	}
	directFacts.HTTPPayload = payload
	response, responseValid := decodeResponsesResponseEnvelope(envelope.Response)
	if !responseValid {
		return payload, directFacts, false
	}
	var responseErrorDetails responsesDecodedDetails
	var responseErrorPresent bool
	if response != nil {
		responseErrorDetails, _, _, errorValid = decodeResponsesDetails(response.Error, responsesErrorDecodingOptions{
			allowGrokCodes: options.allowGrokCodes,
		})
		if !errorValid {
			return payload, directFacts, false
		}
		directFacts.ResponseErrorDetails = responseErrorDetails
		responseErrorPresent = responseErrorDetails.Code != "" || responseErrorDetails.Message != "" || responseErrorDetails.Type != ""
	}
	if responseErrorPresent {
		payload = responsesErrorPayload{
			Origin:           responsesErrorOriginResponseError,
			EventType:        eventType,
			EventTypePresent: eventTypePresent,
			EventTypeValid:   eventTypeValid,
			ErrorTypePresent: responseErrorDetails.TypePresent,
			ErrorTypeValid:   responseErrorDetails.TypeValid,
			Type:             responseErrorDetails.Type,
			Code:             responsesDecodedCode(responseErrorDetails.Code, options),
			ExactCode:        responseErrorDetails.ExactCode,
			Param:            strings.TrimSpace(responseErrorDetails.Param),
			Message:          strings.TrimSpace(responseErrorDetails.Message),
		}
	}
	if response != nil && eventType == "response.incomplete" {
		incompleteReason, incompleteReasonValid = decodeResponsesOptionalString(response.IncompleteDetails.Reason)
		if !incompleteReasonValid {
			return responsesErrorPayload{}, responsesDirectErrorFacts{}, false
		}
	}
	if eventType == "response.incomplete" {
		reason := strings.TrimSpace(incompleteReason)
		if reason != "" {
			payload = responsesErrorPayload{
				Origin:           responsesErrorOriginIncompleteReason,
				EventType:        eventType,
				EventTypePresent: eventTypePresent,
				EventTypeValid:   eventTypeValid,
				Type:             eventType,
				Code:             reason,
				ExactCode:        reason,
				Param:            "response.incomplete_details.reason",
				Message:          "response incomplete: " + reason,
			}
		}
	}
	payload.CodexRetryAdvice = codexRetryAdvice{
		ErrorHeader:         codexRetryAfterValue(errorDetails.Headers),
		EventHeader:         codexRetryAfterValue(envelope.Headers),
		ResponseErrorHeader: codexRetryAfterValue(responseErrorDetails.Headers),
	}
	if payload.Code == "" && payload.Message == "" && payload.Type == "" {
		return payload, directFacts, false
	}
	return payload, directFacts, true
}

func decodeResponsesResponseEnvelope(raw json.RawMessage) (*responsesResponseEnvelope, bool) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, true
	}
	var envelope responsesResponseEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, false
	}
	return &envelope, true
}

func decodeResponsesDetails(raw json.RawMessage, options responsesErrorDecodingOptions) (responsesDecodedDetails, bool, string, bool) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return responsesDecodedDetails{}, false, "", true
	}
	if raw[0] == '"' {
		if !options.allowFlatError {
			return responsesDecodedDetails{}, false, "", false
		}
		var message string
		if err := json.Unmarshal(raw, &message); err != nil {
			return responsesDecodedDetails{}, false, "", false
		}
		return responsesDecodedDetails{}, true, message, true
	}
	var details responsesErrorDetails
	if err := json.Unmarshal(raw, &details); err != nil {
		return responsesDecodedDetails{}, false, "", false
	}
	typ, typePresent, typeValid := decodeResponsesErrorType(details.Type)
	exactType, _ := decodeResponsesString(details.Type)
	code, codeValid := decodeResponsesCode(details.Code, options.allowGrokCodes)
	param, paramValid := decodeResponsesOptionalString(details.Param)
	message, messageValid := decodeResponsesOptionalString(details.Message)
	if !codeValid || !paramValid || !messageValid {
		return responsesDecodedDetails{}, false, "", false
	}
	return responsesDecodedDetails{
		TypePresent: typePresent, TypeValid: typeValid, Type: typ, ExactType: exactType,
		Code: responsesDecodedCode(code, options), ExactCode: code, Param: strings.TrimSpace(param),
		Message: strings.TrimSpace(message), Headers: details.Headers,
		NestedError: details.Error, NestedResponse: details.Response,
	}, false, "", true
}

func decodeResponsesCode(raw json.RawMessage, allowNumeric bool) (string, bool) {
	if len(raw) == 0 {
		return "", true
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", true
	}
	var value string
	if err := json.Unmarshal(raw, &value); err == nil {
		return value, true
	}
	if allowNumeric {
		var number json.Number
		if err := json.Unmarshal(raw, &number); err == nil && number != "" {
			return "", true
		}
	}
	return "", false
}

func decodeResponsesOptionalString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", true
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

func responsesDecodedCode(code string, options responsesErrorDecodingOptions) string {
	if options.allowGrokCodes {
		return code
	}
	return strings.TrimSpace(code)
}

func decodeResponsesString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

func decodeResponsesEventType(raw json.RawMessage) (string, bool, bool) {
	if len(raw) == 0 {
		return "", false, true
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", true, false
	}
	trimmed := strings.TrimSpace(value)
	return trimmed, true, value != "" && value == trimmed
}

func decodeResponsesErrorType(raw json.RawMessage) (string, bool, bool) {
	if len(raw) == 0 {
		return "", false, true
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", true, false
	}
	value = strings.TrimSpace(value)
	return value, true, value != ""
}

func codexRetryAfterValue(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var headers responsesRetryHeaders
	if err := json.Unmarshal(raw, &headers); err != nil {
		return ""
	}
	return responseRetryHeaderValue(headers.RetryAfter)
}

func codexRetryMinimum(advice codexRetryAdvice, eventType string, now time.Time) *time.Time {
	switch eventType {
	case "error":
		errorMinimum, _ := parseStandardRetryAfter(advice.ErrorHeader, now)
		eventMinimum, _ := parseStandardRetryAfter(advice.EventHeader, now)
		return laterRetryMinimum(errorMinimum, eventMinimum)
	case "response.failed":
		retryAt, _ := parseStandardRetryAfter(advice.ResponseErrorHeader, now)
		return retryAt
	default:
		return nil
	}
}

func responseRetryHeaderValue(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value string
	if err := json.Unmarshal(raw, &value); err == nil {
		return value
	}
	var number json.Number
	if err := json.Unmarshal(raw, &number); err == nil {
		return number.String()
	}
	return ""
}

type retryAfterValues struct {
	RetryAfter   string
	RetryAfterMS string
}

func retryAfterValuesFromHeader(header http.Header) retryAfterValues {
	return retryAfterValues{
		RetryAfter:   header.Get("Retry-After"),
		RetryAfterMS: header.Get("Retry-After-Ms"),
	}
}

func parseRetryAfterMinimum(providerID string, values retryAfterValues, now time.Time) *time.Time {
	firstParty := providerID == string(ProviderOpenAI) || providerID == string(config.ConnectionChatGPT)
	retryAt, standardRetryAfter := parseStandardRetryAfter(values.RetryAfter, now)
	if firstParty {
		retryAt = laterRetryMinimum(retryAt, parseNumericRetryAfter(values.RetryAfterMS, time.Millisecond, now))
	}
	if firstParty && !standardRetryAfter {
		retryAt = laterRetryMinimum(retryAt, parseNumericRetryAfter(values.RetryAfter, time.Second, now))
	}
	return retryAt
}

func parseStandardRetryAfter(value string, now time.Time) (*time.Time, bool) {
	if !httpguts.ValidHeaderFieldValue(value) {
		return nil, false
	}
	value = strings.Trim(value, " \t")
	if value == "" {
		return nil, false
	}
	seconds, err := strconv.ParseUint(value, 10, 64)
	if err == nil {
		maxSeconds := uint64(math.MaxInt64 / int64(time.Second))
		if seconds > maxSeconds {
			return retryMinimumAfter(now, time.Duration(math.MaxInt64)), true
		}
		return retryMinimumAfter(now, time.Duration(seconds)*time.Second), true
	}
	var numberErr *strconv.NumError
	if errors.As(err, &numberErr) && errors.Is(numberErr.Err, strconv.ErrRange) {
		validDecimal := true
		for _, char := range value {
			if char < '0' || char > '9' {
				validDecimal = false
				break
			}
		}
		if validDecimal {
			return retryMinimumAfter(now, time.Duration(math.MaxInt64)), true
		}
	}
	if retryAt, parseErr := http.ParseTime(value); parseErr == nil {
		return &retryAt, true
	}
	return nil, false
}

func parseNumericRetryAfter(value string, unit time.Duration, now time.Time) *time.Time {
	number, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) || number < 0 {
		return nil
	}
	scaled := number * float64(unit)
	if math.IsInf(scaled, 0) || scaled >= float64(math.MaxInt64) {
		return retryMinimumAfter(now, time.Duration(math.MaxInt64))
	}
	return retryMinimumAfter(now, time.Duration(scaled))
}

func retryMinimumAfter(now time.Time, delay time.Duration) *time.Time {
	retryAt := now.Add(delay)
	return &retryAt
}

func laterRetryMinimum(first, second *time.Time) *time.Time {
	if first == nil {
		return second
	}
	if second == nil || !second.After(*first) {
		return first
	}
	return second
}

func classifyOpenAIUnifiedErrorCode(
	statusCode *int,
	payload responsesErrorPayload,
	source providerErrorSource,
) UnifiedErrorCode {
	if category := classifyResponsesErrorCode(statusCode, payload.Code); category != UnifiedErrorCodeUnknown {
		return category
	}
	for _, value := range []string{payload.Code, payload.Type} {
		switch value {
		case "insufficient_quota", "credit_balance_exhausted", "organization_spend_limit_exceeded",
			"project_spend_limit_exceeded", "organization_usage_limit_exceeded":
			return UnifiedErrorCodeUsageExhausted
		}
	}
	if payload.ExactCode != "server_is_overloaded" {
		return UnifiedErrorCodeUnknown
	}
	if payload.ErrorTypePresent && !payload.ErrorTypeValid {
		return UnifiedErrorCodeUnknown
	}
	switch source {
	case providerErrorSourceHTTP:
		validEventKind := !payload.EventTypePresent ||
			(payload.EventTypeValid && (payload.EventType == "error" || payload.EventType == "response.failed"))
		if statusCode != nil && *statusCode >= http.StatusBadRequest && validEventKind &&
			payload.Origin != responsesErrorOriginIncompleteReason {
			return UnifiedErrorCodeProviderOverload
		}
	case providerErrorSourceStream:
		if !payload.EventTypeValid {
			return UnifiedErrorCodeUnknown
		}
		switch payload.EventType {
		case "error":
			if payload.Origin == responsesErrorOriginTopLevel || payload.Origin == responsesErrorOriginError {
				return UnifiedErrorCodeProviderOverload
			}
		case "response.failed":
			if payload.Origin == responsesErrorOriginResponseError {
				return UnifiedErrorCodeProviderOverload
			}
		}
	}
	return UnifiedErrorCodeUnknown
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
