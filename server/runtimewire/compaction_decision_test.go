package runtimewire_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"core/internal/testharness/runtimewirefixture"
	"core/internal/testharness/scriptedllm"
	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/authmanager"
	"core/server/authservice"
	"core/server/launch"
	"core/server/llm"
	"core/server/nano"
	"core/server/runtimeview"
	"core/server/runtimewire"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/shared/config"
	"core/shared/protoapi"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeinput"
	"core/shared/sessioncontract"
	"golang.org/x/sync/semaphore"
	"google.golang.org/protobuf/proto"
)

var decisionTestInstructions = []string{"first instruction", "second instruction", "third instruction"}

func TestDisabledDecisionCompactionThroughRuntimeWiring(t *testing.T) {
	var dispatches atomic.Int32
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dispatches.Add(1)
		writeDecisionSelection(w)
	}))
	t.Cleanup(native.Close)

	for _, tc := range []struct {
		name         string
		instructions []string
	}{
		{name: "small batch", instructions: decisionTestInstructions[:2]},
		{name: "full batch", instructions: decisionTestInstructions},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wiring, client, delivery := seedDecisionCompaction(t, decisionFixture{native: native.URL}, tc.instructions)
			compactDecisionSession(t, wiring)
			delivery.assertWarnings(t, nil)
			assertDecisionReminder(t, wiring, client, false)
		})
	}
	if got := dispatches.Load(); got != 0 {
		t.Errorf("Decision provider received %d requests with selection disabled", got)
	}
}

func TestRepeatedManualCompactionAfterDecisionSelection(t *testing.T) {
	var dispatches atomic.Int32
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dispatches.Add(1)
		writeDecisionSelection(w)
	}))
	t.Cleanup(native.Close)
	wiring, client, _ := seedDecisionCompaction(t, decisionFixture{native: native.URL, enabled: true}, decisionTestInstructions)
	compactDecisionSession(t, wiring)
	if got := dispatches.Load(); got != 1 {
		t.Fatalf("initial Decision dispatches = %d, want 1", got)
	}
	generationCalls := len(client.Requests())
	for range 2 {
		compactDecisionSession(t, wiring)
	}
	if got := dispatches.Load(); got != 1 {
		t.Errorf("Decision dispatches after repeated compactions = %d, want 1", got)
	}
	if got := len(client.Requests()); got != generationCalls {
		t.Errorf("generation requests after repeated compactions = %d, want %d", got, generationCalls)
	}
	assertDecisionReminder(t, wiring, client, true)
}

