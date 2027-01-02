package runtimewire

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"core/internal/testharness/httpclient"
	"core/internal/testharness/pty/blackbox"
	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/authservice"
	"core/server/launch"
	"core/server/llm"
	"core/server/runtimeview"
	"core/server/sessionstore"
	"core/shared/config"
	"core/shared/llmerrors"
	"core/shared/protoapi"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/textutil"
	"core/shared/toolspec"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	opencodeModel     = "kimi-k3.1-pro"
	opencodeReviewer  = "glm-5.4"
	opencodeEnv       = "KENT_TEST_OPENCODE_GENERATION_KEY"
	opencodeBearer    = "synthetic-bearer-04b25aab-54c5"
	opencodeGo        = "opencode-go"
	opencodeConsole   = "opencode-console"
	opencodeAgentName = "kent-fixture"
	opencodeTurn      = "Continue the integration fixture."
	goResponses       = "/inference/go/openai/v1/responses"
	consoleResponses  = "/inference/openai/v1/responses"

	// anomalyco/opencode@528459d5e86ba812fbccf11085949174fb4c2740,
	// packages/core/test/session-error.test.ts:145–171.
	goLimitError = `{"type":"error","error":{"type":"GoUsageLimitError","message":"Go usage limit exceeded"},"metadata":{"workspace":"wrk_go_limit","limitName":"5 hour"}}`
	creditError  = `{"type":"error","error":{"type":"CreditLimitExceeded","message":"Credit limit exceeded."}}`

	refusalGoQuota  = transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_GO_QUOTA_EXHAUSTED
	refusalCredit   = transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_CREDIT_LIMIT_EXCEEDED
	refusalBilling  = transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_BILLING_REQUIRED
	refusalRate     = transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_RATE_LIMITED
	refusalDenied   = transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_ACCESS_DENIED
	refusalNoGo     = transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_GO_SUBSCRIPTION_UNAVAILABLE
	refusalNoKey    = transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_API_KEY_MISSING
	refusalBadKey   = transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_API_KEY_REJECTED
	opencodeToolID  = "call_opencode_fixture"
	opencodeToolVal = "result_for_open_code"

	opencodeReasoningID   = "rs_opencode_fixture"
	opencodeReasoningText = "Check that the tool sees no API key.\nThen record one invocation."
	opencodeHostedSearch  = "ws_opencode_fixture"
	opencodeHostedAnswer  = "Hosted action fixture finished."
)

type capturedOpenCodeRequest struct {
	path, sessionID, userAgent, model string
	authorization                     string
	stream, reviewer                  bool
	tools                             []struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	input []map[string]any
}

func installOpenCodeResponsesFixture(t *testing.T, handler func(http.ResponseWriter, capturedOpenCodeRequest, int)) func() []capturedOpenCodeRequest {
	t.Helper()
	return captureOpenCodeResponses(t, func(w http.ResponseWriter, request capturedOpenCodeRequest, index int) {
		assertOpenCodeFixtureBearer(t, request)
		handler(w, request, index)
	})
}

func assertOpenCodeFixtureBearer(t *testing.T, request capturedOpenCodeRequest) {
	t.Helper()
	if request.authorization != "Bearer "+opencodeBearer {
		t.Error("provider request did not use the selected server environment key")
	}
}

func captureOpenCodeResponses(t *testing.T, handler func(http.ResponseWriter, capturedOpenCodeRequest, int), additionalRoutes ...string) func() []capturedOpenCodeRequest {
	t.Helper()
	return captureOpenCodeResponsesTransport(t, func(req *http.Request, event capturedOpenCodeRequest, index int) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		handler(recorder, event, index)
		response := recorder.Result()
		response.Request = req
		return response, nil
	}, additionalRoutes...)
}

func captureOpenCodeResponsesTransport(t *testing.T, respond func(*http.Request, capturedOpenCodeRequest, int) (*http.Response, error), additionalRoutes ...string) func() []capturedOpenCodeRequest {
	t.Helper()
	var mu sync.Mutex
	var captured []capturedOpenCodeRequest
	before := http.DefaultTransport
	http.DefaultTransport = httpclient.RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.URL.Scheme != "https" || req.URL.Host != "opencode.ai" ||
			(req.URL.Path != goResponses && req.URL.Path != consoleResponses && !slices.Contains(additionalRoutes, req.URL.Path)) {
			t.Errorf("unexpected provider request: %s %s", req.Method, req.URL)
			return nil, errors.New("provider fixture rejected request")
		}
		for _, header := range []string{"ChatGPT-Account-Id", "x-codex-routing-hint", "x-codex-turn-state"} {
			if req.Header.Get(header) != "" {
				t.Errorf("OpenCode request included %s", header)
			}
		}
		body := struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
			Tools  *[]struct {
				Type string `json:"type"`
				Name string `json:"name"`
			} `json:"tools"`
			Input []map[string]any `json:"input"`
			Text  struct {
				Format struct {
					Type string `json:"type"`
				} `json:"format"`
			} `json:"text"`
			Metadata json.RawMessage `json:"client_metadata"`
			Prior    json.RawMessage `json:"previous_response_id"`
			Fast     json.RawMessage `json:"service_tier"`
			Cache    json.RawMessage `json:"prompt_cache_key"`
			Store    bool            `json:"store"`
		}{}
		input, err := io.ReadAll(req.Body)
		closeErr := req.Body.Close()
		if err := errors.Join(err, closeErr); err != nil {
			t.Errorf("read Responses request: %v", err)
			return nil, err
		}
		req = req.Clone(req.Context())
		req.Body = io.NopCloser(bytes.NewReader(input))
		decoder := json.NewDecoder(bytes.NewReader(input))
		decoder.UseNumber()
		if err := decoder.Decode(&body); err != nil {
			t.Errorf("decode Responses request: %v", err)
			return nil, err
		}
		isOpenCode := req.URL.Path == goResponses || req.URL.Path == consoleResponses
		if isOpenCode && (body.Store || len(body.Metadata) != 0 || len(body.Prior) != 0 || len(body.Fast) != 0 || len(body.Cache) != 0) {
			t.Error("OpenCode Responses request used a provider-side continuation or provider-specific extension")
		}
		event := capturedOpenCodeRequest{
			path: req.URL.Path, sessionID: req.Header.Get("x-opencode-session"), userAgent: req.Header.Get("User-Agent"),
			model: body.Model, stream: body.Stream, reviewer: body.Text.Format.Type == "json_schema", input: body.Input,
			authorization: req.Header.Get("Authorization"),
		}
		if body.Tools != nil {
			event.tools = *body.Tools
		}
		mu.Lock()
		index := len(captured)
		captured = append(captured, event)
		mu.Unlock()
		return respond(req, event, index)
	})
	t.Cleanup(func() { http.DefaultTransport = before })
	return func() []capturedOpenCodeRequest {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(captured)
	}
}

func openCodeRuntime(t *testing.T, store *session.Store, settings config.Settings, members config.ConnectionSelection, cooldown time.Duration, env func(string) (string, bool), observers ...func(runtime.Event)) (*RuntimeWiring, *launch.ConnectionRotation, func() []runtime.Event) {
	t.Helper()
	rotation := launch.NewConnectionRotation(testsetup.OpenStore(t, t.TempDir()), cooldown)
	var events []runtime.Event
	var mu sync.Mutex
	inputs := RuntimeInputs{
		RuntimeSettings:   runtimeWireSettings(settings),
		FilesystemContext: runtimeWireFilesystemContext(t, store.Meta().WorkspaceRoot),
	}
	inputs.EnabledTools = []toolspec.ID{toolspec.ToolExecCommand}
	inputs.ConnectionScope = config.ConnectionScope{Selection: &members}
	if settings.Reviewer.Connection != nil {
		inputs.Source.Sources = map[string]config.Origin{
			"reviewer.connection": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "reviewer.connection"}},
		}
	}
	root := filepath.Join(store.Meta().WorkspaceRoot, "server-config")
	wiring, err := newTestRuntimeWiring(t, inputs, RuntimeDependencies{
		Store: store, Logger: t,
		ConnectionRotation: rotation,
		ConnectionResolver: authservice.NewConnectionResolver(root, nil, env, config.Loaders{}),
		OnEvent: func(event runtime.Event) {
			mu.Lock()
			events = append(events, event)
			mu.Unlock()
			for _, observe := range observers {
				observe(event)
			}
		},
	})
	if err != nil {
		t.Fatalf("open interactive Session with configured OpenCode connection: %v", err)
	}
	t.Cleanup(func() { _ = wiring.Close() })
	return wiring, rotation, func() []runtime.Event {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(events)
	}
}

func openCodeRuntimeSettings(binding config.ConnectionID) config.Settings {
	return config.Settings{
		Connection:      config.SingleConnection(binding),
		ConnectionOrder: []config.ConnectionID{"go", "console", "outside"},
		Connections: map[config.ConnectionID]config.ProviderConnection{
			"go":      {Protocol: opencodeGo, EnvironmentVariable: textutil.Value(opencodeEnv)},
			"console": {Protocol: opencodeConsole, EnvironmentVariable: textutil.Value(opencodeEnv)},
			"outside": {Protocol: config.ConnectionResponses, Endpoint: textutil.Value("https://outside.invalid/v1")},
		},
		ProviderIdentifier: opencodeAgentName,
		Model:              opencodeModel,
		ModelContextWindow: 200000,
		ModelVerbosity:     config.ModelVerbosityHigh,
		CompactionMode:     config.CompactionModeLocal,
		Reviewer:           config.ReviewerSettings{Frequency: "off"},
		Timeouts:           config.Timeouts{ModelRequestSeconds: 5},
		Shell:              config.ShellSettings{PostprocessingMode: config.ShellPostprocessingModeBuiltin},
	}
}

func openCodeLookup(name string) (string, bool) { return opencodeBearer, name == opencodeEnv }

func TestOpenCodeDispatchKeepsCredentialAndDestinationInSyncAfterEdit(t *testing.T) {
	const (
		otherEnv     = "KENT_TEST_OPENCODE_REPLACEMENT_KEY"
		otherBearer  = "synthetic-bearer-rotated-657c1e19"
		genericBase  = "/fixture/v1"
		changedBase  = "/changed/v1"
		genericRoute = genericBase + "/responses"
	)
	for _, tc := range []struct {
		name        string
		from        config.ConnectionProtocol
		to          config.ConnectionProtocol
		initialPath string
	}{
		{"go-key-reference", config.ConnectionOpenCodeGo, config.ConnectionOpenCodeGo, goResponses},
		{"console-key-reference", config.ConnectionOpenCodeConsole, config.ConnectionOpenCodeConsole, consoleResponses},
		{"console-to-go", config.ConnectionOpenCodeConsole, config.ConnectionOpenCodeGo, consoleResponses},
		{"generic-to-go", config.ConnectionResponses, config.ConnectionOpenCodeGo, genericRoute},
		{"generic-endpoint", config.ConnectionResponses, config.ConnectionResponses, genericRoute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const binding config.ConnectionID = "active"
			settings := openCodeRuntimeSettings(binding)
			settings.ConnectionOrder = []config.ConnectionID{binding}
			initial := config.ProviderConnection{Protocol: tc.from, EnvironmentVariable: textutil.Value(opencodeEnv)}
			if tc.from == config.ConnectionResponses {
				initial.Endpoint = textutil.Value("https://opencode.ai" + genericBase)
			}
			settings.Connections = map[config.ConnectionID]config.ProviderConnection{binding: initial}
			updated := config.ProviderConnection{Protocol: tc.to, EnvironmentVariable: textutil.Value(otherEnv)}
			if tc.to == config.ConnectionResponses {
				updated.Endpoint = textutil.Value("https://opencode.ai" + changedBase)
			}
			captured := captureOpenCodeResponses(t, func(w http.ResponseWriter, _ capturedOpenCodeRequest, index int) {
				if index == 0 {
					writeOpenCodeToolResponse(w)
					return
				}
				blackbox.WriteCompletedResponseStream(w, "Completed after the tool.", 1, 1)
			}, genericRoute, changedBase+"/responses")
			store := newOpenCodeSession(t, binding)
			var edited atomic.Bool
			wiring, rotation, _ := openCodeRuntime(t, store, settings, config.ConnectionSelection{binding}, 5*time.Minute,
				func(name string) (string, bool) {
					if name == otherEnv {
						return otherBearer, true
					}
					return openCodeLookup(name)
				}, func(event runtime.Event) {
					if event.Kind != runtime.EventToolCallStarted || !edited.CompareAndSwap(false, true) {
						return
					}
					replacement := settings
					replacement.Connections = map[config.ConnectionID]config.ProviderConnection{binding: updated}
					testsetup.WriteProviderSettings(t, filepath.Join(store.Meta().WorkspaceRoot, "server-config"), replacement)
				})
			err := openCodeSubmit(t, wiring.Engine)
			requests := captured()
			if len(requests) == 0 || requests[0].path != tc.initialPath || requests[0].authorization != "Bearer "+opencodeBearer {
				t.Fatal("the initial request did not use the original destination and key")
			}
			if marker, readErr := os.ReadFile(filepath.Join(store.Meta().WorkspaceRoot, "opencode-marker")); !edited.Load() || readErr != nil || string(marker) != "x" {
				t.Fatal("the fixture did not edit the connection while executing its single tool call")
			}
			reopened := reopenOpenCodeStore(t, store)
			if bound := reopened.Meta().ConnectionID; bound == nil || *bound != binding || rotation.CoolingDown(binding) {
				t.Fatal("editing the connection changed the Session binding or cooldown")
			}
			if tc.from != tc.to || tc.from == config.ConnectionResponses {
				var authFailure *llmerrors.AuthError
				if !errors.As(err, &authFailure) || len(requests) != 1 {
					t.Errorf("changing the destination should stop the continuation locally: failure type %T, provider attempts %d", err, len(requests))
				}
				return
			}
			if err != nil || len(requests) != 2 {
				t.Fatalf("editing only the key reference: failure type %T, provider attempts %d", err, len(requests))
			}
			assertOpenCodeDispatch(t, requests[1], tc.initialPath, store.Meta().SessionID, opencodeModel, false)
			assertOpenCodeToolOutput(t, requests[1])
			if requests[1].authorization != "Bearer "+otherBearer {
				t.Error("the continuation did not use the updated key reference")
			}
		})
	}
}

