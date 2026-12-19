package app

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"core/internal/testharness/httpclient"
	"core/internal/testharness/pty/blackbox"
	"core/internal/testharness/requestfixture"
	serverstartup "core/server/startup"
	"core/shared/config"
	"core/shared/protoapi"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/serverapi"
	"core/shared/textutil"
)

func TestOpenCodeInteractiveResumeAndAgentChangeKeepSessionIdentity(t *testing.T) {
	_, workspace := newConfiguredAppWorkspace(t)
	cfg := loadAppTestConfig(t, workspace, config.LoadOptions{})
	path := filepath.Join(cfg.PersistenceRoot, "config.toml")
	if err := os.WriteFile(path, []byte(`
connection = "balance"
model = "kimi-k3.1-pro"

[connections.subscription]
protocol = "opencode-go"
environment_variable = "KENT_TEST_OPENCODE_INTERACTIVE_KEY"

[connections.balance]
protocol = "opencode-console"
environment_variable = "KENT_TEST_OPENCODE_INTERACTIVE_KEY"

[reviewer]
frequency = "off"

[subagents.flash]
connection = "subscription"
model = "deepseek-v4.1-flash"

[subagents.glm]
connection = "subscription"
model = "glm-5.4"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	const syntheticKey = "fixture-opencode-4ac2de"
	const providerReason = "The selected model does not accept a previous tool message"
	t.Setenv("KENT_TEST_OPENCODE_INTERACTIVE_KEY", syntheticKey)
	type request struct {
		model, id, path string
	}
	requests := make(chan request, 8)
	var refuseNext atomic.Bool
	transport := http.DefaultTransport
	http.DefaultTransport = httpclient.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if ip := net.ParseIP(r.URL.Hostname()); r.URL.Scheme == "http" && ip.IsLoopback() {
			return transport.RoundTrip(r)
		}
		if r.Method != http.MethodPost || r.URL.Scheme != "https" || r.URL.Host != "opencode.ai" ||
			r.Header.Get("Authorization") != "Bearer "+syntheticKey {
			t.Errorf("unexpected dispatch to %s %s", r.Method, r.URL)
			return nil, errors.New("provider fixture rejected request")
		}
		var payload struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			return nil, err
		}
		select {
		case requests <- request{model: payload.Model, id: r.Header.Get("x-opencode-session"), path: r.URL.Path}:
		default:
			return nil, errors.New("too many fixture requests")
		}
		recorder := httptest.NewRecorder()
		if refuseNext.Swap(false) {
			recorder.Header().Set("Content-Type", "application/json")
			recorder.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(recorder).Encode(map[string]any{
				"error": map[string]string{
					"type": "invalid_request_error", "message": providerReason + ": " + syntheticKey,
				},
			})
		} else {
			blackbox.WriteCompletedResponseStream(recorder, "Fixture turn "+payload.Model, 1, 1)
		}
		response := recorder.Result()
		response.Request = r
		return response, nil
	})
	t.Cleanup(func() { http.DefaultTransport = transport })

	fixture := startConfiguredDaemonFixture(t, workspace, serverstartup.Request{WorkspaceRoot: workspace, WorkspaceRootExplicit: true}, nil)
	server := fixture.attachRemoteSessionServer(t, Options{WorkspaceRoot: workspace}, newHeadlessAuthInteractor())
	open := func(intent serverapi.SessionLaunchIntent, role *string) (sessionLaunchPlan, *runtimeLaunchPlan) {
		t.Helper()
		plan, live := prepareAppRuntimePlan(t, server, sessionLaunchRequest{
			Mode: launchModeInteractive, Intent: requestfixture.LaunchIntent(t, intent),
			Overrides: serverapi.RunPromptOverrides{AgentRole: role},
		})
		t.Cleanup(func() { closeRuntimeLaunchPlan(t, live) })
		return plan, live
	}
	assertRequest := func(want request) {
		t.Helper()
		select {
		case got := <-requests:
			if got != want {
				t.Fatalf("provider request = %+v, want %+v", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no provider request observed")
		}
	}
	turn := func(live *runtimeLaunchPlan, want request) {
		t.Helper()
		accepted, err := submitRuntimeClientForTest(t, live.Wiring, "Interactive fixture turn.")
		requireQueuedAppTestUserTurn(t, accepted, err)
		waitForRemoteTranscriptAssistantFinal(t, live.Wiring.eventDispatcher.transcriptEvents, "Fixture turn "+want.model)
		assertRequest(want)
	}

	freshIntent := serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin())
	initial, live := open(freshIntent, textutil.Value("flash"))
	targetID := sessionLifecycleSessionID(t, initial.SessionID)
	const goPath = "/inference/go/openai/v1/responses"
	turn(live, request{"deepseek-v4.1-flash", initial.SessionID, goPath})
	if _, err := server.remote.ConfigureConnection(t.Context(), &authpb.ConfigureConnectionRequest{
		Change: &authpb.ConfigureConnectionRequest_DefaultConnectionId{DefaultConnectionId: "subscription"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := server.remote.ConfigureConnection(t.Context(), &authpb.ConfigureConnectionRequest{
		Change: &authpb.ConfigureConnectionRequest_DefaultConnectionId{DefaultConnectionId: "balance"},
	}); err != nil {
		t.Fatal(err)
	}
	closeRuntimeLaunchPlan(t, live)
	resumeIntent := serverapi.OpenExistingSessionLaunchIntent(targetID)
	reopened, resumed := open(resumeIntent, nil)
	if reopened.SessionID != initial.SessionID {
		t.Fatal("resume selected a different Session")
	}
	turn(resumed, request{"deepseek-v4.1-flash", initial.SessionID, goPath})

	changeAgent := func(role string) {
		t.Helper()
		changed, err := server.remote.MutateChatSettings(t.Context(), &chatsettingspb.MutationRequest{
			Session:   &chatsettingspb.SessionTarget{SessionId: protoapi.SessionSelectorToProto(targetID)},
			Operation: &chatsettingspb.MutationOperation{Operation: &chatsettingspb.MutationOperation_AgentRole{AgentRole: role}},
		})
		if err != nil || changed.GetResult().GetApplied() == nil || changed.GetSettings().GetSelectedAgent().GetRole() != role {
			t.Fatalf("switch to Agent %s: %v, %v", role, changed, err)
		}
	}
	changeAgent("glm")
	turn(resumed, request{"glm-5.4", initial.SessionID, goPath})
	changeAgent("flash")
	refuseNext.Store(true)
	accepted, err := submitRuntimeClientForTest(t, resumed.Wiring, "Continue after changing the model.")
	requireQueuedAppTestUserTurn(t, accepted, err)
	awaitOpenCodeFailedStep(t, resumed.Wiring.eventDispatcher.transcriptEvents)
	assertRequest(request{"deepseek-v4.1-flash", initial.SessionID, goPath})
	page, err := server.remote.GetSessionTranscriptPage(t.Context(), &transcriptpb.PageRequest{
		SessionId: protoapi.SessionSelectorToProto(targetID),
	})
	if err != nil {
		t.Fatal(err)
	}
	var surfaced bool
	for _, row := range page.GetTranscript().GetEntries() {
		diagnostic := row.GetNotice().GetDiagnostic().GetDetail()
		surfaced = surfaced || strings.Contains(diagnostic, providerReason)
		if strings.Contains(row.String(), syntheticKey) {
			t.Error("provider echoed the synthetic key into the page")
		}
	}
	if !surfaced {
		t.Error("the provider's continuation refusal was missing from the Session transcript")
	}
	reloaded, err := fixture.daemon.MetadataStore().ResolvePersistedSession(t.Context(), initial.SessionID)
	if err != nil || reloaded.Meta == nil || reloaded.Meta.ConnectionID == nil || *reloaded.Meta.ConnectionID != "subscription" {
		t.Fatalf("persisted Session connection after role change: %v, %v", reloaded.Meta, err)
	}
}

func awaitOpenCodeFailedStep(t *testing.T, events <-chan ongoingTranscriptEvent) {
	t.Helper()
	wait := time.NewTimer(5 * time.Second)
	defer wait.Stop()
	for {
		select {
		case <-wait.C:
			t.Fatal("no failed step was delivered")
		case event, ok := <-events:
			if !ok || event.Kind == ongoingTranscriptEventLoss {
				t.Fatal("Session transcript closed before the failure")
			}
			if event.Kind == ongoingTranscriptEventMessage &&
				event.Message.GetEvent().GetStepState().GetFailure() != nil {
				return
			}
		}
	}
}
