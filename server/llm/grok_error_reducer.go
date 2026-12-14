package llm

import (
	"encoding/json"
	"net/http"
	"strings"

	"core/shared/config"
	"core/shared/llmerrors"
)

func newGrokErrorReducer(providerID string) ProviderErrorReducer {
	var retryVeto func(http.Header) bool
	if providerID == string(config.ConnectionGrokCLIProxy) {
		retryVeto = func(headers http.Header) bool {
			return headers.Get("x-should-retry") == "false"
		}
	}
	return responsesErrorReducer{
		providerID: providerID, decode: decodeGrokErrorPayload,
		retryVeto: retryVeto,
		classify: func(status *int, payload responsesErrorPayload, source providerErrorSource) UnifiedErrorCode {
			category := classifyGrokError(status, payload.Code, payload.Type)
			if category == UnifiedErrorCodeUnknown && source == providerErrorSourceHTTP &&
				status != nil && *status == grokOverloadedStatus {
				return UnifiedErrorCodeProviderOverload
			}
			if category == UnifiedErrorCodeUnknown && source == providerErrorSourceStream &&
				providerID == string(config.ConnectionGrokCLIProxy) && payload.GrokOverloadEvidence {
				return UnifiedErrorCodeProviderOverload
			}
			if category == UnifiedErrorCodeUnknown && status != nil && *status == 402 {
				if providerID == string(config.ConnectionGrokCLIProxy) {
					return UnifiedErrorCodeUsageExhausted
				}
				return llmerrors.UnifiedErrorCodeEntitlement
			}
			return category
		},
	}
}

const grokOverloadedStatus = 529

func decodeGrokErrorPayload(data []byte) (responsesErrorPayload, bool) {
	envelope, ok := decodeGrokErrorEnvelope(data)
	if !ok || !envelope.Valid {
		return responsesErrorPayload{}, false
	}
	payload, ok := grokDiagnosticPayload(envelope)
	if !ok {
		return responsesErrorPayload{}, false
	}
	payload.GrokOverloadEvidence = grokDirectOverloadEvidence(envelope)
	return payload, true
}

type grokErrorEnvelope struct {
	Type              json.RawMessage `json:"type"`
	Code              json.RawMessage `json:"code"`
	Param             json.RawMessage `json:"param"`
	Message           json.RawMessage `json:"message"`
	Error             json.RawMessage `json:"error"`
	Response          json.RawMessage `json:"response"`
	IncompleteDetails struct {
		Reason json.RawMessage `json:"reason"`
	} `json:"incomplete_details"`
}

type grokDecodedEnvelope struct {
	EventType        string
	EventTypePresent bool
	EventTypeValid   bool
	Code             string
	CodeValid        bool
	CodeIsString     bool
	Param            string
	Message          string
	ErrorString      *string
	ErrorObject      *grokDecodedEnvelope
	Response         *grokDecodedEnvelope
	IncompleteReason string
	Valid            bool
}

func decodeGrokErrorEnvelope(data []byte) (grokDecodedEnvelope, bool) {
	var envelope grokErrorEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return grokDecodedEnvelope{}, false
	}
	decoded, valid := decodeGrokErrorEnvelopeValue(envelope)
	return decoded, valid
}

func decodeGrokErrorEnvelopeValue(envelope grokErrorEnvelope) (grokDecodedEnvelope, bool) {
	eventType, eventTypePresent, eventTypeValid := grokJSONString(envelope.Type, false)
	code, _, codeIsString, codeValid := grokJSONCode(envelope.Code)
	param, _, paramValid := grokJSONString(envelope.Param, true)
	message, _, messageValid := grokJSONString(envelope.Message, true)
	incompleteReason, _, incompleteReasonValid := grokJSONString(envelope.IncompleteDetails.Reason, true)
	decoded := grokDecodedEnvelope{
		EventType: eventType, EventTypePresent: eventTypePresent, EventTypeValid: eventTypeValid,
		Code: code, CodeIsString: codeIsString, CodeValid: codeValid,
		Param: param, Message: message,
		IncompleteReason: incompleteReason,
		Valid:            codeValid && paramValid && messageValid && incompleteReasonValid,
	}
	if len(envelope.Error) != 0 {
		var message *string
		if err := json.Unmarshal(envelope.Error, &message); err == nil {
			decoded.ErrorString = message
		} else {
			var nestedEnvelope grokErrorEnvelope
			if err := json.Unmarshal(envelope.Error, &nestedEnvelope); err != nil {
				decoded.Valid = false
			} else {
				nested, valid := decodeGrokErrorEnvelopeValue(nestedEnvelope)
				decoded.ErrorObject = &nested
				decoded.Valid = decoded.Valid && valid && nested.Valid
			}
		}
	}
	if len(envelope.Response) != 0 {
		var nestedEnvelope *grokErrorEnvelope
		if err := json.Unmarshal(envelope.Response, &nestedEnvelope); err != nil {
			decoded.Valid = false
		} else if nestedEnvelope != nil {
			nested, valid := decodeGrokErrorEnvelopeValue(*nestedEnvelope)
			decoded.Response = &nested
			decoded.Valid = decoded.Valid && valid && nested.Valid
		} else {
			decoded.Valid = false
		}
	}
	return decoded, decoded.Valid
}

