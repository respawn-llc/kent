package transcriptrender

import (
	"fmt"
	"strings"
	"time"

	"core/shared/llmerrors"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
)

const OpenCodeReplaceKeyAction = "OpenCode rejected the API key. Replace it on the server and restart the server."
const OpenCodeCheckSubscriptionAction = "This key does not have access to OpenCode Go. Check the subscription in OpenCode Console."

func OpenCodeGoWindowLabel(window authpb.OpenCodeGoQuotaWindow) string {
	switch window {
	case authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_FIVE_HOURS:
		return "5 hours"
	case authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_WEEK:
		return "Week"
	case authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_MONTH:
		return "Month"
	default:
		return ""
	}
}

func SetAPIKeyEnvironmentAction(environment *authpb.APIKeyEnvironment) string {
	if environment == nil {
		return "Set the configured API key on the server and restart the server."
	}
	if environment.EnvFile == nil {
		return fmt.Sprintf("Set %s in the server launch environment and restart the server.", environment.EnvironmentVariable)
	}
	return fmt.Sprintf("Set %s in %s or the server launch environment and restart the server.", environment.EnvironmentVariable, *environment.EnvFile)
}

func ProviderRefusalText(refusal *transcriptpb.ProviderRefusalFacts) string {
	if refusal == nil {
		return ""
	}
	var diagnosis string
	switch refusal.Reason {
	case transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_GO_QUOTA_EXHAUSTED,
		transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_RATE_LIMITED:
		exhausted := refusal.Reason == transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_GO_QUOTA_EXHAUSTED
		diagnosis = "OpenCode rate-limited the request"
		if exhausted {
			diagnosis = "OpenCode Go usage limit reached"
		}
		if window := OpenCodeGoWindowLabel(refusal.GetWindow()); window != "" {
			diagnosis += fmt.Sprintf(" (%s)", window)
		}
		diagnosis += "."
		if exhausted && refusal.ResetAt == nil {
			diagnosis += " Check OpenCode Go usage in /status for reset times."
		}
	case transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_BILLING_REQUIRED:
		diagnosis = "OpenCode declined the charge. Check the workspace balance, credit or invoices in OpenCode Console → Billing."
	case transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_CREDIT_LIMIT_EXCEEDED:
		diagnosis = "OpenCode reported that the credit limit was reached. Check the workspace balance, credit or invoices in OpenCode Console → Billing."
	case transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_GO_SUBSCRIPTION_UNAVAILABLE:
		diagnosis = OpenCodeCheckSubscriptionAction
	case transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_ACCESS_DENIED:
		diagnosis = "OpenCode denied access to the request."
	case transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_API_KEY_MISSING:
		diagnosis = SetAPIKeyEnvironmentAction(refusal.ApiKeyEnvironment) + " Use /login to check the connection's key reference."
	case transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_API_KEY_REJECTED:
		diagnosis = OpenCodeReplaceKeyAction + " Use /login to check the connection's key reference."
	default:
		return ""
	}
	if refusal.ResetAt != nil {
		diagnosis += fmt.Sprintf(" Resets at %s.", refusal.ResetAt.AsTime().Local().Format(time.RFC3339))
	}
	if refusal.RetryAfter != nil {
		diagnosis += fmt.Sprintf(" Provider retry guidance: %s.", refusal.RetryAfter.AsDuration().Round(time.Second))
	}
	return refusal.ConnectionId + ": " + diagnosis
}

func providerRefusalDiagnosticText(refusal *transcriptpb.ProviderRefusalFacts, detail string) string {
	text := ProviderRefusalText(refusal)
	if detail != "" {
		return text + "\n" + detail
	}
	return text
}

func connectionsUnavailableText(unavailable *transcriptpb.ConnectionsUnavailable) string {
	lines := []string{"Configured connections are unavailable. " + llmerrors.ConnectionsUnavailableRecoveryAction}
	for _, member := range unavailable.Members {
		if member.AvailableAt == nil {
			lines = append(lines, fmt.Sprintf("%s: already attempted", member.Id))
		} else {
			lines = append(lines, fmt.Sprintf("%s: available after %s", member.Id, member.AvailableAt.AsTime().Local().Format(time.RFC3339)))
		}
	}
	for _, refusal := range unavailable.ProviderRefusals {
		if text := ProviderRefusalText(refusal); text != "" {
			lines = append(lines, text)
		}
	}
	lines = append(lines, unavailable.Diagnostics...)
	return strings.Join(lines, "\n")
}