func newOpenCodeSession(t *testing.T, binding config.ConnectionID) *session.Store {
	t.Helper()
	store := newRuntimeWireSessionWithPersistence(t, t.TempDir(), "opencode", runtimeWireFilePersistence)
	if err := store.SetConnectionID(binding); err != nil {
		t.Fatal(err)
	}
	return store
}

func openCodeSubmit(t *testing.T, engine *runtime.Engine) error {
	t.Helper()
	_, err := engine.SubmitUserMessage(t.Context(), opencodeTurn)
	awaitRuntimeWireReviewer(t, engine, 5*time.Second, 5*time.Millisecond)
	return err
}

func reopenOpenCodeStore(t *testing.T, store *session.Store) *session.Store {
	t.Helper()
	reopened, err := session.Open(store.Dir(), runtimeWireFilePersistence.Options()...)
	if err != nil {
		t.Fatal(err)
	}
	return reopened
}

func openCodeTranscript(t *testing.T, store *session.Store) []*transcriptpb.CommittedRow {
	t.Helper()
	page, err := runtime.TranscriptNewestSegmentPageFromEventLog(materializedRuntimeWireEventLog(t, store), config.CacheWarningModeDefault)
	if err != nil {
		t.Fatal(err)
	}
	segment := runtimeview.PrepareTranscriptSegment(page)
	tail, err := segment.Tail(nil)
	if err != nil {
		t.Fatal(err)
	}
	wirePage, err := segment.Page(store.Meta().SessionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	hydration, err := runtimeview.TranscriptHydrationFromSnapshotChecked(runtime.TranscriptHydrationSnapshot{}, tail)
	if err != nil {
		t.Fatal(err)
	}
	// Supply the required idle Session context around the reopened transcript.
	hydration.SessionIdentity = &transcriptpb.SessionIdentity{
		SessionId: store.Meta().SessionID,
		Category:  projectpb.SessionCategory_SESSION_CATEGORY_MAIN,
	}
	hydration.SessionStatus = &transcriptpb.SessionStatus{
		ReviewerFrequency: "off", ThinkingLevel: "medium", CompactionMode: "local",
	}
	hydration.RuntimeReadModelUpdate = &runtimepb.ReadModelUpdate{
		Version: &runtimepb.ReadModelVersion{Epoch: "reopen-fixture", Generation: 1, Sequence: 1},
		Activity: &runtimepb.Activity{
			State:          runtimepb.ActivityState_RUNTIME_ACTIVITY_REGISTERED_IDLE,
			Reviewer:       runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE,
			QueueAccepting: true,
		},
	}
	hydrationMessage := &transcriptpb.Message{
		Sequence: 1, Event: &transcriptpb.Event{Payload: &transcriptpb.Event_Hydration{Hydration: hydration}},
	}
	pageResult := &transcriptpb.PageResult{Outcome: &transcriptpb.PageResult_Success{
		Success: &transcriptpb.PageSuccess{Transcript: wirePage},
	}}
	for _, wire := range []struct {
		name    string
		payload proto.Message
	}{{"hydration notification", hydrationMessage}, {"transcript page", pageResult}} {
		encoded, err := protoapi.Encode(wire.payload)
		if err != nil {
			t.Errorf("encode reopened %s: %v", wire.name, err)
		}
		if bytes.Contains(encoded, []byte(opencodeBearer)) {
			t.Errorf("reopened %s disclosed the synthetic bearer", wire.name)
		}
	}
	if len(tail.Entries) != len(wirePage.Entries) {
		t.Fatal("hydration and transcript page returned different row counts")
	}
	for i, entry := range tail.Entries {
		if !proto.Equal(entry, wirePage.Entries[i]) {
			t.Errorf("hydration and page row %d differ", i)
		}
	}
	return tail.Entries
}

func openCodeLiveTranscript(t *testing.T, events []runtime.Event) (rows []*transcriptpb.CommittedRow, completedSteps []string) {
	t.Helper()
	for _, event := range openCodeLiveEvents(t, events) {
		if step := event.GetStepState(); step.GetIsAgentTurnFinish() && step.GetFailure() == nil {
			completedSteps = append(completedSteps, step.GetStepId())
		}
		if row := event.GetCommittedRow(); row != nil {
			if row.GetReviewerError() != nil {
				message := &transcriptpb.Message{Sequence: 2, Event: event}
				encoded, err := protoapi.Encode(message)
				if err != nil {
					t.Errorf("encode live Reviewer notification: %v", err)
				}
				if bytes.Contains(encoded, []byte(opencodeBearer)) {
					t.Error("live Reviewer notification disclosed the synthetic bearer")
				}
			}
			rows = append(rows, row)
		}
	}
	return rows, completedSteps
}

func openCodeLiveEvents(t *testing.T, events []runtime.Event) []*transcriptpb.Event {
	t.Helper()
	var result []*transcriptpb.Event
	for _, event := range events {
		messages, err := runtimeview.PrepareTranscriptEvent(event).Messages(nil)
		if err != nil {
			t.Fatal(err)
		}
		result = append(result, messages...)
	}
	return result
}

func assertOpenCodeDispatch(t *testing.T, got capturedOpenCodeRequest, route, sessionID, model string, reviewer bool) {
	t.Helper()
	if got.path != route || got.sessionID != sessionID || got.model != model || got.reviewer != reviewer || !got.stream {
		t.Errorf("provider request route=%s session=%q model=%q reviewer=%t stream=%t; want %s %q %q %t true",
			got.path, got.sessionID, got.model, got.reviewer, got.stream, route, sessionID, model, reviewer)
	}
	if id, version, ok := strings.Cut(got.userAgent, "/"); !ok || id != opencodeAgentName || version == "" {
		t.Errorf("provider User-Agent = %q; expected configured Kent identifier and version", got.userAgent)
	}
	for _, tool := range got.tools {
		if tool.Type != "function" {
			t.Errorf("OpenCode request supplied non-function tool %q", tool.Type)
		}
	}
}

func writeOpenCodeToolResponse(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	reasoning := `{"type":"reasoning","id":` + strconv.Quote(opencodeReasoningID) +
		`,"summary":[{"type":"summary_text","text":"Prepare the tool call."}],"content":[{"type":"reasoning_text","text":` +
		strconv.Quote(opencodeReasoningText) + `}]}`
	item := `{"type":"function_call","id":"fc_opencode_fixture","call_id":"` + opencodeToolID +
		`","name":"exec_command","arguments":"{\"cmd\":\"test -z \\\"${` + opencodeEnv + `+present}\\\" && printf x >> opencode-marker && printf ` + opencodeToolVal + `\",\"shell\":\"/bin/sh\",\"login\":false}"}`
	_, _ = w.Write([]byte("data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":" + reasoning + "}\n\n" +
		"data: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":" + item + "}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"open-code-tool\",\"output\":[" + reasoning + "," + item + "]}}\n\n" +
		"data: [DONE]\n\n"))
}

func assertOpenCodeVerbatimReasoning(t *testing.T, got capturedOpenCodeRequest, stage string) {
	t.Helper()
	want := []any{map[string]any{"type": "reasoning_text", "text": opencodeReasoningText}}
	var count int
	for _, item := range got.input {
		if item["type"] != "reasoning" || item["id"] != opencodeReasoningID {
			continue
		}
		count++
		if !reflect.DeepEqual(item["content"], want) {
			t.Errorf("%s: reasoning content = %#v, want exact provider reasoning %#v", stage, item["content"], want)
		}
	}
	if count != 1 {
		t.Errorf("%s: reasoning item %s appears %d times, want one", stage, opencodeReasoningID, count)
	}
}

func assertOpenCodeToolOutput(t *testing.T, got capturedOpenCodeRequest) {
	t.Helper()
	var n int
	for _, item := range got.input {
		if item["type"] != "function_call_output" || item["call_id"] != opencodeToolID {
			continue
		}
		n++
		output, ok := item["output"].(string)
		if !ok || !slices.Contains(strings.Split(output, "\n"), opencodeToolVal) ||
			strings.Contains(output, opencodeBearer) {
			t.Error("function_call_output lost the completed tool value or disclosed the bearer")
		}
	}
	if n != 1 {
		t.Errorf("function_call_output matching tool %s = %d, want one", opencodeToolID, n)
	}
}

func writeOpenCodeRefusal(w http.ResponseWriter, status int, body, retry string) {
	w.Header().Set("Content-Type", "application/json")
	if retry != "" {
		w.Header().Set("Retry-After", retry)
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func TestOpenCodeInteractiveResponsesCarrySessionIdentityForMainAndReviewer(t *testing.T) {
	for _, mode := range []struct {
		id   config.ConnectionID
		path string
	}{{"go", goResponses}, {"console", consoleResponses}} {
		t.Run(string(mode.id), func(t *testing.T) {
			captured := installOpenCodeResponsesFixture(t, func(w http.ResponseWriter, req capturedOpenCodeRequest, i int) {
				switch {
				case req.reviewer:
					blackbox.WriteCompletedResponseStream(w, `{"suggestions":[]}`, 1, 1)
				case i == 0:
					writeOpenCodeToolResponse(w)
				default:
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"Completed \"}\n\n"))
					blackbox.WriteCompletedResponseStream(w, "Completed turn.", 1, 1)
				}
			})
			settings := openCodeRuntimeSettings(mode.id)
			settings.Reviewer = config.ReviewerSettings{Frequency: "all", Model: opencodeReviewer, TimeoutSeconds: 5}
			store := newOpenCodeSession(t, mode.id)
			sessionID := store.Meta().SessionID
			members := config.ConnectionSelection{mode.id}
			wiring, _, events := openCodeRuntime(t, store, settings, members, 5*time.Minute, openCodeLookup)
			if err := openCodeSubmit(t, wiring.Engine); err != nil {
				t.Fatal(err)
			}
			if err := openCodeSubmit(t, wiring.Engine); err != nil {
				t.Fatal(err)
			}
			if err := wiring.Close(); err != nil {
				t.Fatal(err)
			}
			reopened := reopenOpenCodeStore(t, store)
			resumed, _, _ := openCodeRuntime(t, reopened, settings, members, 5*time.Minute, openCodeLookup)
			if err := openCodeSubmit(t, resumed.Engine); err != nil {
				t.Fatal(err)
			}
			newStore := newOpenCodeSession(t, mode.id)
			if newStore.Meta().SessionID == sessionID {
				t.Fatal("new Session reused the previous UUID")
			}
			fresh, _, _ := openCodeRuntime(t, newStore, settings, members, 5*time.Minute, openCodeLookup)
			if err := openCodeSubmit(t, fresh.Engine); err != nil {
				t.Fatal(err)
			}
			requests := captured()
			if len(requests) != 9 {
				t.Fatalf("provider requests = %d, want 5 main requests and 4 Reviewer requests", len(requests))
			}
			var reviewers int
			var continuations []capturedOpenCodeRequest
			for i, req := range requests {
				id, model := sessionID, opencodeModel
				if i >= len(requests)-2 {
					id = newStore.Meta().SessionID
				}
				if req.reviewer {
					reviewers++
					model = opencodeReviewer
				} else if i > 0 && id == sessionID {
					continuations = append(continuations, req)
				}
				assertOpenCodeDispatch(t, req, mode.path, id, model, req.reviewer)
			}
			if reviewers != 4 {
				t.Errorf("Reviewer requests = %d, want 4", reviewers)
			}
			if !slices.ContainsFunc(requests[0].tools, func(tool struct {
				Type string `json:"type"`
				Name string `json:"name"`
			}) bool {
				return tool.Name == string(toolspec.ToolExecCommand)
			}) {
				t.Error("main request lacked exec_command in its ordinary function tools")
			}
			if !slices.ContainsFunc(events(), func(event runtime.Event) bool {
				return event.Kind == runtime.EventAssistantDelta && event.AssistantDelta != ""
			}) {
				t.Error("main assistant SSE delta was not delivered to the Session")
			}
			if len(continuations) != 3 {
				t.Fatalf("main requests after tool = %d, want continuation, next turn, and resume", len(continuations))
			}
			for i, stage := range []string{"tool continuation", "next turn", "resume"} {
				assertOpenCodeVerbatimReasoning(t, continuations[i], stage)
			}
			assertOpenCodeToolOutput(t, continuations[0])
			if binding := reopened.Meta().ConnectionID; binding == nil || *binding != mode.id {
				t.Errorf("resumed session binding = %v, want %s", binding, mode.id)
			}
		})
	}
}

