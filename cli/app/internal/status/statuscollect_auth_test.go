package status

import (
	"errors"
	"net/url"
	"testing"
	"time"

	authpb "core/shared/protoapi/gen/kent/api/auth"
	"core/shared/textutil"

	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestOpenCodeGoAuthProjectsThreeQuotaWindowsAndResets(t *testing.T) {
	source := authpb.SubscriptionQuotaSource_SUBSCRIPTION_QUOTA_SOURCE_OPENCODE_GO
	reset := time.Date(2027, time.January, 3, 8, 13, 59, 0, time.UTC)
	windows := []*authpb.OpenCodeGoQuotaWindowFacts{
		{Window: authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_FIVE_HOURS, UsedPercent: textutil.Value(uint32(0)), ResetAt: timestamppb.New(reset.Add(-15 * 24 * time.Hour))},
		{Window: authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_WEEK, UsedPercent: textutil.Value(uint32(30)), ResetAt: timestamppb.New(reset.Add(-13 * 24 * time.Hour))},
		{Window: authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_MONTH, UsedPercent: textutil.Value(uint32(100)), ResetAt: timestamppb.New(reset)},
	}
	facts := openCodeGoAuthFacts()
	result := AuthStageFromResponse(&authpb.Status{
		Resolution:   &authpb.StatusResolution{Resolution: &authpb.StatusResolution_Known{Known: facts}},
		Subscription: &authpb.SubscriptionFacts{Applicable: true, QuotaSource: &source, OpencodeGoWindows: windows},
	})
	if !result.Auth.Visible || result.Auth.Method != authpb.AuthMethod_AUTH_METHOD_API_KEY || !result.Subscription.Applicable ||
		result.Subscription.QuotaSource == nil || *result.Subscription.QuotaSource != source || len(result.Subscription.Windows) != len(windows) {
		t.Fatalf("Go Auth projection = %+v", result)
	}
	labels := map[string]bool{}
	for i, projected := range result.Subscription.Windows {
		if projected.Label == "" || labels[projected.Label] || projected.UsedPercent != float64(windows[i].GetUsedPercent()) ||
			!projected.ResetAt.Equal(windows[i].GetResetAt().AsTime()) {
			t.Errorf("Go quota projection %d = %+v", i, projected)
		}
		labels[projected.Label] = true
	}
}

func openCodeGoAuthFacts() *authpb.StatusFacts {
	return &authpb.StatusFacts{
		ConnectionIdentity:        &authpb.StatusFacts_ConnectionId{ConnectionId: "team"},
		MethodFacts:               &authpb.StatusFacts_ApiKey{ApiKey: &authpb.APIKeyFacts{EnvironmentVariable: "FIXTURE_GO_KEY"}},
		SupportsSubscriptionUsage: true,
		Provider:                  &authpb.ProviderFacts{Kind: authpb.ProviderKind_PROVIDER_KIND_CONFIGURED_PROVIDER, Identifier: "opencode"},
	}
}

func TestOpenCodeGoAuthDistinguishesLookupFailures(t *testing.T) {
	source := authpb.SubscriptionQuotaSource_SUBSCRIPTION_QUOTA_SOURCE_OPENCODE_GO
	seen := map[string]bool{}
	for _, reason := range []authpb.OpenCodeGoUsageFailureReason{
		authpb.OpenCodeGoUsageFailureReason_OPEN_CODE_GO_USAGE_FAILURE_REASON_API_KEY_MISSING,
		authpb.OpenCodeGoUsageFailureReason_OPEN_CODE_GO_USAGE_FAILURE_REASON_API_KEY_REJECTED,
		authpb.OpenCodeGoUsageFailureReason_OPEN_CODE_GO_USAGE_FAILURE_REASON_SUBSCRIPTION_UNAVAILABLE,
		authpb.OpenCodeGoUsageFailureReason_OPEN_CODE_GO_USAGE_FAILURE_REASON_TEMPORARILY_UNAVAILABLE,
	} {
		failure := &authpb.OpenCodeGoUsageFailure{Reason: reason}
		if reason == authpb.OpenCodeGoUsageFailureReason_OPEN_CODE_GO_USAGE_FAILURE_REASON_API_KEY_MISSING {
			failure.ApiKeyEnvironment = &authpb.APIKeyEnvironment{
				EnvironmentVariable: "FIXTURE_GO_KEY", EnvFile: textutil.Value("/server/example/.env"),
			}
		}
		result := AuthStageFromResponse(&authpb.Status{
			Resolution:   &authpb.StatusResolution{Resolution: &authpb.StatusResolution_Known{Known: openCodeGoAuthFacts()}},
			Subscription: &authpb.SubscriptionFacts{Applicable: true, QuotaSource: &source, OpencodeGoFailure: failure},
		})
		diagnostic := result.Subscription.Error
		if !result.Auth.Visible || !result.Subscription.Applicable || diagnostic == "" || seen[diagnostic] || len(result.Subscription.Windows) != 0 {
			t.Errorf("Go Auth diagnostic for %v = %+v", reason, result)
		}
		seen[diagnostic] = true
	}
}

func TestAuthStageFromResponseProjectsTypedMethods(t *testing.T) {
	for _, tc := range []struct {
		facts  *authpb.StatusFacts
		method authpb.AuthMethod
	}{
		{&authpb.StatusFacts{MethodFacts: &authpb.StatusFacts_ApiKey{ApiKey: &authpb.APIKeyFacts{EnvironmentVariable: "TEST_KEY"}}}, authpb.AuthMethod_AUTH_METHOD_API_KEY},
		{&authpb.StatusFacts{MethodFacts: &authpb.StatusFacts_Oauth{Oauth: &authpb.OAuthFacts{}}}, authpb.AuthMethod_AUTH_METHOD_OAUTH},
		{&authpb.StatusFacts{MethodFacts: &authpb.StatusFacts_NoAuth{NoAuth: &emptypb.Empty{}}}, authpb.AuthMethod_AUTH_METHOD_NONE},
	} {
		tc.facts.ConnectionIdentity = &authpb.StatusFacts_ConnectionId{ConnectionId: "work"}
		tc.facts.Provider = &authpb.ProviderFacts{Kind: authpb.ProviderKind_PROVIDER_KIND_OPENAI, Identifier: "openai"}
		result := AuthStageFromResponse(&authpb.Status{
			Resolution: &authpb.StatusResolution{
				Resolution: &authpb.StatusResolution_Known{Known: tc.facts},
			},
		})
		if result.Auth.Method != tc.method || !result.Auth.Visible || result.Auth.Unavailable {
			t.Fatalf("method %v projection = %+v", tc.method, result)
		}
	}
}

func TestAuthStageShowsGrokQuotaAlongsideAuthDetails(t *testing.T) {
	connectionID := "grok"
	source := authpb.SubscriptionQuotaSource_SUBSCRIPTION_QUOTA_SOURCE_GROK
	buildUsedPercent := float64(67)
	chatUsedPercent := float64(19)
	result := AuthStageFromResponse(&authpb.Status{
		Resolution: &authpb.StatusResolution{Resolution: &authpb.StatusResolution_Known{
			Known: &authpb.StatusFacts{
				ConnectionIdentity: &authpb.StatusFacts_SessionConnectionId{SessionConnectionId: connectionID},
				MethodFacts:        &authpb.StatusFacts_Oauth{Oauth: &authpb.OAuthFacts{}},
				Provider:           &authpb.ProviderFacts{Kind: authpb.ProviderKind_PROVIDER_KIND_CONFIGURED_PROVIDER, Identifier: "grok"},
			},
		}},
		Subscription: &authpb.SubscriptionFacts{
			Applicable:  true,
			QuotaSource: &source,
			Windows: []*authpb.SubscriptionWindowFacts{{
				DurationSeconds: 7 * 24 * 60 * 60,
				UsedPercent:     86,
				GrokContributions: &authpb.GrokUsageContributions{
					BuildUsedPercent: &buildUsedPercent,
					ChatUsedPercent:  &chatUsedPercent,
				},
			}},
		},
	})
	if !result.Auth.Visible || result.Auth.ConnectionID == nil || *result.Auth.ConnectionID != connectionID ||
		!result.Subscription.Applicable || result.Subscription.QuotaSource == nil ||
		*result.Subscription.QuotaSource != source || len(result.Subscription.Windows) != 1 {
		t.Fatalf("Grok Auth projection = %+v", result)
	}
	window := result.Subscription.Windows[0]
	if window.Label != "weekly" || window.UsedPercent != 86 || window.GrokContributions == nil ||
		window.GrokContributions.BuildUsedPercent == nil || *window.GrokContributions.BuildUsedPercent != buildUsedPercent ||
		window.GrokContributions.ChatUsedPercent == nil || *window.GrokContributions.ChatUsedPercent != chatUsedPercent {
		t.Fatalf("Grok quota projection = %+v", window)
	}
}

func TestAuthStageFromResponseProjectsUnavailableAndRetainedOAuth(t *testing.T) {
	unavailable := AuthStageFromResponse(&authpb.Status{
		Resolution: &authpb.StatusResolution{
			Resolution: &authpb.StatusResolution_Unavailable{
				Unavailable: &authpb.StatusFailure{Cause: "permission denied"},
			},
		},
	})
	if !unavailable.Auth.Unavailable || !unavailable.Auth.Visible {
		t.Fatalf("unavailable projection = %+v", unavailable)
	}
	email := "user@example.com"
	refreshFailure := &authpb.StatusFailure{Cause: "refresh failed"}
	retained := AuthStageFromResponse(&authpb.Status{
		Resolution: &authpb.StatusResolution{
			Resolution: &authpb.StatusResolution_Known{Known: &authpb.StatusFacts{
				ConnectionIdentity: &authpb.StatusFacts_ConnectionId{ConnectionId: "work"},
				MethodFacts:        &authpb.StatusFacts_Oauth{Oauth: &authpb.OAuthFacts{Email: &email}},
			}},
			PartialFailure: refreshFailure,
		},
		Subscription: &authpb.SubscriptionFacts{Applicable: true, Failure: refreshFailure},
	})
	if retained.Auth.Method != authpb.AuthMethod_AUTH_METHOD_OAUTH ||
		retained.Auth.Unavailable || retained.Auth.Summary != email ||
		!retained.Subscription.Applicable || retained.Subscription.Error != refreshFailure.Cause {
		t.Fatalf("retained OAuth projection = %+v", retained)
	}
}

func TestAuthProviderDisplayOriginFormatsScopedIPv6(t *testing.T) {
	hostname := "fe80::1%en0"
	rendered := authProviderDisplayOrigin(&authpb.ProviderDisplayOrigin{
		Scheme: "https", Hostname: hostname,
	})
	parsed, err := url.Parse(rendered)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() != hostname || parsed.Port() != "" {
		t.Fatalf("scoped IPv6 origin = %q, parsed=%+v, error=%v", rendered, parsed, err)
	}
}

func TestSubscriptionProjectionPreservesDurationAndDuplicateBuckets(t *testing.T) {
	reset := time.Date(2026, time.August, 9, 5, 0, 0, 0, time.UTC)
	vision, images := "vision", "images"
	windows := []*authpb.SubscriptionWindowFacts{
		{Bucket: authpb.SubscriptionWindowBucket_SUBSCRIPTION_WINDOW_BUCKET_DEFAULT, DurationSeconds: 5 * 3600, UsedPercent: 10, ResetAt: timestamppb.New(reset)},
		{Bucket: authpb.SubscriptionWindowBucket_SUBSCRIPTION_WINDOW_BUCKET_ADDITIONAL, DurationSeconds: 5 * 3600, UsedPercent: 20, LimitName: &vision, MeteredFeature: &images},
		{Bucket: authpb.SubscriptionWindowBucket_SUBSCRIPTION_WINDOW_BUCKET_ADDITIONAL, DurationSeconds: 5 * 3600, UsedPercent: 30, LimitName: &vision, MeteredFeature: &images},
		{Bucket: authpb.SubscriptionWindowBucket_SUBSCRIPTION_WINDOW_BUCKET_DEFAULT, DurationSeconds: 90 * 24 * 3600, UsedPercent: 40},
	}
	projected := AuthStageFromResponse(&authpb.Status{
		Subscription: &authpb.SubscriptionFacts{Applicable: true, Windows: windows},
	}).Subscription
	if !projected.Applicable || len(projected.Windows) != len(windows) {
		t.Fatalf("subscription = %+v", projected)
	}
	for i, window := range projected.Windows {
		if window.UsedPercent != windows[i].UsedPercent {
			t.Fatalf("usage %d = %+v", i, window)
		}
	}
	if !projected.Windows[0].ResetAt.Equal(reset) ||
		projected.Windows[0].Label != projected.Windows[1].Label ||
		projected.Windows[0].Label == projected.Windows[3].Label ||
		projected.Windows[1].Qualifier == projected.Windows[2].Qualifier {
		t.Fatalf("window projections = %+v", projected.Windows)
	}
}

func TestSubscriptionProjectionPreservesGrokSourceAndContributionPresence(t *testing.T) {
	source := authpb.SubscriptionQuotaSource_SUBSCRIPTION_QUOTA_SOURCE_GROK
	buildUsedPercent := float64(0)
	projected := AuthStageFromResponse(&authpb.Status{
		Subscription: &authpb.SubscriptionFacts{
			Applicable:  true,
			QuotaSource: &source,
			Windows: []*authpb.SubscriptionWindowFacts{{
				DurationSeconds: 7 * 24 * 60 * 60,
				GrokContributions: &authpb.GrokUsageContributions{
					BuildUsedPercent: &buildUsedPercent,
				},
			}},
		},
	}).Subscription
	if projected.QuotaSource == nil || *projected.QuotaSource != source || len(projected.Windows) != 1 {
		t.Fatalf("subscription source = %+v", projected)
	}
	contributions := projected.Windows[0].GrokContributions
	if contributions == nil || contributions.BuildUsedPercent == nil || *contributions.BuildUsedPercent != 0 ||
		contributions.ChatUsedPercent != nil {
		t.Fatalf("Grok contributions = %+v", projected.Windows[0])
	}
}

func TestSubscriptionProjectionPreservesUnavailableSignInClassificationAndDiagnostic(t *testing.T) {
	classification := authpb.SubscriptionFailureClassification_SUBSCRIPTION_FAILURE_CLASSIFICATION_UNAVAILABLE_FOR_SIGN_IN_METHOD
	source := authpb.SubscriptionQuotaSource_SUBSCRIPTION_QUOTA_SOURCE_GROK
	const diagnostic = "billing access denied"
	projected := AuthStageFromResponse(&authpb.Status{
		Subscription: &authpb.SubscriptionFacts{
			Applicable:            true,
			QuotaSource:           &source,
			FailureClassification: &classification,
			Failure:               &authpb.StatusFailure{Cause: diagnostic},
		},
	}).Subscription
	if projected.FailureClassification == nil || *projected.FailureClassification != classification ||
		projected.Error != diagnostic {
		t.Fatalf("subscription failure projection = %+v", projected)
	}
}

func TestUnavailableAuthStageKeepsSubscriptionApplicabilityUnknown(t *testing.T) {
	result := UnavailableAuthStage(errors.New("connection lost"))
	if result.Subscription.Applicable || result.Subscription.Summary != "" {
		t.Fatalf("RPC failure invented subscription applicability: %+v", result)
	}
}