func grokJSONString(raw json.RawMessage, allowNull bool) (string, bool, bool) {
	if len(raw) == 0 {
		return "", false, true
	}
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", true, false
	}
	if value == nil {
		return "", true, allowNull
	}
	return *value, true, true
}

func grokJSONCode(raw json.RawMessage) (string, bool, bool, bool) {
	if len(raw) == 0 {
		return "", false, false, true
	}
	var value *string
	if err := json.Unmarshal(raw, &value); err == nil {
		if value == nil {
			return "", true, false, false
		}
		return *value, true, true, true
	}
	var number json.Number
	if err := json.Unmarshal(raw, &number); err == nil && number != "" {
		return "", true, false, true
	}
	return "", true, false, false
}

func grokDiagnosticPayload(envelope grokDecodedEnvelope) (responsesErrorPayload, bool) {
	eventType := strings.TrimSpace(envelope.EventType)
	incompleteReason := envelope.IncompleteReason
	if incompleteReason == "" && envelope.Response != nil {
		incompleteReason = envelope.Response.IncompleteReason
	}
	if eventType == "response.incomplete" && incompleteReason != "" {
		return grokWKEPayload(responsesErrorPayload{
			Origin: responsesErrorOriginIncompleteReason, EventType: eventType,
			EventTypePresent: envelope.EventTypePresent, EventTypeValid: envelope.EventTypeValid,
			Type: eventType, Code: incompleteReason,
			Param:   "response.incomplete_details.reason",
			Message: "response incomplete: " + incompleteReason,
		}), true
	}
	if envelope.Response != nil {
		if payload, ok := grokDiagnosticPayload(*envelope.Response); ok && grokHasDiagnostic(payload) {
			payload.Origin = responsesErrorOriginResponseError
			return payload, true
		}
	}
	if envelope.ErrorObject != nil {
		if payload, ok := grokDiagnosticPayload(*envelope.ErrorObject); ok {
			payload.Origin = responsesErrorOriginError
			return payload, true
		}
	}
	if envelope.ErrorString != nil {
		return grokWKEPayload(responsesErrorPayload{
			Origin: responsesErrorOriginTopLevel, EventType: eventType,
			EventTypePresent: envelope.EventTypePresent, EventTypeValid: envelope.EventTypeValid,
			Type: eventType, Code: envelope.Code, Param: strings.TrimSpace(envelope.Param),
			Message: *envelope.ErrorString,
		}), true
	}
	if envelope.Code != "" || envelope.Message != "" || eventType != "" {
		return grokWKEPayload(responsesErrorPayload{
			Origin: responsesErrorOriginTopLevel, EventType: eventType,
			EventTypePresent: envelope.EventTypePresent, EventTypeValid: envelope.EventTypeValid,
			Type: eventType, Code: envelope.Code, Param: strings.TrimSpace(envelope.Param),
			Message: strings.TrimSpace(envelope.Message),
		}), true
	}
	return responsesErrorPayload{}, false
}

func grokHasDiagnostic(payload responsesErrorPayload) bool {
	return payload.Code != "" || payload.Type != "" || payload.Param != "" || payload.Message != ""
}

func grokDirectOverloadEvidence(envelope grokDecodedEnvelope) bool {
	if !envelope.Valid || (envelope.EventTypePresent &&
		(!envelope.EventTypeValid || envelope.EventType != "error")) {
		return false
	}
	if envelope.ErrorObject != nil {
		errorType := envelope.ErrorObject.EventType
		return envelope.ErrorObject.EventTypeValid && envelope.ErrorObject.EventTypePresent &&
			(errorType == "overloaded_error" || errorType == "service_unavailable_error")
	}
	return envelope.ErrorString != nil && envelope.CodeValid && envelope.CodeIsString &&
		(envelope.Code == "overloaded_error" || envelope.Code == "service_unavailable_error")
}

func grokWKEPayload(payload responsesErrorPayload) responsesErrorPayload {
	var numeric json.Number
	if json.Unmarshal([]byte(payload.Code), &numeric) == nil {
		payload.Code = ""
	}
	if payload.Code != "" {
		return payload
	}
	_, rest, present := strings.Cut(payload.Message, "[WKE=")
	if !present {
		return payload
	}
	tag, _, closed := strings.Cut(rest, "]")
	if closed && tag == "personal-team-blocked:spending-limit" {
		payload.Code = tag
	}
	return payload
}

func classifyGrokError(status *int, code, providerType string) UnifiedErrorCode {
	switch {
	case status != nil && *status == 426:
		return llmerrors.UnifiedErrorCodeProtocolVersion
	case (status != nil && *status == 401) || code == "invalid_token" || code == "token_expired":
		return UnifiedErrorCodeAuthentication
	case code == "personal-team-blocked:spending-limit":
		return UnifiedErrorCodeUsageExhausted
	default:
		return classifyResponsesErrorCode(status, code)
	}
}