func TestOpenCodeUsageFallbackReplaysFailedRequestWithCompletedTool(t *testing.T) {
	t.Setenv(opencodeEnv, opencodeBearer)
	const firstTurn = "Run a safe tool before answering."
	const nextTurn = "Continue the same conversation on Console."
	const resumeTurn = "Continue the restored conversation."
	const fallbackAnswer = "Completed on Console."
	const nextAnswer = "Still on Console."
	captured := installOpenCodeResponsesFixture(t, func(w http.ResponseWriter, req capturedOpenCodeRequest, i int) {
		switch i {
		case 0:
			writeOpenCodeToolResponse(w)
		case 1:
			writeOpenCodeRefusal(w, http.StatusTooManyRequests, goLimitError, "120")
		case 2:
			blackbox.WriteCompletedResponseStream(w, fallbackAnswer, 1, 1)
		default:
			blackbox.WriteCompletedResponseStream(w, nextAnswer, 1, 1)
		}
	})
	store := newOpenCodeSession(t, "go")
	members := config.ConnectionSelection{"go", "console"}
	wiring, rotation, _ := openCodeRuntime(t, store, openCodeRuntimeSettings("go"), members, 5*time.Minute, openCodeLookup)
	if _, err := wiring.Engine.SubmitUserMessage(t.Context(), firstTurn); err != nil {
		t.Fatal(err)
	}
	requests := captured()
	if len(requests) != 3 {
		t.Fatalf("provider requests = %d, want tool, refused continuation, then its replay", len(requests))
	}
	for i, req := range requests {
		assertOpenCodeDispatch(t, req, []string{goResponses, goResponses, consoleResponses}[i], store.Meta().SessionID, opencodeModel, false)
	}
	assertOpenCodeToolOutput(t, requests[1])
	assertOpenCodeToolOutput(t, requests[2])
	assertOpenCodeVerbatimReasoning(t, requests[1], "Go tool continuation")
	assertOpenCodeVerbatimReasoning(t, requests[2], "Console retry")
	if !reflect.DeepEqual(requests[1].input, requests[2].input) {
		t.Error("Console retry changed the already prepared request input")
	}
	first := slices.IndexFunc(requests[1].input, openCodeMessage("user", firstTurn))
	if first < 0 ||
		!slices.ContainsFunc(requests[1].input[first:], func(item map[string]any) bool {
			arguments, ok := item["arguments"].(string)
			return item["type"] == "function_call" && item["call_id"] == opencodeToolID && ok && json.Valid([]byte(arguments))
		}) {
		t.Fatal("refused continuation lacked the user message or tool arguments")
	}
	if _, err := wiring.Engine.SubmitUserMessage(t.Context(), nextTurn); err != nil {
		t.Fatal(err)
	}
	if err := wiring.Close(); err != nil {
		t.Fatal(err)
	}
	if contents, err := os.ReadFile(filepath.Join(store.Meta().WorkspaceRoot, "opencode-marker")); err != nil || string(contents) != "x" {
		t.Fatalf("tool side effect = %q, %v; want exactly one execution in a credential-free environment", contents, err)
	}
	reopened := reopenOpenCodeStore(t, store)
	if got := reopened.Meta().ConnectionID; got == nil || *got != "console" || !rotation.CoolingDown("go") {
		t.Errorf("saved binding = %v; Go cooling down = %t", got, rotation.CoolingDown("go"))
	}
	replacement := openCodeReplacement(t, openCodeTranscript(t, reopened))
	if replacement.GetPreviousId() != "go" || replacement.GetCurrentId() != "console" {
		t.Errorf("saved switch notice = %v", replacement)
	}
	assertOpenCodeGoRefusal(t, replacement.GetProviderRefusal())
	resumed, _, _ := openCodeRuntime(t, reopened, openCodeRuntimeSettings("console"), members, 5*time.Minute, openCodeLookup)
	if _, err := resumed.Engine.SubmitUserMessage(t.Context(), resumeTurn); err != nil {
		t.Fatal(err)
	}
	requests = captured()
	if len(requests) != 5 {
		t.Fatalf("provider requests after next turn and resume = %d, want five", len(requests))
	}
	prior := requests[2].input[first:]
	for _, step := range []struct {
		index              int
		stage              string
		previous, nextUser string
	}{{3, "next turn after fallback", fallbackAnswer, nextTurn}, {4, "resume after fallback", nextAnswer, resumeTurn}} {
		req := requests[step.index]
		assertOpenCodeDispatch(t, req, consoleResponses, store.Meta().SessionID, opencodeModel, false)
		assertOpenCodeVerbatimReasoning(t, req, step.stage)
		start := slices.IndexFunc(req.input, openCodeMessage("user", firstTurn))
		if start < 0 || len(req.input)-start < len(prior) || !reflect.DeepEqual(prior, req.input[start:start+len(prior)]) {
			t.Fatalf("request %d lost or changed retained conversation", step.index)
		}
		remaining := req.input[start+len(prior):]
		assistant := slices.IndexFunc(remaining, openCodeMessage("assistant", step.previous))
		if assistant < 0 || !slices.ContainsFunc(remaining[assistant+1:], openCodeMessage("user", step.nextUser)) {
			t.Fatalf("request %d lost the previous answer or the next user message", step.index)
		}
		prior = req.input[start:]
	}
	assertOpenCodeSecretExcluded(t, store.Meta().WorkspaceRoot)
}

func openCodeMessage(role, text string) func(map[string]any) bool {
	return func(item map[string]any) bool {
		if item["type"] != "message" || item["role"] != role {
			return false
		}
		content, ok := item["content"].([]any)
		return ok && slices.ContainsFunc(content, func(part any) bool {
			entry, ok := part.(map[string]any)
			return ok && entry["text"] == text
		})
	}
}

func TestOpenCodeFallbackPreservesRefusalWhenRetainedContextBlocksReplacement(t *testing.T) {
	const candidateHost = "candidate.invalid"
	captured := installOpenCodeResponsesFixture(t, func(w http.ResponseWriter, _ capturedOpenCodeRequest, _ int) {
		writeOpenCodeRefusal(w, http.StatusTooManyRequests, goLimitError, "120")
	})
	gotGo := http.DefaultTransport
	var candidateRequests atomic.Int32
	http.DefaultTransport = httpclient.RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() == candidateHost {
			candidateRequests.Add(1)
			return nil, errors.New("incompatible candidate must not receive retained context")
		}
		return gotGo.RoundTrip(req)
	})
	t.Cleanup(func() { http.DefaultTransport = gotGo })
	store := newOpenCodeSession(t, "go")
	checkpoint := seedOpenCodeResponsesCheckpoint(t, store)
	settings := openCodeRuntimeSettings("go")
	settings.Connections["incompatible"] = config.ProviderConnection{
		Protocol:     config.ConnectionResponses,
		Endpoint:     textutil.Value("https://" + candidateHost + "/v1"),
		Capabilities: config.ProviderCapabilitiesOverride{ProviderID: "incompatible"},
	}
	settings.ConnectionOrder = append(settings.ConnectionOrder, "incompatible")
	wiring, rotation, _ := openCodeRuntime(t, store, settings, config.ConnectionSelection{"go", "incompatible"}, 5*time.Minute, openCodeLookup)
	err := openCodeSubmit(t, wiring.Engine)
	var incompatibility *llm.RetainedContextCompatibilityError
	var original *llmerrors.ProviderAPIError
	if !errors.As(err, &incompatibility) || incompatibility.ItemType != llm.ResponseItemTypeCompaction ||
		!errors.As(err, &original) || !llmerrors.HasHTTPStatus(original, http.StatusTooManyRequests) ||
		!llmerrors.IsUsageExhaustionError(original) || original.ConnectionID == nil || *original.ConnectionID != "go" {
		t.Errorf("terminal error lost the original Go quota refusal or the replacement incompatibility: %v", err)
	}
	requests := captured()
	if len(requests) != 1 || candidateRequests.Load() != 0 ||
		!slices.ContainsFunc(requests[0].input, func(item map[string]any) bool {
			return item["type"] == "compaction" && item["encrypted_content"] == checkpoint
		}) {
		t.Fatalf("checkpoint dispatch: original attempts=%d, incompatible candidate attempts=%d", len(requests), candidateRequests.Load())
	}
	assertOpenCodeDispatch(t, requests[0], goResponses, store.Meta().SessionID, opencodeModel, false)
	reopened := reopenOpenCodeStore(t, store)
	rows := openCodeTranscript(t, reopened)
	if bound := reopened.Meta().ConnectionID; bound == nil || *bound != "go" || openCodeReplacement(t, rows) != nil ||
		!rotation.CoolingDown("go") || rotation.CoolingDown("incompatible") {
		t.Errorf("incompatible selection changed binding or cooldown: binding=%v, Go=%t, candidate=%t",
			bound, rotation.CoolingDown("go"), rotation.CoolingDown("incompatible"))
	}
	refusals := openCodeProviderRefusals(rows)
	if len(refusals) != 1 {
		t.Fatalf("terminal Go refusal facts = %v, want the original refusal", refusals)
	}
	assertOpenCodeGoRefusal(t, refusals[0])
}

func seedOpenCodeResponsesCheckpoint(t *testing.T, store *session.Store) string {
	t.Helper()
	const checkpoint = "opaque-fixture-checkpoint"
	writer := materializedRuntimeWireEventLog(t, store).BorrowTranscriptWriter()
	defer writer.Release()
	stepID := uuid.NewString()
	_, receipt, err := writer.AppendHistoryReplacement(&stepID, session.HistoryReplacementRecord{
		Engine: string(session.CompactionEngineRemote), Mode: session.CompactionModeManual,
		Items: []session.ProviderHistoryItem{{
			Type:             session.ProviderHistoryItemTypeCompaction,
			Raw:              json.RawMessage(`{"type":"compaction","encrypted_content":"` + checkpoint + `"}`),
			EncryptedContent: textutil.Value(checkpoint),
		}},
	})
	if err != nil || !receipt.Committed {
		t.Fatalf("persist active Responses checkpoint: %v, %v", receipt, err)
	}
	return checkpoint
}

func openCodeReplacement(t *testing.T, rows []*transcriptpb.CommittedRow) *transcriptpb.ConnectionReplacement {
	t.Helper()
	var result *transcriptpb.ConnectionReplacement
	for _, row := range rows {
		if replacement := row.GetNotice().GetConnectionFallback(); replacement != nil {
			if result != nil {
				t.Fatal("transcript contained multiple switch notices")
			}
			result = replacement
		}
	}
	return result
}

func assertOpenCodeGoRefusal(t *testing.T, got *transcriptpb.ProviderRefusalFacts) {
	t.Helper()
	if got.GetConnectionId() != "go" || got.GetReason() != refusalGoQuota ||
		got.GetWindow() != authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_FIVE_HOURS ||
		got.GetRetryAfter() == nil || got.GetRetryAfter().AsDuration() != 120*time.Second || got.GetResetAt() != nil {
		t.Errorf("Go refusal = %v; expected Go exhaustion for five hours, Retry-After 120s and no reported reset", got)
	}
}

func assertOpenCodeSecretExcluded(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), opencodeBearer) {
			t.Errorf("synthetic API key present in persisted artifact %s", filepath.Base(path))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Keep error assertions pinned to the Session's public runtime and transcript boundaries.
func openCodeStepFailures(t *testing.T, events []runtime.Event) []*transcriptpb.StepFailure {
	t.Helper()
	return openCodeLiveFailures(t, openCodeLiveEvents(t, events))
}

func openCodeLiveFailures(t *testing.T, events []*transcriptpb.Event) []*transcriptpb.StepFailure {
	t.Helper()
	var result []*transcriptpb.StepFailure
	for _, message := range events {
		encoded, err := proto.Marshal(message)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(encoded, []byte(opencodeBearer)) {
			t.Error("a live RPC transcript event disclosed the synthetic bearer")
		}
		failure := message.GetStepState().GetFailure()
		if failure == nil {
			continue
		}
		if failure.GetSignIn() != nil {
			t.Error("OpenCode failure requested OAuth sign-in")
		}
		result = append(result, failure)
	}
	return result
}

func openCodeProviderRefusals(rows []*transcriptpb.CommittedRow) []*transcriptpb.ProviderRefusalFacts {
	var result []*transcriptpb.ProviderRefusalFacts
	for _, row := range rows {
		if notice := row.GetNotice(); notice != nil {
			if single := notice.GetProviderRefusal(); single != nil {
				result = append(result, single)
			}
			result = append(result, notice.GetConnectionsUnavailable().GetProviderRefusals()...)
		}
	}
	return result
}

func TestOpenCodeGenerationKeyFailuresDoNotSwitchOrSignIn(t *testing.T) {
	for _, mode := range []config.ConnectionID{"go", "console"} {
		for _, test := range []struct {
			name    string
			key     string
			present bool
			want    transcriptpb.ProviderRefusalReason
		}{
			{"missing-key", "", false, refusalNoKey},
			{"empty-key", "", true, refusalNoKey},
			{"provider-rejects-key", opencodeBearer, true, refusalBadKey},
		} {
			t.Run(string(mode)+"/"+test.name, func(t *testing.T) {
				captured := installOpenCodeResponsesFixture(t, func(w http.ResponseWriter, _ capturedOpenCodeRequest, _ int) {
					writeOpenCodeRefusal(w, http.StatusUnauthorized,
						`{"type":"error","error":{"type":"authentication_error","message":"`+opencodeBearer+`"}}`, "")
				})
				store := newOpenCodeSession(t, mode)
				settings := openCodeRuntimeSettings(mode)
				settings.Debug = true
				logs := openCodeDebugLog(t)
				wiring, rotation, events := openCodeRuntime(t, store, settings, config.ConnectionSelection{"go", "console"}, 5*time.Minute,
					func(name string) (string, bool) { return test.key, test.present && name == opencodeEnv })
				err := openCodeSubmit(t, wiring.Engine)
				bound := reopenOpenCodeStore(t, store).Meta().ConnectionID
				if err == nil || bound == nil || *bound != mode || rotation.CoolingDown(mode) {
					t.Fatalf("credential refusal outcome: error=%T binding=%v cooling=%t", err, bound, rotation.CoolingDown(mode))
				}
				if strings.Contains(err.Error(), opencodeBearer) {
					t.Error("the returned error disclosed the synthetic bearer")
				}
				var authFailure *llmerrors.AuthError
				var apiFailure *llmerrors.ProviderAPIError
				wantCalls := 0
				if test.want == refusalNoKey {
					if !errors.As(err, &authFailure) || errors.As(err, &apiFailure) {
						t.Errorf("missing key failure = %T, want local AuthError", err)
					}
				} else {
					wantCalls = 1
					if !errors.As(err, &apiFailure) || !llmerrors.HasHTTPStatus(apiFailure, http.StatusUnauthorized) {
						t.Errorf("rejected key failure = %T, want dispatched 401 ProviderAPIError", err)
					} else if strings.Contains(apiFailure.Message, opencodeBearer) || strings.Contains(apiFailure.Raw, opencodeBearer) {
						t.Error("the structured provider error disclosed the synthetic bearer")
					}
				}
				if got := captured(); len(got) != wantCalls {
					t.Errorf("generation attempts = %d, want %d", len(got), wantCalls)
				}
				failures := openCodeStepFailures(t, events())
				if len(failures) != 1 {
					t.Fatalf("failed live steps = %d, want one", len(failures))
				}
				live := failures[0].GetApiKeyRefusal()
				rows := openCodeTranscript(t, reopenOpenCodeStore(t, store))
				refusals := openCodeProviderRefusals(rows)
				if live.GetReason() != test.want || live.GetConnectionId() != string(mode) ||
					len(refusals) != 1 || !proto.Equal(refusals[0], live) || openCodeReplacement(t, rows) != nil {
					t.Errorf("live refusal = %v; persisted reasons = %v", live, refusals)
				}
				if test.want == refusalNoKey && (live.GetApiKeyEnvironment().GetEnvironmentVariable() != opencodeEnv ||
					live.GetApiKeyEnvironment().GetEnvFile() != filepath.Join(store.Meta().WorkspaceRoot, "server-config", ".env")) {
					t.Error("live missing-key facts did not identify the server-side variable and .env path")
				}
				if err := wiring.Close(); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(logs.Name())
				if err != nil {
					t.Fatal(err)
				}
				attempts := readOpenCodeCredentialAttemptLog(t, data, store.Meta().SessionID, mode)
				if len(attempts) != wantCalls {
					t.Errorf("finished OpenCode provider attempts in debug log = %d, want %d", len(attempts), wantCalls)
				}
				for _, attempt := range attempts {
					if attempt.HTTPStatus == nil || *attempt.HTTPStatus != http.StatusUnauthorized {
						t.Errorf("finished provider attempt had HTTP status %v, want 401", attempt.HTTPStatus)
					}
				}
				assertOpenCodeSecretExcluded(t, store.Meta().WorkspaceRoot)
			})
		}
	}
}

func openCodeDebugLog(t *testing.T) *os.File {
	t.Helper()
	logs, err := os.CreateTemp(t.TempDir(), "server-attempts-*.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(previousLogger)
		_ = logs.Close()
	})
	return logs
}