func TestDecisionCompactionDeliversAuthenticationAndFallbackWarnings(t *testing.T) {
	decisionAuth := deliveredDecisionWarning{transcriptpb.NoticeReason_NOTICE_REASON_DECISION_AUTHENTICATION, "decision"}
	nanoFallback := deliveredDecisionWarning{transcriptpb.NoticeReason_NOTICE_REASON_DECISION_FALLBACK, "decision"}
	for _, tc := range []struct {
		name         string
		remove       bool
		nativeStatus int
		warnings     []deliveredDecisionWarning
		selected     bool
	}{
		{
			name: "removed Decision is identified after Nano recovery", remove: true, nativeStatus: http.StatusOK, selected: true,
			warnings: []deliveredDecisionWarning{decisionAuth, nanoFallback},
		},
		{
			name: "native credentials rejected before Nano recovery", nativeStatus: http.StatusUnauthorized, selected: true,
			warnings: []deliveredDecisionWarning{decisionAuth, nanoFallback},
		},
		{
			name: "Nano credentials rejected after invalid native result", nativeStatus: http.StatusOK,
			warnings: []deliveredDecisionWarning{
				nanoFallback,
				{transcriptpb.NoticeReason_NOTICE_REASON_DECISION_AUTHENTICATION, "nano"},
				{transcriptpb.NoticeReason_NOTICE_REASON_DECISION_SELECTION_FAILURE, "decision"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var nativeCalls, nanoCalls atomic.Int32
			native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				nativeCalls.Add(1)
				w.WriteHeader(tc.nativeStatus)
				_, _ = io.WriteString(w, `{"answers":{}}`)
			}))
			t.Cleanup(native.Close)
			nanoProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				nanoCalls.Add(1)
				if got := r.Header.Get("Authorization"); got != "Bearer nano-fixture-key" {
					t.Error("Nano request did not use the configured credentials")
				}
				if tc.selected {
					writeNanoSelection(w)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"message":"Rejected fixture key","type":"invalid_request_error","code":"invalid_api_key"}}`)
			}))
			t.Cleanup(nanoProvider.Close)
			wiring, client, delivery := seedDecisionCompaction(t, decisionFixture{
				native: native.URL, nano: nanoProvider.URL, enabled: true, remove: tc.remove,
			}, decisionTestInstructions)
			compactDecisionSession(t, wiring)
			delivery.assertWarnings(t, tc.warnings)
			assertDecisionReminder(t, wiring, client, tc.selected)
			if err := wiring.Close(); err != nil {
				t.Fatal(err)
			}
			delivery.assertReopenedWarnings(t)
			wantNative := int32(1)
			if tc.remove {
				wantNative = 0
			}
			if native, nano := nativeCalls.Load(), nanoCalls.Load(); native != wantNative || nano != 1 {
				t.Errorf("Decision requests: native=%d Nano=%d, want native=%d Nano=1", native, nano, wantNative)
			}
		})
	}
}

func TestNanoDecisionOverflowDoesNotSplitNativeBatch(t *testing.T) {
	var nativeCalls, nanoCalls atomic.Int32
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nativeCalls.Add(1)
		_, _ = io.WriteString(w, `{"answers":{}}`)
	}))
	t.Cleanup(native.Close)
	nanoProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		nanoCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","param":"input","message":"too many tokens"}}`)
	}))
	t.Cleanup(nanoProvider.Close)
	wiring, _, delivery := seedDecisionCompaction(t, decisionFixture{
		native: native.URL, nano: nanoProvider.URL, enabled: true,
	}, decisionTestInstructions)
	compactDecisionSession(t, wiring)
	if native, nano := nativeCalls.Load(), nanoCalls.Load(); native != 1 || nano != 1 {
		t.Errorf("Decision requests after Nano overflow: native=%d Nano=%d, want one each", native, nano)
	}
	delivery.assertWarnings(t, []deliveredDecisionWarning{
		{transcriptpb.NoticeReason_NOTICE_REASON_DECISION_FALLBACK, "decision"},
		{transcriptpb.NoticeReason_NOTICE_REASON_DECISION_SELECTION_FAILURE, "decision"},
	})
}

func writeDecisionSelection(w http.ResponseWriter) {
	_, _ = io.WriteString(w, `{"answers":{"m1":{"type":"noul","noul":0},"m2":{"type":"noul","noul":1},"m3":{"type":"noul","noul":0}}}`)
}

func writeNanoSelection(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, `data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_nano","role":"assistant","status":"completed","content":[{"type":"output_text","text":"{\"m1\":0,\"m2\":1,\"m3\":0}","annotations":[]}]}}`+"\n\n")
	_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp_nano","status":"completed","output":[]}}`+"\n\n")
}

