package authservice

import (
	"context"
	"errors"
	"net/http"
	"time"

	"core/server/llm"
	"core/shared/config"
	"core/shared/llmerrors"
	"core/shared/protoapi"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	"core/shared/textutil"

	"google.golang.org/protobuf/types/known/timestamppb"
)

const openCodeGoUsageURL = "https://opencode.ai/inference/go/v1/usage"

type openCodeGoUsagePayload struct {
	Usage struct {
		Rolling openCodeGoUsageWindow `json:"rolling"`
		Weekly  openCodeGoUsageWindow `json:"weekly"`
		Monthly openCodeGoUsageWindow `json:"monthly"`
	} `json:"usage"`
}

type openCodeGoUsageWindow struct {
	Status   string    `json:"status"`
	Percent  *uint32   `json:"percent"`
	ResetsAt time.Time `json:"resetsAt"`
}

func openCodeGoSubscriptionStatus(ctx context.Context, snapshot connectionSnapshot) *authpb.SubscriptionFacts {
	facts := &authpb.SubscriptionFacts{
		Applicable:  true,
		QuotaSource: textutil.Value(authpb.SubscriptionQuotaSource_SUBSCRIPTION_QUOTA_SOURCE_OPENCODE_GO),
	}
	if snapshot.apiKey == nil {
		var missing *llmerrors.MissingAPIKeyError
		if errors.As(snapshot.failure, &missing) {
			facts.OpencodeGoFailure = &authpb.OpenCodeGoUsageFailure{
				Reason:            authpb.OpenCodeGoUsageFailureReason_OPEN_CODE_GO_USAGE_FAILURE_REASON_API_KEY_MISSING,
				ApiKeyEnvironment: protoapi.APIKeyEnvironmentToProto(&missing.Environment),
			}
		} else {
			facts.OpencodeGoFailure = openCodeGoUsageFailure(snapshot.failure)
		}
		return facts
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, openCodeGoUsageURL, nil)
	if err != nil {
		facts.OpencodeGoFailure = openCodeGoUsageFailure(err)
		return facts
	}
	request.Header.Set("Authorization", "Bearer "+*snapshot.apiKey)
	request.Header.Set("User-Agent", llm.ProviderUserAgent(snapshot.settings.ProviderIdentifier))
	request.Header.Set("Accept", "application/json")
	payload, err := fetchStatusPayload[openCodeGoUsagePayload](request, string(config.ConnectionOpenCodeGo))
	if err != nil {
		facts.OpencodeGoFailure = openCodeGoUsageFailure(err)
		return facts
	}
	for _, entry := range [...]struct {
		kind authpb.OpenCodeGoQuotaWindow
		data openCodeGoUsageWindow
	}{
		{authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_FIVE_HOURS, payload.Usage.Rolling},
		{authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_WEEK, payload.Usage.Weekly},
		{authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_MONTH, payload.Usage.Monthly},
	} {
		reset := timestamppb.New(entry.data.ResetsAt)
		if (entry.data.Status != "ok" && entry.data.Status != "rate-limited") ||
			entry.data.Percent == nil || *entry.data.Percent > 100 ||
			entry.data.ResetsAt.IsZero() || !reset.IsValid() {
			facts.OpencodeGoWindows = nil
			facts.OpencodeGoFailure = openCodeGoUsageFailure(nil)
			return facts
		}
		facts.OpencodeGoWindows = append(facts.OpencodeGoWindows, &authpb.OpenCodeGoQuotaWindowFacts{
			Window: entry.kind, UsedPercent: entry.data.Percent, ResetAt: reset,
		})
	}
	return facts
}

func openCodeGoUsageFailure(err error) *authpb.OpenCodeGoUsageFailure {
	reason := authpb.OpenCodeGoUsageFailureReason_OPEN_CODE_GO_USAGE_FAILURE_REASON_TEMPORARILY_UNAVAILABLE
	var response *statusHTTPError
	if errors.As(err, &response) {
		switch response.statusCode {
		case http.StatusUnauthorized:
			reason = authpb.OpenCodeGoUsageFailureReason_OPEN_CODE_GO_USAGE_FAILURE_REASON_API_KEY_REJECTED
		case http.StatusForbidden:
			reason = authpb.OpenCodeGoUsageFailureReason_OPEN_CODE_GO_USAGE_FAILURE_REASON_SUBSCRIPTION_UNAVAILABLE
		}
	}
	return &authpb.OpenCodeGoUsageFailure{Reason: reason}
}