type openCodeAttemptLogRecord struct {
	Kind         string              `json:"kind"`
	Outcome      string              `json:"outcome"`
	SessionID    string              `json:"session_id"`
	ConnectionID config.ConnectionID `json:"connection_id"`
	Operation    string              `json:"operation"`
	HTTPStatus   *int                `json:"http_status"`
	RequestID    string              `json:"provider_request_id"`
	ResponseID   string              `json:"response_id"`
	Model        string              `json:"served_model"`
	ServiceTier  string              `json:"served_service_tier"`
}

func readOpenCodeCredentialAttemptLog(t *testing.T, data []byte, sessionID string, mode config.ConnectionID) []openCodeAttemptLogRecord {
	t.Helper()
	if bytes.Contains(data, []byte(opencodeBearer)) {
		t.Error("the server debug log disclosed the synthetic bearer")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	var attempts []openCodeAttemptLogRecord
	for decoder.More() {
		var record openCodeAttemptLogRecord
		if err := decoder.Decode(&record); err != nil {
			t.Fatalf("decode provider attempt log: %T", err)
		}
		if record.SessionID == sessionID && record.ConnectionID == mode && record.Kind == "finished" && record.Operation == "generation" {
			attempts = append(attempts, record)
		}
	}
	return attempts
}

func TestOpenCodeFailedStreamKeepsSyntheticKeyOutOfDiagnostics(t *testing.T) {
	for _, mode := range []config.ConnectionID{"go", "console"} {
		for _, echo := range []bool{false, true} {
			t.Run(string(mode)+"/echo="+strconv.FormatBool(echo), func(t *testing.T) {
				responseID, requestID, model, tier := "fixture-response", "fixture-request", opencodeModel, "default"
				if echo {
					responseID, requestID, model, tier = opencodeBearer, opencodeBearer, opencodeBearer, opencodeBearer
				}
				captured := installOpenCodeResponsesFixture(t, func(w http.ResponseWriter, _ capturedOpenCodeRequest, _ int) {
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("x-request-id", requestID)
					event := `{"type":"response.incomplete","response":{"status":"incomplete","id":` + strconv.Quote(responseID) +
						`,"model":` + strconv.Quote(model) + `,"service_tier":` + strconv.Quote(tier) +
						`,"incomplete_details":{"reason":"content_filter"},"output":[]}}`
					_, _ = w.Write([]byte("event: response.incomplete\ndata: " + event + "\n\n"))
				})
				store := newOpenCodeSession(t, mode)
				settings := openCodeRuntimeSettings(mode)
				settings.Debug = true
				logs := openCodeDebugLog(t)
				wiring, rotation, events := openCodeRuntime(t, store, settings, config.ConnectionSelection{"go", "console"}, 5*time.Minute, openCodeLookup)
				err := openCodeSubmit(t, wiring.Engine)
				var apiFailure *llmerrors.ProviderAPIError
				if !errors.As(err, &apiFailure) || !llmerrors.HasHTTPStatus(apiFailure, http.StatusOK) || apiFailure.ProviderCode != "content_filter" {
					t.Fatalf("failed SSE dispatch = %T, want a structured stream error over HTTP 200", err)
				}
				if strings.Contains(err.Error(), opencodeBearer) || strings.Contains(apiFailure.Message, opencodeBearer) || strings.Contains(apiFailure.Raw, opencodeBearer) {
					t.Error("failed SSE dispatch disclosed the synthetic bearer")
				}
				if len(captured()) != 1 || rotation.CoolingDown(mode) || len(openCodeStepFailures(t, events())) != 1 {
					t.Error("failed SSE dispatch did not produce one terminal Step failure on the selected connection")
				}
				reopened := reopenOpenCodeStore(t, store)
				rows := openCodeTranscript(t, reopened)
				if bound := reopened.Meta().ConnectionID; bound == nil || *bound != mode || openCodeReplacement(t, rows) != nil {
					t.Error("failed SSE dispatch changed the saved connection")
				}
				if err := wiring.Close(); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(logs.Name())
				if err != nil {
					t.Fatal(err)
				}
				attempts := readOpenCodeCredentialAttemptLog(t, data, store.Meta().SessionID, mode)
				if len(attempts) != 1 || attempts[0].Outcome != "failed" || attempts[0].HTTPStatus == nil || *attempts[0].HTTPStatus != http.StatusOK {
					t.Fatalf("debug log recorded %d matching attempts, want one failed HTTP 200 attempt", len(attempts))
				}
				got := attempts[0]
				if !echo && (got.ResponseID != responseID || got.RequestID != requestID || got.Model != model || got.ServiceTier != tier) {
					t.Error("the control stream did not report all four safe diagnostic fields")
				}
				assertOpenCodeSecretExcluded(t, store.Meta().WorkspaceRoot)
			})
		}
	}
}

func writeOpenCodeHostedActionResponse(w http.ResponseWriter, searchID, action string) {
	w.Header().Set("Content-Type", "text/event-stream")
	search := `{"type":"web_search_call","id":` + strconv.Quote(searchID) +
		`,"status":"completed","action":{"type":` + strconv.Quote(action) + `,"query":"fixture"}}`
	message := `{"type":"message","id":"msg_opencode_hosted_fixture","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":` + strconv.Quote(opencodeHostedAnswer) + `}]}`
	_, _ = w.Write([]byte(
		"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":" + search + "}\n\n" +
			"data: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":" + message + "}\n\n" +
			"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"id\":\"resp_opencode_hosted_fixture\",\"output\":[" + search + "," + message + "]}}\n\n" +
			"data: [DONE]\n\n"))
}

func assertOpenCodeCompletedStreamContractError(t *testing.T, err error) {
	t.Helper()
	var failure *llmerrors.ProviderAPIError
	if !errors.As(err, &failure) || failure.Code != llmerrors.UnifiedErrorCodeProviderContract ||
		!llmerrors.HasHTTPStatus(failure, http.StatusOK) {
		t.Errorf("completed SSE returned %T; expected a typed HTTP 200 provider contract failure", err)
	}
	if failure != nil && (strings.Contains(failure.Message, opencodeBearer) || strings.Contains(failure.Raw, opencodeBearer)) {
		t.Error("structured stream finalization error disclosed the synthetic bearer")
	}
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		if strings.Contains(cause.Error(), opencodeBearer) {
			t.Error("returned stream error chain disclosed the synthetic bearer")
			break
		}
	}
}

func TestOpenCodeCompletedStreamContractErrorKeepsSyntheticKeyOutOfDiagnostics(t *testing.T) {
	for _, mode := range []config.ConnectionID{"go", "console"} {
		for _, debug := range []bool{false, true} {
			for _, invalidAction := range []bool{false, true} {
				t.Run(string(mode)+"/debug="+strconv.FormatBool(debug)+"/invalid-action="+strconv.FormatBool(invalidAction), func(t *testing.T) {
					action := "search"
					if invalidAction {
						action = opencodeBearer
					}
					captured := installOpenCodeResponsesFixture(t, func(w http.ResponseWriter, _ capturedOpenCodeRequest, _ int) {
						writeOpenCodeHostedActionResponse(w, opencodeHostedSearch, action)
					})
					store := newOpenCodeSession(t, mode)
					settings := openCodeRuntimeSettings(mode)
					settings.Debug = debug
					logs := openCodeDebugLog(t)
					wiring, rotation, events := openCodeRuntime(t, store, settings, config.ConnectionSelection{"go", "console"}, 5*time.Minute, openCodeLookup)
					err := openCodeSubmit(t, wiring.Engine)
					liveFailures := openCodeStepFailures(t, events())
					wantOutcome := "completed"
					if invalidAction {
						wantOutcome = "failed"
						assertOpenCodeCompletedStreamContractError(t, err)
						if len(liveFailures) != 1 {
							t.Errorf("live failed Steps = %d, want one", len(liveFailures))
						}
					} else if err != nil || len(liveFailures) != 0 {
						t.Errorf("supported action control returned %T and %d failed Steps", err, len(liveFailures))
					}
					requests := captured()
					if len(requests) != 1 || rotation.CoolingDown(mode) {
						t.Fatalf("requests = %d, selected connection in cooldown = %t", len(requests), rotation.CoolingDown(mode))
					}
					route := goResponses
					if mode == "console" {
						route = consoleResponses
					}
					assertOpenCodeDispatch(t, requests[0], route, store.Meta().SessionID, opencodeModel, false)
					if err := wiring.Close(); err != nil {
						t.Fatal(err)
					}
					reopened := reopenOpenCodeStore(t, store)
					rows := openCodeTranscript(t, reopened)
					if bound := reopened.Meta().ConnectionID; bound == nil || *bound != mode || openCodeReplacement(t, rows) != nil {
						t.Error("SSE finalization changed the saved connection")
					}
					if !invalidAction && !slices.ContainsFunc(rows, func(row *transcriptpb.CommittedRow) bool { return row.GetAssistant().GetText() == opencodeHostedAnswer }) {
						t.Error("supported action control lost the final assistant answer")
					}
					data, err := os.ReadFile(logs.Name())
					if err != nil {
						t.Fatal(err)
					}
					attempts := readOpenCodeCredentialAttemptLog(t, data, store.Meta().SessionID, mode)
					if debug {
						if len(attempts) != 1 || attempts[0].Outcome != wantOutcome || attempts[0].HTTPStatus == nil || *attempts[0].HTTPStatus != http.StatusOK {
							t.Errorf("debug log recorded %d matching attempts; want one HTTP 200 attempt with outcome %s", len(attempts), wantOutcome)
						}
					} else if len(attempts) != 0 {
						t.Errorf("debug disabled: got %d debug attempts", len(attempts))
					}
					assertOpenCodeSecretExcluded(t, store.Meta().WorkspaceRoot)
				})
			}
		}
	}
}

func TestOpenCodeFinalizedItemKeepsSyntheticKeyOutOfResumedHistory(t *testing.T) {
	for _, mode := range []struct {
		id   config.ConnectionID
		path string
	}{{"go", goResponses}, {"console", consoleResponses}} {
		for _, echo := range []bool{false, true} {
			t.Run(string(mode.id)+"/echo="+strconv.FormatBool(echo), func(t *testing.T) {
				itemID := opencodeHostedSearch
				if echo {
					itemID += "_" + opencodeBearer
				}
				captured := installOpenCodeResponsesFixture(t, func(w http.ResponseWriter, _ capturedOpenCodeRequest, index int) {
					if index == 0 {
						writeOpenCodeHostedActionResponse(w, itemID, "search")
						return
					}
					blackbox.WriteCompletedResponseStream(w, "Resumed fixture finished.", 1, 1)
				})
				store := newOpenCodeSession(t, mode.id)
				sessionID := store.Meta().SessionID
				settings := openCodeRuntimeSettings(mode.id)
				members := config.ConnectionSelection{"go", "console"}
				wiring, rotation, _ := openCodeRuntime(t, store, settings, members, 5*time.Minute, openCodeLookup)
				err := openCodeSubmit(t, wiring.Engine)
				if echo {
					assertOpenCodeCompletedStreamContractError(t, err)
				} else if err != nil {
					t.Errorf("supported action control returned %T", err)
				}
				if count, cooling := len(captured()), rotation.CoolingDown(mode.id); count != 1 || cooling {
					t.Fatalf("first turn: requests = %d, selected connection in cooldown = %t", count, cooling)
				}
				if err := wiring.Close(); err != nil {
					t.Fatal(err)
				}

				reopened := reopenOpenCodeStore(t, store)
				var savedSearch bool
				for _, item := range openCodeSafeRecentNativeItems(t, reopened) {
					var identity struct {
						Type string `json:"type"`
						ID   string `json:"id"`
					}
					if err := json.Unmarshal(item, &identity); err != nil {
						t.Fatalf("decode persisted native item: %T", err)
					}
					savedSearch = savedSearch || (identity.Type == "web_search_call" && identity.ID == itemID)
				}
				if !echo && !savedSearch {
					t.Error("control hosted action is absent from the reopened Session")
				}

				resumed, _, _ := openCodeRuntime(t, reopened, settings, members, 5*time.Minute, openCodeLookup)
				if err := openCodeSubmit(t, resumed.Engine); err != nil {
					t.Fatalf("turn after reopening returned %T", err)
				}
				requests := captured()
				if len(requests) != 2 {
					t.Fatalf("provider requests = %d, want one per turn", len(requests))
				}
				for _, request := range requests {
					assertOpenCodeDispatch(t, request, mode.path, sessionID, opencodeModel, false)
				}
				input, err := json.Marshal(requests[1].input)
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Contains(input, []byte(opencodeBearer)) {
					t.Error("resumed Responses input contains the synthetic bearer")
				}
				if !echo && !slices.ContainsFunc(requests[1].input, func(item map[string]any) bool {
					return item["type"] == "web_search_call" && item["id"] == itemID
				}) {
					t.Error("control hosted action is absent from the resumed Responses input")
				}
			})
		}
	}
}