func compactDecisionSession(t *testing.T, wiring *runtimewire.RuntimeWiring) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := wiring.Engine.CompactContextAdmissionWithAcceptance(ctx, runtimeinput.ManualCompactionAdmission{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := wiring.Engine.RunWhenIdle(ctx, runtime.ActiveKindRuntimeMaintenance, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := wiring.Engine.CompactionCount(); got != 1 {
		t.Fatalf("completed compactions = %d, want 1", got)
	}
}

type decisionWarningDelivery struct {
	mu     sync.Mutex
	live   []*transcriptpb.CommittedRow
	err    error
	reopen func() (*session.Store, error)
}

func (d *decisionWarningDelivery) onEvent(event runtime.Event) {
	if event.LocalEntry == nil || event.LocalEntry.Decision == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	messages, err := runtimeview.PrepareTranscriptEvent(event).Messages(nil)
	if err != nil {
		d.err = err
		return
	}
	for _, message := range messages {
		if row := message.GetCommittedRow(); row.GetNotice() != nil {
			d.live = append(d.live, row)
		}
	}
}

func (d *decisionWarningDelivery) assertReopenedWarnings(t *testing.T) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	store, err := d.reopen()
	if err != nil {
		t.Fatal(err)
	}
	log, err := store.MaterializeEventLog()
	if err != nil {
		t.Fatal(err)
	}
	newest, err := runtime.TranscriptNewestSegmentPageFromEventLog(log, config.CacheWarningModeDefault)
	if err != nil {
		t.Fatal(err)
	}
	older, err := runtime.TranscriptSegmentPageFromEventLog(log, newest.OlderCursor, config.CacheWarningModeDefault)
	if err != nil {
		t.Fatal(err)
	}
	page, err := runtimeview.PrepareTranscriptSegment(older).Page(store.Meta().SessionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	var persisted []*transcriptpb.CommittedRow
	for _, row := range page.Entries {
		if notice := row.GetNotice(); notice != nil && notice.DecisionConnectionId != nil {
			persisted = append(persisted, row)
		}
	}
	if !slices.EqualFunc(d.live, persisted, func(a, b *transcriptpb.CommittedRow) bool { return proto.Equal(a, b) }) {
		t.Fatalf("Decision warnings changed after reopening: live=%v paged=%v", d.live, persisted)
	}
	for _, row := range persisted {
		if err := protoapi.Validate(row); err != nil {
			t.Fatal(err)
		}
	}
}

type deliveredDecisionWarning struct {
	reason     transcriptpb.NoticeReason
	connection string
}

func (d *decisionWarningDelivery) assertWarnings(t *testing.T, want []deliveredDecisionWarning) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		t.Fatal(d.err)
	}
	var got []deliveredDecisionWarning
	for _, row := range d.live {
		notice := row.GetNotice()
		if row.Visibility != transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING ||
			notice.Severity != transcriptpb.NoticeSeverity_NOTICE_SEVERITY_WARNING {
			t.Errorf("Decision notice %s: visibility=%s severity=%s, want ongoing warning", notice.Reason, row.Visibility, notice.Severity)
		}
		got = append(got, deliveredDecisionWarning{notice.Reason, notice.GetDecisionConnectionId()})
	}
	if !slices.Equal(got, want) {
		t.Fatalf("transcript Decision warnings = %+v, want %+v", got, want)
	}
}

func assertDecisionReminder(t *testing.T, wiring *runtimewire.RuntimeWiring, client *scriptedllm.Client, want bool) {
	t.Helper()
	if _, err := wiring.Engine.SubmitUserMessage(t.Context(), "continue after compaction"); err != nil {
		t.Fatal(err)
	}
	requests := client.Requests()
	items := requests[len(requests)-1].Items
	got := slices.ContainsFunc(items, func(item llm.ResponseItem) bool {
		return item.MessageType != nil && *item.MessageType == llm.MessageTypeCompactionPreservedUserMessage
	})
	if got != want {
		t.Errorf("continuation includes selected user instructions = %v, want %v", got, want)
	}
}

type decisionFixture struct {
	native, nano    string
	enabled, remove bool
}

