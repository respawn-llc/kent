package runtimewire

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"core/internal/testharness/scriptedllm"
	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/llm"
	"core/shared/config"
	"core/shared/textutil"
	"core/shared/transcriptmodel"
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
			wiring, client, delivery := seedDecisionCompaction(t, native.URL, false, nil, tc.instructions)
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
	wiring, client, _ := seedDecisionCompaction(t, native.URL, true, nil, decisionTestInstructions)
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
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(native.Close)
	decisionAuth := transcript.DecisionNotice{Reason: transcript.DecisionAuthentication, Connection: "decision"}
	nanoFallback := transcript.DecisionNotice{Reason: transcript.DecisionFallback, Connection: "decision"}
	for _, tc := range []struct {
		name     string
		nanoErr  error
		warnings []transcript.DecisionNotice
		selected bool
	}{
		{
			name: "Nano recovers", selected: true,
			warnings: []transcript.DecisionNotice{decisionAuth, nanoFallback},
		},
		{
			name: "Nano credentials rejected",
			nanoErr: &llm.AuthError{ConnectionID: textutil.Value(config.ConnectionID("nano")), Err: &llm.ProviderAPIError{
				Code: llm.UnifiedErrorCodeAuthentication, StatusCode: textutil.Value(http.StatusUnauthorized),
			}},
			warnings: []transcript.DecisionNotice{
				decisionAuth, nanoFallback,
				{Reason: transcript.DecisionAuthentication, Connection: "nano"},
				{Reason: transcript.DecisionSelectionFailure, Connection: "decision"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wiring, client, delivery := seedDecisionCompaction(t, native.URL, true, func() (llm.NanoInvocation, error) {
				return func(_ context.Context, _ config.Settings, prepare llm.NanoPrepareRequest) (llm.Response, error) {
					if _, err := prepare(decisionNanoTarget()); err != nil {
						return llm.Response{}, err
					}
					if tc.nanoErr != nil {
						return llm.Response{}, tc.nanoErr
					}
					return llm.Response{Assistant: llm.Message{Content: textutil.Value(`{"m1":0,"m2":1,"m3":0}`)}}, nil
				}, nil
			}, decisionTestInstructions)
			compactDecisionSession(t, wiring)
			delivery.assertWarnings(t, tc.warnings)
			assertDecisionReminder(t, wiring, client, tc.selected)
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
	wiring, _, delivery := seedDecisionCompaction(t, native.URL, true, func() (llm.NanoInvocation, error) {
		return func(_ context.Context, _ config.Settings, prepare llm.NanoPrepareRequest) (llm.Response, error) {
			nanoCalls.Add(1)
			if _, err := prepare(decisionNanoTarget()); err != nil {
				return llm.Response{}, err
			}
			return llm.Response{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeContextLengthOverflow}
		}, nil
	}, decisionTestInstructions)
	compactDecisionSession(t, wiring)
	if native, nano := nativeCalls.Load(), nanoCalls.Load(); native != 1 || nano != 1 {
		t.Errorf("Decision requests after Nano overflow: native=%d Nano=%d, want one each", native, nano)
	}
	delivery.assertWarnings(t, []transcript.DecisionNotice{
		{Reason: transcript.DecisionFallback, Connection: "decision"},
		{Reason: transcript.DecisionSelectionFailure, Connection: "decision"},
	})
}

func writeDecisionSelection(w http.ResponseWriter) {
	_, _ = io.WriteString(w, `{"answers":{"m1":{"type":"noul","noul":0},"m2":{"type":"noul","noul":1},"m3":{"type":"noul","noul":0}}}`)
}

func compactDecisionSession(t *testing.T, wiring *RuntimeWiring) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := wiring.Engine.CompactContext(ctx, ""); err != nil {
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
	mu   sync.Mutex
	rows []runtime.TranscriptCommittedRowFact
}

func (d *decisionWarningDelivery) onEvent(event runtime.Event) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, row := range runtime.TranscriptCommittedRowFactsFromEvent(event) {
		if row.Notice != nil && row.Notice.Decision != nil {
			d.rows = append(d.rows, row)
		}
	}
}

func (d *decisionWarningDelivery) assertWarnings(t *testing.T, want []transcript.DecisionNotice) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	var got []transcript.DecisionNotice
	for _, row := range d.rows {
		if row.Visibility != transcript.EntryVisibilityOngoing {
			t.Errorf("Decision warning %s visibility = %s, want ongoing", row.Notice.Decision.Reason, row.Visibility)
		}
		got = append(got, *row.Notice.Decision)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("transcript Decision warnings = %+v, want %+v", got, want)
	}
}

func assertDecisionReminder(t *testing.T, wiring *RuntimeWiring, client *scriptedllm.Client, want bool) {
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

func decisionNanoTarget() llm.NanoTarget {
	return llm.NanoTarget{Settings: config.Settings{Model: "gpt-5-nano", Connection: config.SingleConnection("nano")}}
}

func seedDecisionCompaction(t *testing.T, endpoint string, enabled bool, nano llm.NanoAdmission, instructions []string) (*RuntimeWiring, *scriptedllm.Client, *decisionWarningDelivery) {
	t.Helper()
	root := t.TempDir()
	store := newRuntimeWireSession(t, root, "decisions")
	steps := make([]scriptedllm.Step, len(instructions))
	for i := range steps {
		steps[i] = scriptedllm.FinalAnswer("agent answer")
	}
	steps = append(steps, scriptedllm.FinalAnswer("compaction summary"), scriptedllm.FinalAnswer("continuation answer"))
	client := scriptedllm.NewClient(scriptedllm.Script{Steps: steps})
	active := testsetup.ProviderSettings(runtimeWireShellSettings(config.ShellPostprocessingModeNone, nil))
	active.CompactionMode = config.CompactionModeLocal
	active.Decision = config.DecisionSettings{
		Enabled: enabled, Threshold: 0.65, Connection: config.SingleConnection("decision"),
		Model: textutil.Value("jev-latest"), NanoFallback: nano != nil,
	}
	active.Connections["decision"] = config.ProviderConnection{Protocol: config.ConnectionSystemOne, Endpoint: &endpoint}
	if nano != nil {
		target := decisionNanoTarget()
		active.Nano = &config.NanoSettings{Connection: target.Settings.Connection, Model: &target.Settings.Model}
		active.Connections["nano"] = config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: &endpoint}
	}
	delivery := &decisionWarningDelivery{}
	wiring, err := newTestRuntimeWiringWithBackground(t, store, materializedRuntimeWireEventLog(t, store), active, nil, nil, nil, nil,
		requiredRuntimeWireTestOptions(RuntimeWiringOptions{
			FilesystemContext: runtimeWireFilesystemContext(t, root), GlobalConfigDir: t.TempDir(), Client: client, AdmitNano: nano, OnEvent: delivery.onEvent,
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := wiring.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, input := range instructions {
		if _, err := wiring.Engine.SubmitUserMessage(t.Context(), input); err != nil {
			t.Fatal(err)
		}
	}
	return wiring, client, delivery
}