func openCodeSafeRecentNativeItems(t *testing.T, store *session.Store) []json.RawMessage {
	t.Helper()
	window, err := materializedRuntimeWireEventLog(t, store).ReadRecentRecords(64)
	if err != nil {
		t.Fatal(err)
	}
	var result []json.RawMessage
	for _, record := range window.Records {
		payload, err := record.Payload()
		if err != nil {
			t.Fatalf("decode reopened Session record: %T", err)
		}
		message, ok := payload.(session.MessageRecord)
		if !ok || message.NativeResponse == nil {
			continue
		}
		// Payload decoded the event codec's byte slices. On disk these items are base64.
		for _, item := range message.NativeResponse.Items {
			if bytes.Contains(item, []byte(opencodeBearer)) {
				t.Error("decoded native item in the reopened Session contains the synthetic bearer")
			}
			result = append(result, json.RawMessage(item))
		}
	}
	return result
}

type openCodeReasoningStreamFrame struct {
	event, text string
}

type openCodeLiveTextFixture struct {
	assistant []string
	reasoning []openCodeReasoningStreamFrame
	summary   string
}

const (
	openCodeSummaryDelta     = "response.reasoning_summary_text.delta"
	openCodeSummaryTextDone  = "response.reasoning_summary_text.done"
	openCodeSummaryPartAdded = "response.reasoning_summary_part.added"
	openCodeSummaryPartDone  = "response.reasoning_summary_part.done"
)

func (fixture openCodeLiveTextFixture) serve(w http.ResponseWriter, r *http.Request, release <-chan struct{}) {
	w.Header().Set("Content-Type", "text/event-stream")
	controller := http.NewResponseController(w)
	sequence := 0
	send := func(kind string, values map[string]any) {
		values["type"] = kind
		values["sequence_number"] = sequence
		sequence++
		data, err := json.Marshal(values)
		if err != nil {
			panic("invalid Responses stream fixture")
		}
		_, _ = w.Write([]byte("data: " + string(data) + "\n\n"))
	}
	summaryPart := func(text string) map[string]any { return map[string]any{"type": "summary_text", "text": text} }
	reasoning := map[string]any{"type": "reasoning", "id": opencodeReasoningID, "status": "in_progress", "summary": []any{}}
	const messageID = "msg_open_code_live"
	message := map[string]any{"type": "message", "id": messageID, "role": "assistant", "phase": "final_answer", "status": "in_progress", "content": []any{}}
	send("response.output_item.added", map[string]any{"item": reasoning, "output_index": 0})
	for _, frame := range fixture.reasoning {
		values := map[string]any{"item_id": opencodeReasoningID, "output_index": 0, "summary_index": 0}
		switch frame.event {
		case openCodeSummaryDelta:
			values["delta"] = frame.text
		case openCodeSummaryTextDone:
			values["text"] = frame.text
		case openCodeSummaryPartAdded, openCodeSummaryPartDone:
			values["part"] = summaryPart(frame.text)
		default:
			panic("unexpected reasoning event in fixture")
		}
		send(frame.event, values)
	}
	send("response.output_item.added", map[string]any{"item": message, "output_index": 1})
	for _, fragment := range fixture.assistant {
		send("response.output_text.delta", map[string]any{"item_id": messageID, "output_index": 1, "content_index": 0, "delta": fragment})
	}
	if release != nil {
		if err := controller.Flush(); err != nil {
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
	}
	reasoning["status"] = "completed"
	reasoning["summary"] = []any{summaryPart(fixture.summary)}
	message["status"] = "completed"
	message["content"] = []any{map[string]any{"type": "output_text", "text": strings.Join(fixture.assistant, ""), "annotations": []any{}}}
	send("response.output_item.done", map[string]any{"item": reasoning, "output_index": 0})
	send("response.output_item.done", map[string]any{"item": message, "output_index": 1})
	send("response.completed", map[string]any{"response": map[string]any{
		"id": "resp_open_code_live", "status": "completed", "output": []any{reasoning, message},
	}})
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
}

func TestOpenCodeLiveTextKeepsSyntheticKeyOutOfTranscript(t *testing.T) {
	const answerStart = "A plain answer arrives while the provider is still generating. "
	const answerEnd = "The rest arrives in another fragment."
	const summaryStart = "A plain reasoning summary is already visible during generation. "
	const summaryEnd = "More reasoning follows."
	safeAnswer := []string{answerStart, answerEnd}
	safeReasoning := []openCodeReasoningStreamFrame{{openCodeSummaryDelta, summaryStart}, {openCodeSummaryDelta, summaryEnd}}
	// Each prefix and suffix is delivered in a separate event belonging to the same source.
	left, right := opencodeBearer[:len(opencodeBearer)/2], opencodeBearer[len(opencodeBearer)/2:]
	for _, mode := range []struct {
		id   config.ConnectionID
		path string
	}{{"go", goResponses}, {"console", consoleResponses}} {
		for _, scenario := range []struct {
			name    string
			clean   bool
			fixture openCodeLiveTextFixture
		}{
			{"clean", true, openCodeLiveTextFixture{safeAnswer, safeReasoning, summaryStart + summaryEnd}},
			{"assistant-delta", false, openCodeLiveTextFixture{[]string{answerStart, opencodeBearer}, safeReasoning, summaryStart + summaryEnd}},
			{"assistant-split-deltas", false, openCodeLiveTextFixture{[]string{answerStart, left, right}, safeReasoning, summaryStart + summaryEnd}},
			{"reasoning-text-delta", false, openCodeLiveTextFixture{safeAnswer, []openCodeReasoningStreamFrame{{openCodeSummaryDelta, opencodeBearer}}, opencodeBearer}},
			{"reasoning-split-deltas", false, openCodeLiveTextFixture{safeAnswer, []openCodeReasoningStreamFrame{{openCodeSummaryDelta, left}, {openCodeSummaryDelta, right}}, opencodeBearer}},
			{"reasoning-text-done", false, openCodeLiveTextFixture{safeAnswer, []openCodeReasoningStreamFrame{{openCodeSummaryDelta, summaryStart}, {openCodeSummaryTextDone, opencodeBearer}}, opencodeBearer}},
			{"reasoning-part-added", false, openCodeLiveTextFixture{safeAnswer, []openCodeReasoningStreamFrame{{openCodeSummaryPartAdded, opencodeBearer}}, opencodeBearer}},
			{"reasoning-part-done", false, openCodeLiveTextFixture{safeAnswer, []openCodeReasoningStreamFrame{{openCodeSummaryPartAdded, summaryStart}, {openCodeSummaryPartDone, opencodeBearer}}, opencodeBearer}},
			{"reasoning-part-then-text", false, openCodeLiveTextFixture{safeAnswer, []openCodeReasoningStreamFrame{{openCodeSummaryPartAdded, left}, {openCodeSummaryDelta, right}}, opencodeBearer}},
		} {
			t.Run(string(mode.id)+"/"+scenario.name, func(t *testing.T) {
				terminal := make(chan struct{})
				release := sync.OnceFunc(func() { close(terminal) })
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if scenario.clean {
						scenario.fixture.serve(w, r, terminal)
						return
					}
					scenario.fixture.serve(w, r, nil)
				}))
				t.Cleanup(server.Close)
				defer release()
				target, err := url.Parse(server.URL)
				if err != nil {
					t.Fatal(err)
				}
				transport := httpclient.NewURLRewriteTransport(target, server.Client().Transport, "")
				captured := captureOpenCodeResponsesTransport(t, func(req *http.Request, _ capturedOpenCodeRequest, _ int) (*http.Response, error) {
					return transport.RoundTrip(req)
				})
				store := newOpenCodeSession(t, mode.id)
				sessionID := store.Meta().SessionID
				settings := openCodeRuntimeSettings(mode.id)
				settings.Debug = true
				logs := openCodeDebugLog(t)
				changed := make(chan struct{}, 1)
				wiring, rotation, events := openCodeRuntime(t, store, settings, config.ConnectionSelection{"go", "console"},
					5*time.Minute, openCodeLookup, func(runtime.Event) {
						select {
						case changed <- struct{}{}:
						default:
						}
					})
				if scenario.clean {
					finished := make(chan error, 1)
					go func() {
						_, err := wiring.Engine.SubmitUserMessage(t.Context(), opencodeTurn)
						finished <- err
					}()
					awaitOpenCodeLiveText(t, changed, events, answerStart+answerEnd, summaryStart+summaryEnd)
					release()
					if err := <-finished; err != nil {
						t.Errorf("clean stream returned %T", err)
					}
				} else {
					assertOpenCodeCompletedStreamContractError(t, openCodeSubmit(t, wiring.Engine))
				}
				requests := captured()
				if len(requests) != 1 || rotation.CoolingDown(mode.id) {
					t.Fatalf("live step: requests = %d, selected connection in cooldown = %t", len(requests), rotation.CoolingDown(mode.id))
				}
				assertOpenCodeDispatch(t, requests[0], mode.path, sessionID, opencodeModel, false)
				assertOpenCodeFixtureBearer(t, requests[0])
				messages := openCodeLiveEvents(t, events())
				failures := openCodeLiveFailures(t, messages)
				// Keep every published prefix, including output subsequently reset by a failed step.
				assertOpenCodeLiveTextSafe(t, messages)
				wantFailures := 1
				if scenario.clean {
					wantFailures = 0
					if !slices.ContainsFunc(messages, func(event *transcriptpb.Event) bool {
						step := event.GetStepState()
						return step.GetIsAgentTurnFinish() && step.GetStatus() == transcriptpb.RunStatus_RUN_STATUS_COMPLETED
					}) {
						t.Error("live Transcript did not report the completed clean turn")
					}
				}
				if len(failures) != wantFailures {
					t.Errorf("live terminal failures = %d, want %d", len(failures), wantFailures)
				}
				if err := wiring.Close(); err != nil {
					t.Fatal(err)
				}
				reopened := reopenOpenCodeStore(t, store)
				rows := openCodeTranscript(t, reopened)
				if scenario.clean && !slices.ContainsFunc(rows, func(row *transcriptpb.CommittedRow) bool {
					return row.GetAssistant().GetText() == answerStart+answerEnd
				}) {
					t.Error("clean response was not committed to the Transcript")
				}
				openCodeSafeRecentNativeItems(t, reopened)
				data, err := os.ReadFile(logs.Name())
				if err != nil {
					t.Fatal(err)
				}
				readOpenCodeCredentialAttemptLog(t, data, sessionID, mode.id)
				assertOpenCodeSecretExcluded(t, store.Meta().WorkspaceRoot)
			})
		}
	}
}

func awaitOpenCodeLiveText(t *testing.T, changed <-chan struct{}, events func() []runtime.Event, answer, summary string) {
	t.Helper()
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	for {
		var assistant *transcriptpb.AssistantDelta
		var reasoning *transcriptpb.ReasoningTraceUpdate
		for _, event := range openCodeLiveEvents(t, events()) {
			if delta := event.GetAssistantDelta(); assistant == nil && delta != nil && delta.GetStreamId() != "" && delta.OutputIndex != nil && *delta.OutputIndex == 1 {
				assistant = delta
			}
			if update := event.GetReasoningTraceUpdate(); update != nil {
				provider := update.GetIdentity().GetProvider()
				if provider.GetItemId() == opencodeReasoningID && provider.SummaryIndex != nil && *provider.SummaryIndex == 0 &&
					update.OutputIndex != nil && *update.OutputIndex == 0 {
					reasoning = update
				}
			}
		}
		if assistant != nil && reasoning != nil {
			if !strings.HasPrefix(answer, assistant.GetDelta()) || !strings.HasPrefix(summary, reasoning.GetText()) {
				t.Error("live assistant or reasoning text differed from the clean response")
			}
			return
		}
		select {
		case <-changed:
		case <-timer.C:
			t.Errorf("before provider completion, live assistant delta received = %t, live reasoning update received = %t", assistant != nil, reasoning != nil)
			return
		}
	}
}

func assertOpenCodeLiveTextSafe(t *testing.T, events []*transcriptpb.Event) {
	t.Helper()
	assistant := make(map[string]string)
	for _, event := range events {
		if delta := event.GetAssistantDelta(); delta != nil {
			stream := delta.GetStreamId()
			assistant[stream] += delta.GetDelta()
			if strings.Contains(assistant[stream], opencodeBearer) {
				t.Error("concatenated live assistant deltas disclosed the synthetic bearer")
			}
		}
		if update := event.GetReasoningTraceUpdate(); update != nil &&
			(strings.Contains(update.GetText(), opencodeBearer) || strings.Contains(update.GetCompactText(), opencodeBearer)) {
			t.Error("a live reasoning trace update disclosed the synthetic bearer")
		}
	}
}

