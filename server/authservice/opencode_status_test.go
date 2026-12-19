package authservice

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"core/server/authmanager"
	"core/shared/config"
	"core/shared/protoapi"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	"core/shared/textutil"
)

const (
	openCodeTestEnv = "KENT_TEST_OPENCODE_STATUS_KEY"
	openCodeTestKey = "fixture-opencode-27a78677-a81a"
)

type openCodeUsageWindowFixture struct {
	Status   string   `json:"status"`
	Percent  *float64 `json:"percent,omitempty"`
	ResetsAt string   `json:"resetsAt"`
}

func openCodeUsageJSON(t *testing.T, edit func(map[string]*openCodeUsageWindowFixture)) string {
	t.Helper()
	windows := map[string]*openCodeUsageWindowFixture{
		"rolling": {Status: "ok", Percent: textutil.Value(0.0), ResetsAt: "2026-12-19T17:00:00Z"},
		"weekly":  {Status: "ok", Percent: textutil.Value(30.0), ResetsAt: "2026-12-21T00:00:00Z"},
		"monthly": {Status: "rate-limited", Percent: textutil.Value(100.0), ResetsAt: "2027-01-03T08:13:59Z"},
	}
	if edit != nil {
		edit(windows)
	}
	body, err := json.Marshal(struct {
		Usage map[string]*openCodeUsageWindowFixture `json:"usage"`
	}{Usage: windows})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestOpenCodeUsageReadsOnlyGoAndKeepsQuotaWindows(t *testing.T) {
	body := openCodeUsageJSON(t, nil) + " \t\r\n"
	for _, both := range []bool{false, true} {
		name := "console-only"
		if both {
			name = "mixed"
		}
		t.Run(name, func(t *testing.T) {
			resolver := openCodeStatusResolver(t, both, openCodeTestKey, true)
			var requests int
			withStatusTransport(t, func(req *http.Request) (*http.Response, error) {
				requests++
				assertOpenCodeUsageRequest(t, req)
				return statusJSONResponse(http.StatusOK, body, req), nil
			})
			catalog, err := NewBootstrapService(t.Context(), resolver, auth.OpenAIOAuthOptions{}).GetConnections(t.Context(), &authpb.GetConnectionsRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if ids := catalog.SubscriptionUsageConnectionIds; (both && !reflect.DeepEqual(ids, []string{"go"})) ||
				(!both && len(ids) != 0) {
				t.Errorf("catalog usage connections = %v for mixed=%t", ids, both)
			}
			service := NewStatusService(resolver, nil)
			console := readOpenCodeUsageStatus(t, service, "console", false)
			facts := console.GetResolution().GetKnown()
			if facts.GetConnectionId() != "console" || facts.GetMethod() != authpb.AuthMethod_AUTH_METHOD_API_KEY ||
				facts.GetSupportsSubscriptionUsage() || console.GetSubscription().GetApplicable() || requests != 0 {
				t.Errorf("Console status = %v; usage requests = %d", console, requests)
			}
			if !both {
				return
			}
			skip := readOpenCodeUsageStatus(t, service, "go", true)
			if !skip.GetResolution().GetKnown().GetSupportsSubscriptionUsage() || requests != 0 {
				t.Errorf("Go status without lookup = %v; requests = %d", skip, requests)
			}
			goStatus := readOpenCodeUsageStatus(t, service, "go", false)
			sub := goStatus.GetSubscription()
			if requests != 1 || !sub.GetApplicable() || sub.GetQuotaSource() != authpb.SubscriptionQuotaSource_SUBSCRIPTION_QUOTA_SOURCE_OPENCODE_GO ||
				sub.Plan != nil || len(sub.GetWindows()) != 0 || len(sub.GetOpencodeGoWindows()) != 3 || sub.GetOpencodeGoFailure() != nil {
				t.Fatalf("Go usage response = %v; requests = %d", goStatus, requests)
			}
			for i, window := range sub.GetOpencodeGoWindows() {
				wantWindow := []authpb.OpenCodeGoQuotaWindow{
					authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_FIVE_HOURS,
					authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_WEEK,
					authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_MONTH,
				}[i]
				wantReset := []string{"2026-12-19T17:00:00Z", "2026-12-21T00:00:00Z", "2027-01-03T08:13:59Z"}[i]
				if window.Window != wantWindow || window.UsedPercent == nil || window.GetUsedPercent() != []uint32{0, 30, 100}[i] ||
					window.GetResetAt().AsTime().Format(time.RFC3339) != wantReset {
					t.Errorf("Go window %d = %v", i, window)
				}
			}
		})
	}
}

func TestOpenCodeUsageKeepsConfiguredConnectionAndClassifiesFailures(t *testing.T) {
	const missing = authpb.OpenCodeGoUsageFailureReason_OPEN_CODE_GO_USAGE_FAILURE_REASON_API_KEY_MISSING
	const rejected = authpb.OpenCodeGoUsageFailureReason_OPEN_CODE_GO_USAGE_FAILURE_REASON_API_KEY_REJECTED
	const noSubscription = authpb.OpenCodeGoUsageFailureReason_OPEN_CODE_GO_USAGE_FAILURE_REASON_SUBSCRIPTION_UNAVAILABLE
	const unavailable = authpb.OpenCodeGoUsageFailureReason_OPEN_CODE_GO_USAGE_FAILURE_REASON_TEMPORARILY_UNAVAILABLE
	for _, tc := range []struct {
		name   string
		status int
		body   string
		reason authpb.OpenCodeGoUsageFailureReason
	}{
		{"missing-env", 0, "", missing},
		{"empty-env", 0, "", missing},
		{"rejected-key", http.StatusUnauthorized, `{"error":{"type":"AuthError","message":"` + openCodeTestKey + `"}}`, rejected},
		{"no-access", http.StatusForbidden, `{"error":{"type":"PermissionError"}}`, noSubscription},
		{"network", 0, "", unavailable},
		{"server", http.StatusServiceUnavailable, `{"error":{"type":"server_error"}}`, unavailable},
		{"invalid-json", http.StatusOK, `{"usage":`, unavailable},
		{"truncated-tail", http.StatusOK, openCodeUsageJSON(t, nil) + ` {"usage":`, unavailable},
		{"second-json-value", http.StatusOK, openCodeUsageJSON(t, nil) + ` {}`, unavailable},
		{"missing-month", http.StatusOK, openCodeUsageJSON(t, func(w map[string]*openCodeUsageWindowFixture) { delete(w, "monthly") }), unavailable},
		{"missing-percent", http.StatusOK, openCodeUsageJSON(t, func(w map[string]*openCodeUsageWindowFixture) { w["rolling"].Percent = nil }), unavailable},
		{"outside-range", http.StatusOK, openCodeUsageJSON(t, func(w map[string]*openCodeUsageWindowFixture) { w["monthly"].Percent = textutil.Value(101.0) }), unavailable},
		{"fractional-percent", http.StatusOK, openCodeUsageJSON(t, func(w map[string]*openCodeUsageWindowFixture) { w["weekly"].Percent = textutil.Value(30.5) }), unavailable},
		{"invalid-reset", http.StatusOK, openCodeUsageJSON(t, func(w map[string]*openCodeUsageWindowFixture) { w["monthly"].ResetsAt = "unknown" }), unavailable},
		{"unknown-status", http.StatusOK, openCodeUsageJSON(t, func(w map[string]*openCodeUsageWindowFixture) { w["monthly"].Status = "unknown" }), unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, present := openCodeTestKey, true
			if tc.reason == missing {
				key, present = "", tc.name == "empty-env"
			}
			resolver := openCodeStatusResolver(t, true, key, present)
			var requests int
			withStatusTransport(t, func(req *http.Request) (*http.Response, error) {
				requests++
				assertOpenCodeUsageRequest(t, req)
				if tc.status == 0 {
					return nil, errors.New("fixture transport unavailable")
				}
				return statusJSONResponse(tc.status, tc.body, req), nil
			})
			status := readOpenCodeUsageStatus(t, NewStatusService(resolver, nil), "go", false)
			facts := status.GetResolution().GetKnown()
			sub := status.GetSubscription()
			failure := sub.GetOpencodeGoFailure()
			wantRequests := 1
			if tc.reason == missing {
				wantRequests = 0
			}
			if facts.GetConnectionId() != "go" || facts.GetMethod() != authpb.AuthMethod_AUTH_METHOD_API_KEY ||
				!facts.GetSupportsSubscriptionUsage() || !sub.GetApplicable() || failure.GetReason() != tc.reason ||
				len(sub.GetOpencodeGoWindows()) != 0 || requests != wantRequests {
				t.Fatalf("failure status = %v; requests = %d, want %d", status, requests, wantRequests)
			}
			if tc.reason == missing && (failure.GetApiKeyEnvironment().GetEnvironmentVariable() != openCodeTestEnv ||
				failure.GetApiKeyEnvironment().GetEnvFile() != filepath.Join(resolver.root, ".env")) {
				t.Error("missing key facts did not identify the server environment reference and file")
			}
		})
	}
}

func openCodeStatusResolver(t *testing.T, both bool, key string, present bool) *ConnectionResolver {
	t.Helper()
	resolver := NewConnectionResolver(t.TempDir(), nil, func(name string) (string, bool) {
		return key, present && name == openCodeTestEnv
	}, config.Loaders{})
	path := filepath.Join(resolver.root, "config.toml")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []struct {
		id       config.ConnectionID
		protocol config.ConnectionProtocol
	}{{"console", "opencode-console"}, {"go", "opencode-go"}} {
		if entry.id == "go" && !both {
			continue
		}
		if err := config.AddProviderConnection(path, entry.id, config.ProviderConnection{
			Protocol: entry.protocol, EnvironmentVariable: textutil.Value(openCodeTestEnv),
		}); err != nil {
			t.Fatalf("configure %s for the usage request: %v", entry.id, err)
		}
	}
	return resolver
}

func assertOpenCodeUsageRequest(t *testing.T, req *http.Request) {
	t.Helper()
	if req.Method != http.MethodGet || req.URL.String() != "https://opencode.ai/inference/go/v1/usage" ||
		req.Header.Get("Authorization") != "Bearer "+openCodeTestKey {
		t.Errorf("usage request = %s %s; expected GET on Go usage with the configured bearer", req.Method, req.URL)
	}
}

func readOpenCodeUsageStatus(t *testing.T, service *StatusService, id string, skip bool) *authpb.Status {
	t.Helper()
	got, err := service.GetStatus(t.Context(), &authpb.GetStatusRequest{
		Provider: &authpb.ProviderSelection{ConnectionId: id}, SkipSubscriptionUsage: skip,
	})
	if err != nil || got == nil {
		t.Fatalf("get %s status: %v", id, err)
	}
	if strings.Contains(got.String(), openCodeTestKey) {
		t.Fatal("status disclosed the test bearer")
	}
	if err := protoapi.Validate(got); err != nil {
		t.Fatalf("%s status is invalid on the RPC boundary: %v", id, err)
	}
	return got
}
