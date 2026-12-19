package runtimeview

import (
	"core/shared/llmerrors"
	"core/shared/protoapi"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/textutil"
	"core/shared/transcriptmodel"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var providerRefusalReasons = map[llmerrors.ProviderRefusalReason]transcriptpb.ProviderRefusalReason{
	llmerrors.OpenCodeRateLimited:      transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_RATE_LIMITED,
	llmerrors.OpenCodeGoQuotaExhausted: transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_GO_QUOTA_EXHAUSTED,
	llmerrors.OpenCodeBillingRequired:  transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_BILLING_REQUIRED,
	llmerrors.OpenCodeCreditExceeded:   transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_CREDIT_LIMIT_EXCEEDED,
	llmerrors.OpenCodeAPIKeyMissing:    transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_API_KEY_MISSING,
	llmerrors.OpenCodeAPIKeyRejected:   transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_API_KEY_REJECTED,
	llmerrors.OpenCodeGoUnavailable:    transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_GO_SUBSCRIPTION_UNAVAILABLE,
	llmerrors.OpenCodeAccessDenied:     transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_ACCESS_DENIED,
}

var openCodeGoQuotaWindows = map[llmerrors.OpenCodeGoWindow]authpb.OpenCodeGoQuotaWindow{
	llmerrors.OpenCodeGoFiveHours: authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_FIVE_HOURS,
	llmerrors.OpenCodeGoWeek:      authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_WEEK,
	llmerrors.OpenCodeGoMonth:     authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_MONTH,
}

func providerRefusalToProto(refusal *llmerrors.ProviderRefusal) *transcriptpb.ProviderRefusalFacts {
	if refusal == nil {
		return nil
	}
	facts := &transcriptpb.ProviderRefusalFacts{
		ConnectionId:      string(refusal.ConnectionID),
		Reason:            providerRefusalReasons[refusal.Reason],
		ApiKeyEnvironment: protoapi.APIKeyEnvironmentToProto(refusal.APIKeyEnvironment),
	}
	if refusal.Window != nil {
		facts.Window = textutil.Value(openCodeGoQuotaWindows[*refusal.Window])
	}
	if refusal.RetryAfter != nil {
		facts.RetryAfter = durationpb.New(*refusal.RetryAfter)
	}
	if refusal.ResetAt != nil {
		facts.ResetAt = timestamppb.New(*refusal.ResetAt)
	}
	return facts
}

func connectionsUnavailableToProto(unavailable *transcript.ConnectionsUnavailableNotice) *transcriptpb.ConnectionsUnavailable {
	if unavailable == nil {
		return nil
	}
	facts := &transcriptpb.ConnectionsUnavailable{Diagnostics: unavailable.Diagnostics}
	for _, member := range unavailable.Members {
		projected := &transcriptpb.UnavailableConnection{Id: string(member.ID)}
		if member.AvailableAt != nil {
			projected.AvailableAt = timestamppb.New(*member.AvailableAt)
		}
		facts.Members = append(facts.Members, projected)
	}
	for _, refusal := range unavailable.ProviderRefusals {
		facts.ProviderRefusals = append(facts.ProviderRefusals, providerRefusalToProto(&refusal))
	}
	return facts
}