func TestOpenCodeSuccessfulStreamKeepsBillingWithoutEchoedCredential(t *testing.T) {
	const answer = "Balance-paid fixture finished."
	const safeResponseID, safeTier, servedModel = "fixture-paid-response", "default", "fixture-other-model"
	for _, mode := range []config.ConnectionID{"go", "console"} {
		for _, debug := range []bool{false, true} {
			for _, echo := range []bool{false, true} {
				t.Run(string(mode)+"/debug="+strconv.FormatBool(debug)+"/echo="+strconv.FormatBool(echo), func(t *testing.T) {
					responseID, tier, model := safeResponseID, safeTier, servedModel
					if echo {
						responseID, tier, model = "resp-"+opencodeBearer, opencodeBearer, opencodeBearer
					}
					captured := installOpenCodeResponsesFixture(t, func(w http.ResponseWriter, _ capturedOpenCodeRequest, i int) {
						if i == 0 {
							writeOpenCodeToolResponse(w)
							return
						}
						w.Header().Set("Content-Type", "text/event-stream")
						item := `{"type":"message","id":"msg_paid_fixture","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":` + strconv.Quote(answer) + `,"annotations":[]}]}`
						_, _ = w.Write([]byte("data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":" + item + "}\n\n" +
							"data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":" + strconv.Quote(answer) + "}\n\n" +
							"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":" + item + "}\n\n" +
							"data: {\"type\":\"response.completed\",\"response\":{\"id\":" + strconv.Quote(responseID) +
							",\"model\":" + strconv.Quote(model) + ",\"service_tier\":" + strconv.Quote(tier) + ",\"output\":[" + item + "]," +
							"\"usage\":{\"input_tokens\":29,\"output_tokens\":7,\"total_tokens\":36,\"opencode\":{\"billing_source\":\"balance\"}}}}\n\n" +
							"data: [DONE]\n\n"))
					})
					store := newOpenCodeSession(t, mode)
					settings := openCodeRuntimeSettings(mode)
					settings.Debug = debug
					logs := openCodeDebugLog(t)
					wiring, _, events := openCodeRuntime(t, store, settings, config.ConnectionSelection{mode}, 5*time.Minute, openCodeLookup)
					if err := openCodeSubmit(t, wiring.Engine); err != nil {
						t.Fatalf("paid stream failed: %T", err)
					}
					requests := captured()
					if len(requests) != 2 {
						t.Fatalf("tool continuation generated %d requests, want two", len(requests))
					}
					assertOpenCodeToolOutput(t, requests[1])
					var liveAnswer strings.Builder
					runtimeEvents := events()
					for _, event := range runtimeEvents {
						liveAnswer.WriteString(event.AssistantDelta)
					}
					if liveAnswer.String() != answer || len(openCodeStepFailures(t, runtimeEvents)) != 0 {
						t.Error("paid response did not stream to the Session cleanly")
					}
					if err := wiring.Close(); err != nil {
						t.Fatal(err)
					}
					reopened := reopenOpenCodeStore(t, store)
					rows := openCodeTranscript(t, reopened)
					if !slices.ContainsFunc(rows, func(row *transcriptpb.CommittedRow) bool { return row.GetAssistant().GetText() == answer }) {
						t.Error("paid response text is absent after reopening")
					}
					var mismatches []*transcriptpb.ProviderModelMismatch
					for _, row := range rows {
						if mismatch := row.GetNotice().GetProviderModelMismatch(); mismatch != nil {
							mismatches = append(mismatches, mismatch)
						}
					}
					if echo && len(mismatches) != 0 || !echo && (len(mismatches) != 1 ||
						mismatches[0].GetRequestedModel() != opencodeModel || mismatches[0].GetServedModel() != servedModel) {
						t.Error("model mismatch signal did not distinguish credential echo from a different served model")
					}
					assertOpenCodePaidUsage(t, reopened, echo, safeResponseID, safeTier, servedModel)
					data, err := os.ReadFile(logs.Name())
					if err != nil {
						t.Fatal(err)
					}
					attempts := readOpenCodeCredentialAttemptLog(t, data, store.Meta().SessionID, mode)
					if debug && (len(attempts) != 2 || !echo && (attempts[1].ResponseID != safeResponseID ||
						attempts[1].Model != servedModel || attempts[1].ServiceTier != safeTier)) {
						t.Error("debug attempt log lost the paid request or its safe metadata")
					}
					assertOpenCodeSecretExcluded(t, store.Meta().WorkspaceRoot)
				})
			}
		}
	}
}

func assertOpenCodePaidUsage(t *testing.T, reopened *session.Store, echo bool, responseID, tier, model string) {
	t.Helper()
	window, err := materializedRuntimeWireEventLog(t, reopened).ReadRecentRecords(64)
	if err != nil {
		t.Fatal(err)
	}
	var paid int
	for _, record := range window.Records {
		payload, err := record.Payload()
		if err != nil {
			t.Fatal(err)
		}
		observation, ok := payload.(session.CacheResponseObservationRecord)
		if !ok || observation.ProviderUsage == nil || observation.ProviderUsage.Usage == nil {
			continue
		}
		var usage struct {
			Input    int `json:"input_tokens"`
			Output   int `json:"output_tokens"`
			Total    int `json:"total_tokens"`
			OpenCode struct {
				Billing string `json:"billing_source"`
			} `json:"opencode"`
		}
		evidence := observation.ProviderUsage
		if err := json.Unmarshal(*evidence.Usage, &usage); err != nil {
			t.Fatalf("decode stored billing evidence: %T", err)
		}
		if usage.OpenCode.Billing != "balance" {
			continue
		}
		paid++
		if usage.Input != 29 || usage.Output != 7 || usage.Total != 36 || evidence.RequestedModel != opencodeModel {
			t.Error("stored balance evidence lost token counts or the requested model")
		}
		for _, field := range []struct {
			value *string
			want  string
		}{{evidence.ResponseID, responseID}, {evidence.ServedServiceTier, tier}, {evidence.ServedModel, model}} {
			if echo && field.value != nil || !echo && (field.value == nil || *field.value != field.want) {
				t.Errorf("stored balance evidence has incorrect presence or value for %s", field.want)
			}
		}
	}
	if paid != 1 {
		t.Errorf("recorded %d balance-paid responses, want one", paid)
	}
}

func TestOpenCodeFallbackUsesOnlyVerifiedGenerationSignals(t *testing.T) {
	const continuationRefusal = "The selected model does not accept a previous tool message"
	type refusalCase struct {
		name         string
		start        config.ConnectionID
		status       int
		body         string
		reason       transcriptpb.ProviderRefusalReason
		shouldSwitch bool
	}
	cases := []refusalCase{
		{"plain-429", "go", 429, `{"error":{"message":"Too many requests."}}`, refusalRate, false},
		{"only-code", "go", 429, `{"error":{"code":"GoUsageLimitError"}}`, refusalRate, false},
		{"only-message", "go", 429, `{"error":{"message":"GoUsageLimitError"}}`, refusalRate, false},
		{"only-envelope-type", "go", 429, `{"type":"GoUsageLimitError","error":{"message":"fixture"}}`, refusalRate, false},
		{"other-error-type", "go", 429, `{"error":{"type":"server_error"}}`, refusalRate, false},
		{"console-is-not-go", "console", 429, goLimitError, refusalRate, false},
		{"stream-error-is-not-http-refusal", "go", 200, goLimitError, 0, false},
		{"ordinary-403", "go", 403, `{"type":"error","error":{"type":"permission_error","message":"Denied."}}`, refusalDenied, false},
		{"continuation-refusal", "go", 400, `{"error":{"type":"invalid_request_error","message":"` + continuationRefusal + `"}}`, 0, false},
		{"go-subscription-access", "go", 403, `{"type":"error","error":{"type":"permission_error","message":"Denied."},"metadata":{"workspace":"wrk_go","reason":"ended"}}`, refusalNoGo, false},
		{"unknown-go-402", "go", 402, `{"type":"error","error":{"message":"fixture"},"metadata":{"source":"go_balance"}}`, refusalBilling, false},
		{"unknown-console-402", "console", 402, `{"error":{"message":"fixture"}}`, refusalBilling, false},
		{"verified-go-exhaustion", "go", 429, goLimitError, refusalGoQuota, true},
		{"go-credit-exhaustion", "go", 402, creditError, refusalCredit, true},
		{"console-credit-exhaustion", "console", 402, creditError, refusalCredit, true},
	}
	for _, signal := range []struct {
		name   string
		start  config.ConnectionID
		status int
		typ    string
		reason transcriptpb.ProviderRefusalReason
	}{
		{"go-429", "go", http.StatusTooManyRequests, "GoUsageLimitError", refusalRate},
		{"go-402", "go", http.StatusPaymentRequired, "CreditLimitExceeded", refusalBilling},
		{"console-402", "console", http.StatusPaymentRequired, "CreditLimitExceeded", refusalBilling},
	} {
		value := strconv.Quote(signal.typ)
		body := `{"error":{"type":` + value + `}}`
		for _, variant := range []struct{ name, body string }{
			{"wrong-case-error", `{"Error":{"type":` + value + `}}`},
			{"wrong-case-type", `{"error":{"Type":` + value + `}}`},
			{"duplicate-error", `{"error":{"type":"other"},"error":{"type":` + value + `}}`},
			{"duplicate-type", `{"error":{"type":"other","type":` + value + `}}`},
			{"extra-json", body + ` {}`},
			{"malformed-tail", body + ` {"meta`},
		} {
			cases = append(cases, refusalCase{signal.name + "/" + variant.name, signal.start, signal.status, variant.body, signal.reason, false})
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			from, to := goResponses, consoleResponses
			next := config.ConnectionID("console")
			if tc.start == "console" {
				from, to, next = to, from, "go"
			}
			ordinaryRetry := tc.status == http.StatusTooManyRequests || tc.status == http.StatusOK
			captured := installOpenCodeResponsesFixture(t, func(w http.ResponseWriter, req capturedOpenCodeRequest, i int) {
				if (req.path == to && tc.shouldSwitch) || (ordinaryRetry && !tc.shouldSwitch && i == 1) {
					blackbox.WriteCompletedResponseStream(w, "Completed after switch.", 1, 1)
					return
				}
				if tc.status == http.StatusOK {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: " + tc.body + "\n\n"))
					return
				}
				writeOpenCodeRefusal(w, tc.status, tc.body, "")
			})
			store := newOpenCodeSession(t, tc.start)
			settings := openCodeRuntimeSettings(tc.start)
			// Ordinary throttling is allowed to retry on its original route.
			wiring, rotation, events := openCodeRuntime(t, store, settings, config.ConnectionSelection{"go", "console"}, 5*time.Minute, openCodeLookup)
			err := openCodeSubmit(t, wiring.Engine)
			openCodeStepFailures(t, events())
			requests := captured()
			if len(requests) == 0 || requests[0].path != from {
				t.Fatalf("request did not start at %s; attempts=%d", from, len(requests))
			}
			reopened := reopenOpenCodeStore(t, store)
			rows := openCodeTranscript(t, reopened)
			replacement := openCodeReplacement(t, rows)
			binding := reopened.Meta().ConnectionID
			if tc.shouldSwitch {
				if err != nil || len(requests) != 2 || requests[1].path != to || binding == nil || *binding != next ||
					!rotation.CoolingDown(tc.start) || replacement.GetProviderRefusal().GetReason() != tc.reason ||
					replacement.GetProviderRefusal().GetConnectionId() != string(tc.start) {
					t.Fatalf("verified-refusal switch: error=%v binding=%v switch=%v requests=%d", err, binding, replacement, len(requests))
				}
				return
			}
			if (tc.status != http.StatusOK && (err == nil) != ordinaryRetry) ||
				binding == nil || *binding != tc.start || replacement != nil || rotation.CoolingDown(tc.start) || rotation.CoolingDown(next) {
				t.Errorf("ordinary refusal: error=%v binding=%v switch=%v cooling=%t", err, binding, replacement, rotation.CoolingDown(tc.start))
			}
			for _, req := range requests {
				if req.path != from {
					t.Error("ordinary refusal attempted a different connection")
				}
			}
			if ordinaryRetry {
				if tc.status == http.StatusTooManyRequests && len(requests) != 2 {
					t.Errorf("ordinary retry sent %d requests, want first rejection and one successful retry", len(requests))
				}
				return
			}
			if tc.reason != 0 {
				refusals := openCodeProviderRefusals(rows)
				if len(refusals) != 1 || refusals[0].GetConnectionId() != string(tc.start) ||
					refusals[0].GetReason() != tc.reason || refusals[0].GetResetAt() != nil {
					t.Errorf("persisted refusal diagnostics = %v", refusals)
				}
			}
			if tc.status == http.StatusBadRequest {
				var failure *llmerrors.ProviderAPIError
				if !errors.As(err, &failure) || !llmerrors.HasHTTPStatus(failure, http.StatusBadRequest) || failure.Message != continuationRefusal {
					t.Errorf("continuation refusal lost the provider's reason: %v", err)
				}
			}
			if tc.status == http.StatusPaymentRequired && len(requests) != 1 {
				t.Errorf("terminal payment refusal was sent %d times", len(requests))
			}
		})
	}
}

func TestOpenCodeRepeatedOrdinary429SurfacesRetryWithoutQuotaReset(t *testing.T) {
	reset := time.Date(2029, time.January, 8, 12, 0, 0, 0, time.UTC)
	weekly := authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_WEEK
	t.Run("retry-only", func(t *testing.T) {
		assertOpenCodeRepeatedOrdinary429(t, `{"error":{"message":"Too many requests."}}`, nil, nil)
	})
	t.Run("weekly-with-reset", func(t *testing.T) {
		assertOpenCodeRepeatedOrdinary429(t,
			`{"error":{"message":"Too many requests."},"metadata":{"limitName":"weekly","resetsAt":`+strconv.Quote(reset.Format(time.RFC3339))+`}}`,
			&weekly, timestamppb.New(reset))
	})
}