func seedDecisionCompaction(t *testing.T, fixture decisionFixture, instructions []string) (*runtimewire.RuntimeWiring, *scriptedllm.Client, *decisionWarningDelivery) {
	t.Helper()
	root, configRoot := t.TempDir(), t.TempDir()
	persistence := sessiontest.NewMemoryPersistence(session.EventLogVersionV2)
	store, err := session.Create(root, "decisions", root, sessioncontract.SessionCategoryMain, persistence.Options()...)
	if err != nil {
		t.Fatal(err)
	}
	log, err := store.MaterializeEventLog()
	if err != nil {
		t.Fatal(err)
	}
	steps := make([]scriptedllm.Step, len(instructions))
	for i := range steps {
		steps[i] = scriptedllm.FinalAnswer("agent answer")
	}
	steps = append(steps, scriptedllm.FinalAnswer("compaction summary"), scriptedllm.FinalAnswer("continuation answer"))
	client := scriptedllm.NewClient(scriptedllm.Script{Steps: steps})
	settings := fmt.Sprintf(`
connection = "chat"
model = "gpt-6-sol"
compaction_mode = "local"
[reviewer]
frequency = "off"
[connections.chat]
protocol = "responses"
endpoint = "http://127.0.0.1:1"
[connections.decision]
protocol = "system_one"
endpoint = %q
[decision]
connection = "decision"
model = "jev-latest"
nano_fallback = %t
[decision.features.compaction]
enabled = %t
`, fixture.native, fixture.nano != "", fixture.enabled)
	if fixture.nano != "" {
		settings += fmt.Sprintf(`
[connections.nano]
protocol = "responses"
endpoint = %q
environment_variable = "TEST_DECISION_NANO_API_KEY"
[nano]
connection = "nano"
model = "gpt-5-nano"
model_context_window = 16000
`, fixture.nano)
	}
	if err := os.WriteFile(filepath.Join(configRoot, "config.toml"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	manager := auth.NewManager(auth.NewMemoryStore(auth.EmptyState()), nil)
	environment := func(name string) (string, bool) {
		if name == "TEST_DECISION_NANO_API_KEY" {
			return "nano-fixture-key", true
		}
		return "", false
	}
	resolver := authservice.NewConnectionResolver(configRoot, manager, environment, config.Loaders{})
	if fixture.remove {
		removeDecisionDefinition(t, authservice.NewBootstrapService(t.Context(), resolver, auth.OpenAIOAuthOptions{}))
	}
	app, err := config.LoadGlobal(config.LoadOptions{ConfigRoot: configRoot})
	if err != nil {
		t.Fatal(err)
	}
	metadata := testsetup.OpenSessionProjectWorkspaceContextReader(t, store)
	var admit llm.NanoAdmission
	if fixture.nano != "" {
		service, err := nano.NewService(app.Settings.NanoConcurrency, launch.NewConnectionRotation(metadata, 0), resolver, nil)
		if err != nil {
			t.Fatal(err)
		}
		admit = service.Admit
	}
	delivery := &decisionWarningDelivery{reopen: func() (*session.Store, error) {
		return session.Open(store.Dir(), persistence.Options()...)
	}}
	wiring, err := runtimewire.NewRuntimeWiring(runtimewire.RuntimeInputs{
		RuntimeSettings: launch.RuntimeSettings{
			ActiveSettings: app.Settings, Source: app.Source,
			QuestionsEnabled: true, AutoCompactionEnabled: true,
		},
		FilesystemContext: runtimewirefixture.FilesystemContext(t, root), MainWorkspaceRoot: root,
		Client: client,
	}, runtimewire.RuntimeDependencies{
		Store: store, EventLog: log, ConnectionResolver: resolver, AdmitNano: admit,
		DecisionPermits: semaphore.NewWeighted(int64(app.Settings.Decision.Concurrency)), OnEvent: delivery.onEvent,
		WorkspaceMembership: metadata, ProjectWorkspaceContextReader: metadata,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := wiring.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, input := range instructions {
		reply, err := wiring.Engine.SubmitUserMessage(t.Context(), input)
		if err != nil {
			t.Fatal(err)
		}
		if reply.Content == nil || *reply.Content != "agent answer" {
			t.Fatalf("chat reply = %+v", reply)
		}
	}
	return wiring, client, delivery
}

func removeDecisionDefinition(t *testing.T, service *authservice.BootstrapService) {
	t.Helper()
	if _, err := service.ConfigureConnection(t.Context(), &authpb.ConfigureConnectionRequest{
		Change: &authpb.ConfigureConnectionRequest_RemoveConnectionId{RemoveConnectionId: "decision"},
	}); err != nil {
		t.Fatal(err)
	}
	catalog, err := service.GetConnections(t.Context(), &authpb.GetConnectionsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, entry := range catalog.GetConnections() {
		ids = append(ids, entry.GetId())
	}
	if !slices.Equal(ids, []string{"chat", "nano"}) || !slices.Equal(catalog.GetDefaultSelection().GetIds(), []string{"chat"}) {
		t.Fatalf("Connection inventory after removal: ids=%v default=%v", ids, catalog.GetDefaultSelection())
	}
}
