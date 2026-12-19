package app

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"core/cli/tui/ongoing"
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
	"core/shared/transcriptmodel"

	"google.golang.org/protobuf/proto"
)

func TestOpenCodeInteractiveResumeAndAgentChangeKeepSessionIdentity(t *testing.T) {
	_, workspace := newConfiguredAppWorkspace(t)
	cfg := loadAppTestConfig(t, workspace, config.LoadOptions{})
	path := filepath.Join(cfg.PersistenceRoot, "config.toml")
	if err := os.WriteFile(path, []byte(`
connection = "subscription"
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
	t.Setenv("KENT_TEST_OPENCODE_INTERACTIVE_KEY", syntheticKey)
	type request struct {
		model, id, path string
	}
	type fixtureResponse struct {
		release <-chan struct{}
		refusal *string
	}
	requests := make(chan request, 8)
	responses := make(chan fixtureResponse, 1)
	beforeStartup := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = beforeStartup })
	fixture := startConfiguredDaemonFixture(t, workspace, serverstartup.Request{WorkspaceRoot: workspace, WorkspaceRootExplicit: true}, nil)
	server := fixture.attachRemoteSessionServer(t, Options{WorkspaceRoot: workspace}, newHeadlessAuthInteractor())
	// Startup installs the configured proxy transport in this process.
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
			t.Errorf("decode provider request: %v", err)
			return nil, err
		}
		select {
		case requests <- request{model: payload.Model, id: r.Header.Get("x-opencode-session"), path: r.URL.Path}:
		default:
			return nil, errors.New("too many fixture requests")
		}
		var reply fixtureResponse
		select {
		case reply = <-responses:
		default:
			return nil, errors.New("unexpected provider request without a queued fixture response")
		}
		// Keep the Step active until the subscriber has observed the queued turn.
		// A lazily attached runtime can publish the user row in its hydration tail.
		select {
		case <-reply.release:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-t.Context().Done():
			return nil, t.Context().Err()
		}
		recorder := httptest.NewRecorder()
		if reply.refusal != nil {
			recorder.Header().Set("Content-Type", "application/json")
			recorder.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(recorder).Encode(map[string]any{
				"error": map[string]string{
					"type": "invalid_request_error", "code": "model_not_found", "message": *reply.refusal + ": " + syntheticKey,
				},
			})
		} else {
			blackbox.WriteCompletedResponseStream(recorder, "Fixture turn "+payload.Model, 1, 1)
		}
		response := recorder.Result()
		response.Request = r
		return response, nil
	})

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
	turn := func(live *runtimeLaunchPlan, text string, want request, refusal *string) *transcriptpb.CommittedRow {
		t.Helper()
		release := make(chan struct{})
		responses <- fixtureResponse{release: release, refusal: refusal}
		status := transcriptpb.RunStatus_RUN_STATUS_COMPLETED
		if refusal != nil {
			status = transcriptpb.RunStatus_RUN_STATUS_FAILED
		}
		accepted, err := submitRuntimeClientForTest(t, live.Wiring, text)
		requireQueuedAppTestUserTurn(t, accepted, err)
		feedback := awaitOpenCodeStep(t, live.Wiring, release, accepted.Queued.ID, status)
		assertRequest(want)
		return feedback
	}

	freshIntent := serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin())
	initial, live := open(freshIntent, textutil.Value("flash"))
	targetID := sessionLifecycleSessionID(t, initial.SessionID)
	const goPath = "/inference/go/openai/v1/responses"
	flashRequest := request{"deepseek-v4.1-flash", initial.SessionID, goPath}
	turn(live, "Start the interactive fixture.", flashRequest, nil)
	closeRuntimeLaunchPlan(t, live)
	if _, err := server.remote.ConfigureConnection(t.Context(), &authpb.ConfigureConnectionRequest{
		Change: &authpb.ConfigureConnectionRequest_DefaultConnectionId{DefaultConnectionId: "balance"},
	}); err != nil {
		t.Fatal(err)
	}
	catalog, err := server.remote.GetConnections(t.Context(), &authpb.GetConnectionsRequest{})
	if ids := catalog.GetDefaultSelection().GetIds(); err != nil || !slices.Equal(ids, []string{"balance"}) {
		t.Fatalf("new global default = %v, %v; want [balance]", ids, err)
	}
	resumeIntent := serverapi.OpenExistingSessionLaunchIntent(targetID)
	reopened, resumed := open(resumeIntent, nil)
	if reopened.SessionID != initial.SessionID {
		t.Fatal("resume selected a different Session")
	}
	turn(resumed, "Continue after reopening the Session.", flashRequest, nil)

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
	turn(resumed, "Continue with the new Agent.", request{"glm-5.4", initial.SessionID, goPath}, nil)
	changeAgent("flash")
	reasons := []string{
		"The selected model is unavailable for this conversation",
		"The workspace does not have access to the selected model",
	}
	var feedback []*transcriptpb.CommittedRow
	for _, reason := range reasons {
		row := turn(resumed, "Continue after changing the model.", flashRequest, &reason)
		if strings.Contains(row.String(), syntheticKey) {
			t.Error("provider echoed the synthetic key into the transcript subscription")
		}
		feedback = append(feedback, row)
	}
	if feedback[0].GetNotice().GetDiagnostic().GetDetail() == feedback[1].GetNotice().GetDiagnostic().GetDetail() {
		t.Error("the delivered diagnosis was identical for different gateway reasons with the same HTTP status and error code")
	}
	page, err := server.remote.GetSessionTranscriptPage(t.Context(), &transcriptpb.PageRequest{
		SessionId: protoapi.SessionSelectorToProto(targetID),
	})
	if err != nil {
		t.Fatal(err)
	}
	entries := page.GetTranscript().GetEntries()
	for _, row := range entries {
		if strings.Contains(row.String(), syntheticKey) {
			t.Error("provider echoed the synthetic key into the page")
		}
	}
	for i, delivered := range feedback {
		if !slices.ContainsFunc(entries, func(row *transcriptpb.CommittedRow) bool { return proto.Equal(row, delivered) }) {
			t.Errorf("delivered gateway refusal %d was missing or different in the Session transcript", i+1)
		}
	}
	reloaded, err := fixture.daemon.MetadataStore().ResolvePersistedSession(t.Context(), initial.SessionID)
	if err != nil || reloaded.Meta == nil || reloaded.Meta.ConnectionID == nil || *reloaded.Meta.ConnectionID != "subscription" {
		t.Fatalf("persisted Session connection after role change: %v, %v", reloaded.Meta, err)
	}
}

func awaitOpenCodeStep(t *testing.T, wiring *runtimeWiring, releaseResponse chan<- struct{}, queueID string, want transcriptpb.RunStatus) *transcriptpb.CommittedRow {
	t.Helper()
	if queueID == "" {
		t.Fatal("accepted user turn has no queue ID")
	}
	wait := time.After(5 * time.Second)
	var stepID string
	var userLocator *transcriptpb.CommittedRowLocator
	var finished bool
	var feedback *transcriptpb.CommittedRow
	for {
		select {
		case <-wait:
			t.Fatalf("queued turn %s: Step %s finished=%t, observed diagnostic=%t", queueID, stepID, finished, feedback != nil)
		case event, ok := <-wiring.eventDispatcher.transcriptEvents:
			if !ok || event.Kind == ongoingTranscriptEventFailure {
				t.Fatalf("Session transcript closed before the queued turn finished: %v", event.Err)
			}
			if event.Kind == ongoingTranscriptEventLoss {
				// Agent replacement stops the old runtime and the UI reopens observation.
				wiring.requestTranscriptOpen(ongoing.RehydrateReasonSequenceGap)
				continue
			}
			if event.Kind != ongoingTranscriptEventMessage {
				continue
			}
			message := event.Message.GetEvent()
			var rows []*transcriptpb.CommittedRow
			switch payload := message.GetPayload().(type) {
			case *transcriptpb.Event_CommittedRow:
				rows = []*transcriptpb.CommittedRow{payload.CommittedRow}
			case *transcriptpb.Event_Hydration:
				rows = payload.Hydration.GetTailSegment().GetEntries()
			}
			for _, row := range rows {
				if user := row.GetUser(); stepID == "" && slices.Contains(user.GetQueueItemIds(), queueID) {
					stepID = user.GetStepId()
					if stepID == "" {
						t.Fatal("committed user turn has no Step ID")
					}
					userLocator = row.GetLocator()
					if userLocator == nil {
						t.Fatal("committed user turn has no transcript locator")
					}
					close(releaseResponse)
				}
				locator := row.GetLocator()
				diagnostic := row.GetNotice().GetDiagnostic()
				// The diagnostic can have no Step ID. Use the committed user row
				// as the lower bound to exclude previous turns during hydration.
				if userLocator != nil && locator != nil &&
					(locator.EventSequence > userLocator.EventSequence ||
						locator.EventSequence == userLocator.EventSequence && locator.RowOrdinal > userLocator.RowOrdinal) &&
					diagnostic.GetCode() == string(transcript.EntryRoleDeveloperErrorFeedback) && diagnostic.GetDetail() != "" {
					feedback = row
				}
			}
			if step := message.GetStepState(); stepID != "" && step.GetStepId() == stepID &&
				step.GetLifecycle() == transcriptpb.StepLifecycle_STEP_LIFECYCLE_FINISHED {
				if !step.GetIsAgentTurnFinish() || step.GetStatus() != want {
					t.Fatalf("Step %s finished with %v, want Agent Turn status %v; failure facts: %v", stepID, step.GetStatus(), want, step.GetFailure())
				}
				finished = true
			}
			if finished && (want != transcriptpb.RunStatus_RUN_STATUS_FAILED || feedback != nil) {
				return feedback
			}
		}
	}
}