func assertOpenCodeRepeatedOrdinary429(t *testing.T, body string, window *authpb.OpenCodeGoQuotaWindow, reset *timestamppb.Timestamp) {
	t.Helper()
	const retrySeconds = 2
	captured := installOpenCodeResponsesFixture(t, func(w http.ResponseWriter, _ capturedOpenCodeRequest, _ int) {
		writeOpenCodeRefusal(w, http.StatusTooManyRequests, body, strconv.Itoa(retrySeconds))
	})
	store := newOpenCodeSession(t, "go")
	wiring, rotation, events := openCodeRuntime(t, store, openCodeRuntimeSettings("go"), config.ConnectionSelection{"go", "console"}, 5*time.Minute, openCodeLookup)
	err := openCodeSubmit(t, wiring.Engine)
	if !llmerrors.HasHTTPStatus(err, http.StatusTooManyRequests) || llmerrors.IsUsageExhaustionError(err) {
		t.Errorf("terminal ordinary throttling = %v", err)
	}
	attempts := captured()
	if len(attempts) < 2 {
		t.Fatal("ordinary throttling did not retry after its first refusal")
	}
	for _, req := range attempts {
		assertOpenCodeDispatch(t, req, goResponses, store.Meta().SessionID, opencodeModel, false)
	}
	reopened := reopenOpenCodeStore(t, store)
	rows := openCodeTranscript(t, reopened)
	if bound := reopened.Meta().ConnectionID; bound == nil || *bound != "go" || openCodeReplacement(t, rows) != nil ||
		rotation.CoolingDown("go") || rotation.CoolingDown("console") {
		t.Errorf("ordinary throttling changed binding or cooldown: binding=%v, Go=%t, Console=%t",
			bound, rotation.CoolingDown("go"), rotation.CoolingDown("console"))
	}
	if failures := openCodeStepFailures(t, events()); len(failures) != 1 {
		t.Errorf("failed live steps = %d, want one", len(failures))
	}
	for _, row := range rows {
		if row.GetNotice().GetConnectionsUnavailable() != nil {
			t.Error("ordinary 429 reported exhaustion of the connection set")
		}
	}
	refusals := openCodeProviderRefusals(rows)
	if len(refusals) != 1 {
		t.Fatalf("terminal throttling facts = %v, want one", refusals)
	}
	refusal := refusals[0]
	if refusal.GetConnectionId() != "go" || refusal.GetReason() != refusalRate || !textutil.EqualOptional(refusal.Window, window) ||
		refusal.GetRetryAfter() == nil || refusal.GetRetryAfter().AsDuration() != retrySeconds*time.Second || !proto.Equal(refusal.GetResetAt(), reset) {
		t.Errorf("terminal ordinary 429 = %v; want Go rate limit with independent window %v, reset %v and Retry-After %ds", refusal, window, reset, retrySeconds)
	}
}

func TestOpenCodeUsageReadDoesNotControlDispatchOrBalancePayment(t *testing.T) {
	for _, read := range []struct {
		name        string
		httpStatus  int
		payload     string
		wantFailure authpb.OpenCodeGoUsageFailureReason
	}{
		{"rate-limited", 200, `{"usage":{"rolling":{"status":"rate-limited","percent":100,"resetsAt":"2030-01-01T05:00:00Z"},"weekly":{"status":"ok","percent":30,"resetsAt":"2030-01-07T00:00:00Z"},"monthly":{"status":"ok","percent":0,"resetsAt":"2030-01-28T00:00:00Z"}}}`, 0},
		{"lookup-outage", 503, `{"error":{"type":"server_error"}}`, authpb.OpenCodeGoUsageFailureReason_OPEN_CODE_GO_USAGE_FAILURE_REASON_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(read.name, func(t *testing.T) {
			captured := installOpenCodeResponsesFixture(t, func(w http.ResponseWriter, _ capturedOpenCodeRequest, _ int) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"open-code-balance\"," +
					"\"output\":[{\"type\":\"message\",\"id\":\"m_opencode_balance\",\"role\":\"assistant\",\"phase\":\"final_answer\",\"content\":[{\"type\":\"output_text\",\"text\":\"Balance-paid response.\",\"annotations\":[]}]}]," +
					"\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2,\"opencode\":{\"billing_source\":\"balance\"}}}}\n\n" +
					"data: [DONE]\n\n"))
			})
			generationTransport := http.DefaultTransport
			usageCalls := 0
			http.DefaultTransport = httpclient.RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet {
					return generationTransport.RoundTrip(req)
				}
				usageCalls++
				if req.URL.String() != "https://opencode.ai/inference/go/v1/usage" || req.Header.Get("Authorization") != "Bearer "+opencodeBearer {
					t.Error("usage did not use the Go endpoint and generation credential")
				}
				recorder := httptest.NewRecorder()
				writeOpenCodeRefusal(recorder, read.httpStatus, read.payload, "")
				result := recorder.Result()
				result.Request = req
				return result, nil
			})
			store := newOpenCodeSession(t, "go")
			wiring, rotation, _ := openCodeRuntime(t, store, openCodeRuntimeSettings("go"), config.ConnectionSelection{"go"}, 5*time.Minute, openCodeLookup)
			root := filepath.Join(store.Meta().WorkspaceRoot, "server-config")
			resolver := authservice.NewConnectionResolver(root, nil, openCodeLookup, config.Loaders{})
			status, err := authservice.NewStatusService(resolver, nil).GetStatus(t.Context(), &authpb.GetStatusRequest{
				Provider: &authpb.ProviderSelection{ConnectionId: "go"},
			})
			windows := status.GetSubscription().GetOpencodeGoWindows()
			if err != nil || status.GetSubscription().GetOpencodeGoFailure().GetReason() != read.wantFailure ||
				(read.wantFailure == 0 && (len(windows) != 3 || windows[0].GetUsedPercent() != 100)) {
				t.Fatalf("pre-dispatch usage = %v, %v", status, err)
			}
			if err := openCodeSubmit(t, wiring.Engine); err != nil {
				t.Fatal(err)
			}
			binding := reopenOpenCodeStore(t, store).Meta().ConnectionID
			requests := captured()
			if usageCalls != 1 || len(requests) != 1 || rotation.CoolingDown("go") || binding == nil || *binding != "go" {
				t.Fatalf("usage read changed chat: lookups=%d generation=%d binding=%v cooling=%t",
					usageCalls, len(requests), binding, rotation.CoolingDown("go"))
			}
			assertOpenCodeDispatch(t, requests[0], goResponses, store.Meta().SessionID, opencodeModel, false)
		})
	}
}

func TestOpenCodeConsoleCanBeAssignedFirstInAnExplicitMixedSet(t *testing.T) {
	captured := installOpenCodeResponsesFixture(t, func(w http.ResponseWriter, _ capturedOpenCodeRequest, _ int) {
		blackbox.WriteCompletedResponseStream(w, "Completed on Console.", 1, 1)
	})
	store := newRuntimeWireSessionWithPersistence(t, t.TempDir(), "mixed-opencode", runtimeWireFilePersistence)
	settings := openCodeRuntimeSettings("console")
	members := config.ConnectionSelection{"console", "go"}
	settings.Connection = &members
	settings.ConnectionOrder = []config.ConnectionID{"console", "go", "outside"}
	rotation := launch.NewConnectionRotation(testsetup.OpenStore(t, t.TempDir()), 5*time.Minute)
	selected, err := rotation.Prepare(t.Context(), settings, true)
	if err != nil {
		t.Fatal(err)
	}
	settings.Connection = config.SingleConnection(selected)
	if _, err := rotation.BindPreparedSessionConnection(t.Context(), store, &settings, nil, config.ConnectionScope{Selection: &members}); err != nil {
		t.Fatal(err)
	}
	wiring, _, _ := openCodeRuntime(t, store, settings, members, 5*time.Minute, openCodeLookup)
	if err := openCodeSubmit(t, wiring.Engine); err != nil {
		t.Fatal(err)
	}
	if requests := captured(); len(requests) != 1 || requests[0].path != consoleResponses {
		t.Fatalf("new mixed-set Session did not start on Console: %v", requests)
	}
	if binding := reopenOpenCodeStore(t, store).Meta().ConnectionID; binding == nil || *binding != "console" {
		t.Fatalf("saved binding = %v, want Console", binding)
	}
}

func TestOpenCodeGoExhaustionWithoutReplacementCarriesTiming(t *testing.T) {
	defaultCooldown := time.Duration(config.DefaultOnboardingSettings().ConnectionUsageFallbackSeconds) * time.Second
	for _, scenario := range []struct {
		name               string
		cooldown           time.Duration
		includeCoolingPeer bool
	}{
		{"disabled", 0, false},
		{"default-duration", defaultCooldown, false},
		{"custom-duration-with-cooling-peer", 47 * time.Second, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			cooldown := scenario.cooldown
			captured := installOpenCodeResponsesFixture(t, func(w http.ResponseWriter, _ capturedOpenCodeRequest, _ int) {
				writeOpenCodeRefusal(w, http.StatusTooManyRequests, goLimitError, "120")
			})
			store := newOpenCodeSession(t, "go")
			membership := config.ConnectionSelection{"go"}
			if scenario.includeCoolingPeer {
				membership = append(membership, "console")
			}
			wiring, rotation, _ := openCodeRuntime(t, store, openCodeRuntimeSettings("go"), membership, cooldown, openCodeLookup)
			before := time.Now()
			if scenario.includeCoolingPeer {
				rotation.RecordExhaustion("console")
			}
			err := openCodeSubmit(t, wiring.Engine)
			after := time.Now()
			if err == nil || len(captured()) != 1 || rotation.CoolingDown("go") != (cooldown > 0) {
				t.Fatalf("Go exhaustion result = %v; attempts=%d, cooling down=%t", err, len(captured()), rotation.CoolingDown("go"))
			}
			reopened := reopenOpenCodeStore(t, store)
			rows := openCodeTranscript(t, reopened)
			binding := reopened.Meta().ConnectionID
			if binding == nil || *binding != "go" || openCodeReplacement(t, rows) != nil {
				t.Errorf("Go with no eligible replacement was rebound, binding=%v", binding)
			}
			refusals := openCodeProviderRefusals(rows)
			if len(refusals) != 1 {
				t.Fatalf("Go terminal refusals = %v", refusals)
			}
			assertOpenCodeGoRefusal(t, refusals[0])
			var members []*transcriptpb.UnavailableConnection
			for _, row := range rows {
				members = append(members, row.GetNotice().GetConnectionsUnavailable().GetMembers()...)
			}
			if cooldown > 0 {
				var ids []config.ConnectionID
				for _, member := range members {
					ids = append(ids, config.ConnectionID(member.GetId()))
					at := member.GetAvailableAt().AsTime()
					if member.GetAvailableAt() == nil || at.Before(before.Add(cooldown)) || at.After(after.Add(cooldown)) {
						t.Errorf("connection cooldown %v is outside its expected interval around the actual failure", at)
					}
				}
				if len(ids) != len(membership) || !slices.Equal(ids, membership) {
					t.Fatalf("unavailable connections = %v", members)
				}
			}
		})
	}
}

