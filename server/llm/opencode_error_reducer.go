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
	"unicode"
	"unicode/utf8"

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

type openCodeErrorObject map[string]json.RawMessage

// Match JSON names exactly and reject repeated keys in objects that supply
// refusal facts. The enclosing json.Unmarshal validates the entire document.
func (o *openCodeErrorObject) UnmarshalJSON(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if token == nil {
		*o = nil
		return nil
	}
	if token != json.Delim('{') {
		return errors.New("expected an OpenCode error object")
	}
	fields := make(openCodeErrorObject)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok {
			return errors.New("expected an OpenCode error object key")
		}
		if _, repeated := fields[key]; repeated {
			return errors.New("duplicate OpenCode error object key")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return err
		}
		fields[key] = value
	}
	*o = fields
	return nil
}

func (o openCodeErrorObject) text(key string) string {
	var value string
	if raw, present := o[key]; present {
		_ = json.Unmarshal(raw, &value)
	}
	return value
}

func readOpenCodeError(body io.Reader) (failure, metadata openCodeErrorObject) {
	const maxBodyBytes = 64 * 1024
	raw, err := io.ReadAll(io.LimitReader(body, maxBodyBytes+1))
	if err != nil || len(raw) > maxBodyBytes || !utf8.Valid(raw) {
		return nil, nil
	}
	var envelope openCodeErrorObject
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, nil
	}
	if field, ok := envelope["error"]; ok && json.Unmarshal(field, &failure) != nil {
		return nil, nil
	}
	if field, ok := envelope["metadata"]; ok && json.Unmarshal(field, &metadata) != nil {
		return nil, nil
	}
	return failure, metadata
}

func (r openCodeErrorReducer) Reduce(err error, response *http.Response) (*ProviderAPIError, bool) {
	if response == nil || response.StatusCode < 400 {
		var existing *ProviderAPIError
		if errors.As(err, &existing) {
			return existing, true
		}
		return r.reduceFromStreamError(err, newResponsesStatus(response))
	}
	var failure, metadata openCodeErrorObject
	if response.Body != nil {
		defer response.Body.Close()
		failure, metadata = readOpenCodeError(response.Body)
	}
	status := response.StatusCode
	typ, code := failure.text("type"), failure.text("code")
	goRoute := r.providerID == string(config.ConnectionOpenCodeGo)
	result := &ProviderAPIError{
		ProviderID: r.providerID, StatusCode: &status,
		Code:         classifyResponsesErrorCode(&status, code),
		ProviderType: typ, ProviderCode: code, Message: failure.text("message"),
	}
	var refusal *llmerrors.ProviderRefusal
	switch status {
	case http.StatusUnauthorized:
		refusal = &llmerrors.ProviderRefusal{Reason: llmerrors.OpenCodeAPIKeyRejected}
	case http.StatusForbidden:
		refusal = &llmerrors.ProviderRefusal{Reason: llmerrors.OpenCodeAccessDenied}
		if typ == "authentication_error" || typ == "AuthError" {
			refusal.Reason, result.Code = llmerrors.OpenCodeAPIKeyRejected, UnifiedErrorCodeAuthentication
		} else if goRoute && (typ == "EntitlementError" || (typ == "permission_error" && metadata.text("workspace") != "" && openCodeSubscriptionStanding(metadata.text("reason")))) {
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
			refusal.Window = openCodeQuotaWindow(metadata.text("limitName"))
			if at, err := time.Parse(time.RFC3339, metadata.text("resetsAt")); err == nil && !at.IsZero() {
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
		if date, err := http.ParseTime(headers.Get("Date")); err == nil {
			now = date
		}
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
