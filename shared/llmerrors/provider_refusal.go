package llmerrors

import (
	"errors"
	"time"

	"core/shared/config"
)

type ProviderRefusalReason string

const (
	OpenCodeRateLimited      ProviderRefusalReason = "opencode_rate_limited"
	OpenCodeGoQuotaExhausted ProviderRefusalReason = "opencode_go_quota_exhausted"
	OpenCodeBillingRequired  ProviderRefusalReason = "opencode_billing_required"
	OpenCodeCreditExceeded   ProviderRefusalReason = "opencode_credit_limit_exceeded"
	OpenCodeAPIKeyMissing    ProviderRefusalReason = "opencode_api_key_missing"
	OpenCodeAPIKeyRejected   ProviderRefusalReason = "opencode_api_key_rejected"
	OpenCodeGoUnavailable    ProviderRefusalReason = "opencode_go_subscription_unavailable"
	OpenCodeAccessDenied     ProviderRefusalReason = "opencode_access_denied"
)

type OpenCodeGoWindow string

const (
	OpenCodeGoFiveHours OpenCodeGoWindow = "five_hours"
	OpenCodeGoWeek      OpenCodeGoWindow = "week"
	OpenCodeGoMonth     OpenCodeGoWindow = "month"
)

type ProviderRefusal struct {
	ConnectionID      config.ConnectionID   `json:"connection_id"`
	Reason            ProviderRefusalReason `json:"reason"`
	Window            *OpenCodeGoWindow     `json:"window,omitempty"`
	RetryAfter        *time.Duration        `json:"retry_after,omitempty"`
	ResetAt           *time.Time            `json:"reset_at,omitempty"`
	APIKeyEnvironment *APIKeyEnvironment    `json:"api_key_environment,omitempty"`
}

func ProviderRefusalFromError(err error) *ProviderRefusal {
	var missing *MissingAPIKeyError
	if errors.As(err, &missing) && missing.Protocol.IsOpenCode() {
		return &ProviderRefusal{
			ConnectionID: missing.ConnectionID, Reason: OpenCodeAPIKeyMissing,
			APIKeyEnvironment: &missing.Environment,
		}
	}
	var provider *ProviderAPIError
	if errors.As(err, &provider) {
		return provider.Refusal
	}
	return nil
}

func (r ProviderRefusal) Valid() bool {
	if _, err := config.ParseConnectionID(string(r.ConnectionID)); err != nil {
		return false
	}
	switch r.Reason {
	case OpenCodeRateLimited, OpenCodeGoQuotaExhausted, OpenCodeBillingRequired, OpenCodeCreditExceeded,
		OpenCodeAPIKeyMissing, OpenCodeAPIKeyRejected, OpenCodeGoUnavailable, OpenCodeAccessDenied:
	default:
		return false
	}
	if r.APIKeyEnvironment != nil && (r.Reason != OpenCodeAPIKeyMissing && r.Reason != OpenCodeAPIKeyRejected) {
		return false
	}
	if r.Window != nil {
		switch *r.Window {
		case OpenCodeGoFiveHours, OpenCodeGoWeek, OpenCodeGoMonth:
		default:
			return false
		}
	}
	return (r.RetryAfter == nil || *r.RetryAfter >= 0) && (r.ResetAt == nil || !r.ResetAt.IsZero())
}