func TestOpenCodeReviewerRefusalsKeepStepProvenanceAcrossDelivery(t *testing.T) {
	const denial = "Reviewer requires access to the selected model."
	const mainAnswer = "Main response finished."
	for _, tc := range []struct {
		name         string
		explicit     bool
		startStatus  int
		succeed      bool
		blocked      bool
		singleReason *transcriptpb.ProviderRefusalReason
	}{
		{name: "explicit-go-429", explicit: true, startStatus: http.StatusTooManyRequests},
		{name: "explicit-go-402", explicit: true, startStatus: http.StatusPaymentRequired},
		{name: "explicit-go-ordinary-402", explicit: true, startStatus: http.StatusPaymentRequired, singleReason: textutil.Value(refusalBilling)},
		{name: "explicit-go-401", explicit: true, startStatus: http.StatusUnauthorized, singleReason: textutil.Value(refusalBadKey)},
		{name: "inherited-go-429-console-402", startStatus: http.StatusTooManyRequests},
		{name: "inherited-go-402-console-success", startStatus: http.StatusPaymentRequired, succeed: true},
		{name: "inherited-go-ordinary-403", startStatus: http.StatusForbidden},
		{name: "inherited-go-429-incompatible", startStatus: http.StatusTooManyRequests, blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captured := installOpenCodeResponsesFixture(t, func(w http.ResponseWriter, req capturedOpenCodeRequest, i int) {
				if i == 0 {
					blackbox.WriteCompletedResponseStream(w, mainAnswer, 1, 1)
					return
				}
				switch {
				case tc.singleReason != nil:
					writeOpenCodeRefusal(w, tc.startStatus, `{"error":{"message":"`+opencodeBearer+`"}}`, "")
				case req.path == goResponses && tc.startStatus == http.StatusForbidden:
					writeOpenCodeRefusal(w, http.StatusForbidden, `{"error":{"type":"permission_error","message":`+strconv.Quote(denial)+`}}`, "")
				case req.path == goResponses && tc.startStatus == 429:
					writeOpenCodeRefusal(w, http.StatusTooManyRequests, goLimitError, "120")
				case req.path == consoleResponses && tc.succeed:
					blackbox.WriteCompletedResponseStream(w, `{"suggestions":[]}`, 1, 1)
				default:
					writeOpenCodeRefusal(w, http.StatusPaymentRequired, creditError, "")
				}
			})
			store := newOpenCodeSession(t, "go")
			settings := openCodeRuntimeSettings("go")
			settings.Reviewer = config.ReviewerSettings{Frequency: "all", Model: opencodeReviewer, TimeoutSeconds: 5}
			if tc.explicit {
				settings.Reviewer.Connection = config.SingleConnection("go")
			}
			members := config.ConnectionSelection{"go", "console"}
			if tc.blocked {
				seedOpenCodeResponsesCheckpoint(t, store)
				settings.Connections["incompatible"] = config.ProviderConnection{
					Protocol:     config.ConnectionResponses,
					Endpoint:     textutil.Value("https://opencode.ai/incompatible-fixture/v1"),
					Capabilities: config.ProviderCapabilitiesOverride{ProviderID: "incompatible"},
				}
				settings.ConnectionOrder = append(settings.ConnectionOrder, "incompatible")
				members = config.ConnectionSelection{"go", "incompatible"}
			}
			const cooldown = 47 * time.Second
			wiring, rotation, events := openCodeRuntime(t, store, settings, members, cooldown, openCodeLookup)
			before := time.Now()
			if err := openCodeSubmit(t, wiring.Engine); err != nil {
				t.Fatalf("main step did not complete: %v", err)
			}
			after := time.Now()
			requests := captured()
			wantCalls, wantBinding := 2, config.ConnectionID("go")
			shouldReplace := !tc.explicit && !tc.blocked && tc.startStatus != http.StatusForbidden
			if shouldReplace {
				wantCalls, wantBinding = 3, "console"
			}
			if len(requests) != wantCalls {
				t.Fatalf("Reviewer provider requests = %d, want %d total including main", len(requests), wantCalls)
			}
			assertOpenCodeDispatch(t, requests[0], goResponses, store.Meta().SessionID, opencodeModel, false)
			assertOpenCodeDispatch(t, requests[1], goResponses, store.Meta().SessionID, opencodeReviewer, true)
			if shouldReplace {
				assertOpenCodeDispatch(t, requests[2], consoleResponses, store.Meta().SessionID, opencodeReviewer, true)
			}
			if err := wiring.Close(); err != nil {
				t.Fatal(err)
			}
			reopened := reopenOpenCodeStore(t, store)
			if got := reopened.Meta().ConnectionID; got == nil || *got != wantBinding {
				t.Errorf("Reviewer changed session binding to %v; want %s", got, wantBinding)
			}
			rows := openCodeTranscript(t, reopened)
			replacement := openCodeReplacement(t, rows)
			if !shouldReplace && replacement != nil || shouldReplace &&
				(replacement.GetPreviousId() != "go" || replacement.GetCurrentId() != "console") {
				t.Errorf("Reviewer switch notice = %v", replacement)
			}
			var snapshotErrors []*transcriptpb.CommittedRow
			var mainVisible bool
			for _, row := range rows {
				if row.GetReviewerError() != nil {
					snapshotErrors = append(snapshotErrors, row)
				}
				if row.GetAssistant().GetText() == mainAnswer {
					mainVisible = true
				}
				if row.GetNotice().GetProviderRefusal() != nil || row.GetNotice().GetConnectionsUnavailable() != nil {
					t.Error("Reviewer emitted a separate generic failure notice")
				}
			}
			if !mainVisible {
				t.Error("Reviewer outcome displaced the main assistant response")
			}
			if tc.succeed {
				refusal := replacement.GetProviderRefusal()
				if len(snapshotErrors) != 0 || refusal.GetReason() != refusalCredit || refusal.GetConnectionId() != "go" {
					t.Errorf("successful Reviewer switch lost its billing reason or showed error: switch=%v rows=%v", replacement, snapshotErrors)
				}
				return
			}
			var liveErrors []*transcriptpb.CommittedRow
			live, completedSteps := openCodeLiveTranscript(t, events())
			for _, row := range live {
				if row.GetReviewerError() != nil {
					liveErrors = append(liveErrors, row)
				}
			}
			if len(snapshotErrors) != 1 || len(liveErrors) != 1 || !proto.Equal(snapshotErrors[0], liveErrors[0]) {
				t.Fatalf("want one identical live and saved Reviewer row; got %d live and %d saved", len(liveErrors), len(snapshotErrors))
			}
			failure := snapshotErrors[0].GetReviewerError()
			if len(completedSteps) != 1 || failure.GetStepId() != completedSteps[0] || failure.GetId() == "" {
				t.Error("Reviewer row lost its identity or its original Step")
			}
			if strings.TrimSpace(failure.GetDetail()) == "" || strings.Contains(failure.GetDetail(), opencodeBearer) {
				t.Error("Reviewer row needs a nonblank detail that excludes the synthetic bearer")
			}
			if tc.singleReason != nil {
				facts := failure.GetProviderRefusal()
				if facts.GetConnectionId() != "go" || facts.GetReason() != *tc.singleReason ||
					failure.GetConnectionsUnavailable() != nil || rotation.CoolingDown("go") || rotation.CoolingDown("console") {
					t.Error("explicit Reviewer must deliver one typed refusal on the configured connection")
				}
				assertOpenCodeSecretExcluded(t, store.Meta().WorkspaceRoot)
				return
			}
			if tc.blocked || tc.startStatus == http.StatusForbidden {
				facts := failure.GetProviderRefusal()
				if tc.blocked {
					assertOpenCodeGoRefusal(t, facts)
					want := (&llm.RetainedContextCompatibilityError{ItemType: llm.ResponseItemTypeCompaction}).Error()
					if failure.GetDetail() != want || !rotation.CoolingDown("go") || rotation.CoolingDown("incompatible") {
						t.Errorf("Reviewer compatibility row = %v; Go cooling down = %t, candidate cooling down = %t",
							failure, rotation.CoolingDown("go"), rotation.CoolingDown("incompatible"))
					}
				} else if facts.GetConnectionId() != "go" || facts.GetReason() != refusalDenied ||
					failure.GetDetail() != denial || rotation.CoolingDown("go") || rotation.CoolingDown("console") {
					t.Error("Reviewer 403 did not preserve the allowed gateway detail or changed connection eligibility")
				}
				return
			}
			if tc.explicit {
				refusals := failure.GetConnectionsUnavailable().GetProviderRefusals()
				if one := failure.GetProviderRefusal(); one != nil {
					refusals = append(refusals, one)
				}
				if len(refusals) != 1 {
					t.Fatalf("explicit Reviewer refusal = %v", failure)
				}
				if tc.startStatus == 429 {
					assertOpenCodeGoRefusal(t, refusals[0])
				} else if refusals[0].GetReason() != refusalCredit || refusals[0].GetConnectionId() != "go" {
					t.Errorf("explicit Reviewer billing refusal = %v", refusals[0])
				}
				return
			}
			if !rotation.CoolingDown("go") || !rotation.CoolingDown("console") {
				t.Error("inherited Reviewer did not mark limited connections")
			}
			unavailable := failure.GetConnectionsUnavailable()
			if len(unavailable.GetProviderRefusals()) != 2 || len(unavailable.GetMembers()) != 2 {
				t.Fatalf("Reviewer exhausted set lost causes or member timing: %v", unavailable)
			}
			var refusalIDs []string
			for _, refusal := range unavailable.GetProviderRefusals() {
				refusalIDs = append(refusalIDs, refusal.GetConnectionId())
				switch refusal.GetConnectionId() {
				case "go":
					assertOpenCodeGoRefusal(t, refusal)
				case "console":
					if refusal.GetReason() != refusalCredit {
						t.Errorf("Console Reviewer refusal = %v", refusal)
					}
				default:
					t.Errorf("unexpected Reviewer refusal = %v", refusal)
				}
			}
			slices.Sort(refusalIDs)
			if !slices.Equal(refusalIDs, []string{"console", "go"}) {
				t.Errorf("Reviewer refusal connections = %v, want one each for Console and Go", refusalIDs)
			}
			memberIDs := map[string]bool{}
			for _, member := range unavailable.GetMembers() {
				when := member.GetAvailableAt().AsTime()
				if member.GetAvailableAt() == nil || when.Before(before.Add(cooldown)) || when.After(after.Add(cooldown)) {
					t.Errorf("Reviewer connection cooldown = %v", member)
				}
				memberIDs[member.GetId()] = true
			}
			if !memberIDs["go"] || !memberIDs["console"] {
				t.Errorf("Reviewer exhausted connection set = %v", memberIDs)
			}
		})
	}
}

func TestOpenCodeLateReviewerBillingRefusalKeepsActualConnectionHistory(t *testing.T) {
	const thirdID = config.ConnectionID("console-second")
	const thirdEnv = "KENT_TEST_OPENCODE_SECOND_BALANCE_KEY"
	const thirdBearer = "synthetic-second-balance-key"
	for _, currentCoolingDown := range []bool{false, true} {
		t.Run("current-cooldown="+strconv.FormatBool(currentCoolingDown), func(t *testing.T) {
			reviewerStarted := make(chan struct{})
			releaseReviewer := make(chan struct{})
			release := sync.OnceFunc(func() { close(releaseReviewer) })
			captured := captureOpenCodeResponses(t, func(w http.ResponseWriter, req capturedOpenCodeRequest, i int) {
				switch {
				case i == 0:
					blackbox.WriteCompletedResponseStream(w, "Initial main response.", 1, 1)
				case i == 1 && req.reviewer && req.path == goResponses:
					close(reviewerStarted)
					<-releaseReviewer
					writeOpenCodeRefusal(w, http.StatusPaymentRequired, creditError, "")
				case i == 2 && !req.reviewer && req.path == goResponses:
					writeOpenCodeRefusal(w, http.StatusTooManyRequests, goLimitError, "120")
				case req.path == consoleResponses && req.reviewer:
					blackbox.WriteCompletedResponseStream(w, `{"suggestions":[]}`, 1, 1)
				case req.path == consoleResponses && !req.reviewer:
					blackbox.WriteCompletedResponseStream(w, "Second main response.", 1, 1)
				default:
					t.Errorf("unexpected dispatch %d: path=%s reviewer=%t", i, req.path, req.reviewer)
					writeOpenCodeRefusal(w, http.StatusForbidden, `{"error":{"message":"Unexpected fixture dispatch"}}`, "")
				}
			})
			store := newOpenCodeSession(t, "go")
			settings := openCodeRuntimeSettings("go")
			settings.Connections[thirdID] = config.ProviderConnection{Protocol: opencodeConsole, EnvironmentVariable: textutil.Value(thirdEnv)}
			settings.ConnectionOrder = append(settings.ConnectionOrder, thirdID)
			settings.Reviewer = config.ReviewerSettings{Frequency: "all", Model: opencodeReviewer, TimeoutSeconds: 30}
			lookup := func(env string) (string, bool) {
				if env == thirdEnv {
					return thirdBearer, true
				}
				return openCodeLookup(env)
			}
			wiring, rotation, events := openCodeRuntime(t, store, settings, config.ConnectionSelection{"go", "console", thirdID}, 5*time.Minute, lookup)
			t.Cleanup(release)
			if _, err := wiring.Engine.SubmitUserMessage(t.Context(), "Start the first turn."); err != nil {
				t.Fatal(err)
			}
			select {
			case <-reviewerStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("first Reviewer did not dispatch from Go")
			}
			if _, err := wiring.Engine.SubmitUserMessage(t.Context(), "Complete the second turn before the first Reviewer returns."); err != nil {
				t.Fatal(err)
			}
			if binding := reopenOpenCodeStore(t, store).Meta().ConnectionID; binding == nil || *binding != "console" {
				t.Fatal("second main turn did not bind the Session to Console while the Go Reviewer was held")
			}
			wantBinding, wantBearer := config.ConnectionID("console"), opencodeBearer
			if currentCoolingDown {
				rotation.RecordExhaustion("console")
				wantBinding, wantBearer = thirdID, thirdBearer
			}
			release()
			awaitRuntimeWireReviewer(t, wiring.Engine, 5*time.Second, 5*time.Millisecond)
			if err := wiring.Close(); err != nil {
				t.Fatal(err)
			}
			requests := captured()
			if len(requests) != 5 {
				t.Fatalf("got %d provider dispatches, want two main turns and one retried Reviewer", len(requests))
			}
			for i, req := range requests {
				route, model, bearer := goResponses, opencodeModel, opencodeBearer
				reviewer := i == 1 || i == 4
				if reviewer {
					model = opencodeReviewer
				}
				if i >= 3 {
					route = consoleResponses
				}
				if i == 4 {
					bearer = wantBearer
				}
				assertOpenCodeDispatch(t, req, route, store.Meta().SessionID, model, reviewer)
				if req.authorization != "Bearer "+bearer {
					t.Errorf("dispatch %d used the wrong connection credential", i)
				}
			}
			reopened := reopenOpenCodeStore(t, store)
			if binding := reopened.Meta().ConnectionID; binding == nil || *binding != wantBinding ||
				!rotation.CoolingDown("go") || rotation.CoolingDown("console") != currentCoolingDown || rotation.CoolingDown(thirdID) {
				t.Error("late Reviewer refusal changed the wrong binding or cooldown")
			}
			runtimeEvents := events()
			live, _ := openCodeLiveTranscript(t, runtimeEvents)
			saved := openCodeTranscript(t, reopened)
			connectionRows := func(rows []*transcriptpb.CommittedRow) []*transcriptpb.CommittedRow {
				var selected []*transcriptpb.CommittedRow
				for _, row := range rows {
					notice := row.GetNotice()
					if row.GetReviewerError() != nil || notice.GetConnectionsUnavailable() != nil {
						t.Error("successful Reviewer retry emitted a terminal failure")
					}
					if notice.GetConnectionFallback() != nil || notice.GetProviderRefusal() != nil {
						selected = append(selected, row)
					}
				}
				return selected
			}
			visible, persisted := connectionRows(live), connectionRows(saved)
			if !slices.EqualFunc(visible, persisted, func(left, right *transcriptpb.CommittedRow) bool { return proto.Equal(left, right) }) {
				t.Error("live and reopened connection facts diverged")
			}
			if len(persisted) != 2 {
				t.Fatalf("got %d saved connection rows; want the main transition and the late billing outcome", len(persisted))
			}
			first := persisted[0].GetNotice().GetConnectionFallback()
			if first.GetPreviousId() != "go" || first.GetCurrentId() != "console" {
				t.Errorf("main transition = %v, want Go → Console", first)
			}
			assertOpenCodeGoRefusal(t, first.GetProviderRefusal())
			last := persisted[1].GetNotice()
			billing := last.GetProviderRefusal()
			expectedTransitions := []config.ConnectionReplacement{{Previous: "go", Current: "console"}}
			if currentCoolingDown {
				second := last.GetConnectionFallback()
				if second.GetPreviousId() != "console" || second.GetCurrentId() != string(thirdID) {
					t.Errorf("late transition = %v, want Console → second Console", second)
				}
				billing = second.GetProviderRefusal()
				expectedTransitions = append(expectedTransitions, config.ConnectionReplacement{Previous: "console", Current: thirdID})
			} else if last.GetConnectionFallback() != nil || last.GetSeverity() != transcriptpb.NoticeSeverity_NOTICE_SEVERITY_WARNING {
				t.Error("retry on the current Console needs a warning for the late refusal without an extra transition")
			}
			if billing.GetConnectionId() != "go" || billing.GetReason() != refusalCredit {
				t.Errorf("late billing outcome = %v, want credit exhaustion on the original Go connection", billing)
			}
			var actualTransitions []config.ConnectionReplacement
			for _, event := range runtimeEvents {
				if event.Kind == runtime.EventConnectionReplaced && event.ConnectionReplacement != nil {
					actualTransitions = append(actualTransitions, *event.ConnectionReplacement)
				}
			}
			if !slices.Equal(actualTransitions, expectedTransitions) {
				t.Errorf("runtime replacement events = %v, want %v", actualTransitions, expectedTransitions)
			}
		})
	}
}
