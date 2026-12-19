package llm

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"core/shared/config"
	"core/shared/llmerrors"
	"core/shared/textutil"
)

type openCodeErrorReducer struct {
	responsesErrorReducer
}

func newOpenCodeErrorReducer(providerID string) ProviderErrorReducer {
	return openCodeErrorReducer{responsesErrorReducer{
		providerID: providerID,
		decode:     decodeResponsesErrorPayload,
		classify: func(status *int, code, _ string) UnifiedErrorCode {
			return classifyResponsesErrorCode(status, code)
		},
	}}
}

type openCodeErrorEnvelope struct {
	Error    json.RawMessage `json:"error"`
	Metadata json.RawMessage `json:"metadata"`
}

type openCodeErrorData struct {
	Error struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	Metadata struct {
		LimitName string `json:"limitName"`
		ResetsAt  string `json:"resetsAt"`
		Reason    string `json:"reason"`
		Workspace string `json:"workspace"`
	}
}

func (r openCodeErrorReducer) Reduce(err error, response *http.Response) (*ProviderAPIError, bool) {
	if response == nil || response.StatusCode < 400 {
		var existing *ProviderAPIError
		if errors.As(err, &existing) {
			return existing, true
		}
		return r.reduceFromStreamError(err, newResponsesStatus(response))
	}
	var data openCodeErrorData
	if response.Body != nil {
		defer response.Body.Close()
		var envelope openCodeErrorEnvelope
		if json.NewDecoder(io.LimitReader(response.Body, 64*1024)).Decode(&envelope) == nil {
			// The envelope has valid JSON. Type errors in optional fields leave
			// those fields absent without masking a valid nested error type.
			_ = json.Unmarshal(envelope.Error, &data.Error)
			_ = json.Unmarshal(envelope.Metadata, &data.Metadata)
		}
	}
	status := response.StatusCode
	typ := data.Error.Type
	goRoute := r.providerID == string(config.ConnectionOpenCodeGo)
	result := &ProviderAPIError{
		ProviderID: r.providerID, StatusCode: &status,
		Code:         classifyResponsesErrorCode(&status, data.Error.Code),
		ProviderType: typ, ProviderCode: data.Error.Code, Message: data.Error.Message,
	}
	var refusal *llmerrors.ProviderRefusal
	switch status {
	case http.StatusUnauthorized:
		refusal = &llmerrors.ProviderRefusal{Reason: llmerrors.OpenCodeAPIKeyRejected}
	case http.StatusForbidden:
		refusal = &llmerrors.ProviderRefusal{Reason: llmerrors.OpenCodeAccessDenied}
		if typ == "authentication_error" || typ == "AuthError" {
			refusal.Reason, result.Code = llmerrors.OpenCodeAPIKeyRejected, UnifiedErrorCodeAuthentication
		} else if goRoute && (typ == "EntitlementError" || (typ == "permission_error" && data.Metadata.Workspace != "" && openCodeSubscriptionStanding(data.Metadata.Reason))) {
			refusal.Reason, result.Code = llmerrors.OpenCodeGoUnavailable, llmerrors.UnifiedErrorCodeEntitlement
		}
	case http.StatusPaymentRequired:
		refusal = &llmerrors.ProviderRefusal{Reason: llmerrors.OpenCodeBillingRequired}
		if typ == "CreditLimitExceeded" {
			refusal.Reason, result.Code = llmerrors.OpenCodeCreditExceeded, UnifiedErrorCodeUsageExhausted
		}
	case http.StatusTooManyRequests:
		refusal = &llmerrors.ProviderRefusal{
			Reason: llmerrors.OpenCodeRateLimited, RetryAfter: openCodeRetryAfter(response.Header, time.Now()),
		}
		if goRoute && typ == "GoUsageLimitError" {
			refusal.Reason, result.Code = llmerrors.OpenCodeGoQuotaExhausted, UnifiedErrorCodeUsageExhausted
		}
		if goRoute {
			refusal.Window = openCodeQuotaWindow(data.Metadata.LimitName)
			if at, err := time.Parse(time.RFC3339, data.Metadata.ResetsAt); err == nil && !at.IsZero() {
				refusal.ResetAt = &at
			}
		}
	}
	result.Refusal = refusal
	if result.Message == "" {
		result.Message = http.StatusText(status)
	}
	return result, true
}

func openCodeSubscriptionStanding(reason string) bool {
	switch reason {
	case "none", "upcoming", "lapsed", "paused", "ended":
		return true
	default:
		return false
	}
}

func openCodeQuotaWindow(name string) *llmerrors.OpenCodeGoWindow {
	switch name {
	case "5 hour":
		return textutil.Value(llmerrors.OpenCodeGoFiveHours)
	case "weekly", "week":
		return textutil.Value(llmerrors.OpenCodeGoWeek)
	case "monthly", "month":
		return textutil.Value(llmerrors.OpenCodeGoMonth)
	default:
		return nil
	}
}

func openCodeRetryAfter(headers http.Header, now time.Time) *time.Duration {
	header := headers.Get("Retry-After")
	if seconds, err := strconv.ParseUint(header, 10, 64); err == nil && seconds <= uint64(math.MaxInt64/int64(time.Second)) {
		return textutil.Value(time.Duration(seconds) * time.Second)
	}
	if at, err := http.ParseTime(header); err == nil {
		return textutil.Value(max(at.Sub(now), 0))
	}
	return nil
}

func openCodeErrorCredential(providerID, authHeader string) *string {
	if !config.ConnectionProtocol(providerID).IsOpenCode() {
		return nil
	}
	scheme, secret, ok := strings.Cut(authHeader, " ")
	if !ok || scheme != "Bearer" || secret == "" {
		return nil
	}
	return &secret
}

func sanitizeOpenCodeProviderError(err *ProviderAPIError, credential string) {
	err.Message = sanitizeOpenCodeDiagnostic(err.Message, credential, 500)
	err.ProviderCode = sanitizeOpenCodeDiagnostic(err.ProviderCode, credential, 100)
	err.ProviderType = sanitizeOpenCodeDiagnostic(err.ProviderType, credential, 100)
	err.ProviderParam = ""
	err.ProviderRequestID = nil
	err.AuthorizationDiagnostic = nil
	err.Raw = ""
	err.Err = nil
}

func sanitizeOpenCodeDiagnostic(value, credential string, length int) string {
	value = strings.ReplaceAll(value, credential, "[redacted]")
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
	runes := []rune(strings.TrimSpace(value))
	return string(runes[:min(len(runes), length)])
}
