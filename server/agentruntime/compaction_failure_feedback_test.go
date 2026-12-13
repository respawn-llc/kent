package runtime

import (
	"encoding/json"
	"reflect"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"core/server/llm"
	"core/server/tools"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

func TestFailedAutoCompactionPersistsOneErrorAndPublishesFailureStatus(t *testing.T) {
	client := &fakeCompactionClient{responses: []llm.Response{{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("working")},
		ToolCalls: []llm.ToolCall{{
			ID: "call_1", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{"command":"pwd"}`),
		}},
		Usage: llm.Usage{
			InputTokens: textutil.Value(390_000), WindowTokens: 400_000,
			ContextUsage: &llm.ContextUsage{Tokens: 390_000, MeasurementPoint: llm.ContextMeasurementInput},
		},
	}}}
	var events []Event
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, newTestToolRegistry(t, tools.HandlerRegistration{
		ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand},
	}), Config{
		Model: "gpt-6-sol", CompactionMode: "local",
		OnEvent: func(event Event) { events = append(events, event) },
	})

	if _, err := engine.SubmitUserMessage(t.Context(), "run tools"); err == nil {
		t.Fatal("empty local compaction summary succeeded")
	}
	assertSingleDurableCompactionFailure(t, engine, events, compactionModeAuto)
	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.calls) != 2 {
		t.Fatalf("model calls = %d, want generation and one failed local compaction", len(client.calls))
	}
}

func TestFailedManualCompactionPersistsOneErrorAndPublishesFailureStatus(t *testing.T) {
	client := &fakeCompactionClient{responses: []llm.Response{{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done")},
	}}}
	var events []Event
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, newTestToolRegistry(t), Config{
		Model: "gpt-6-sol", CompactionMode: "local",
		OnEvent: func(event Event) { events = append(events, event) },
	})
	if _, err := engine.SubmitUserMessage(t.Context(), "input"); err != nil {
		t.Fatalf("complete initial Agent Step: %v", err)
	}
	scheduleManualCompactionAndWait(t, engine)
	assertSingleDurableCompactionFailure(t, engine, events, compactionModeManual)
}

func TestFailedEagerCompactionPersistsOneErrorWithoutFailingSuccessfulTurn(t *testing.T) {
	client := &fakeCompactionClient{errors: []error{nil, &llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(503), Code: llm.UnifiedErrorCodeProviderOverload}}, responses: []llm.Response{{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done")},
		Usage: llm.Usage{
			InputTokens: textutil.Value(390_000), WindowTokens: 400_000,
			ContextUsage: &llm.ContextUsage{Tokens: 390_000, MeasurementPoint: llm.ContextMeasurementInput},
		},
	}}}
	var eventsMu sync.Mutex
	var events []Event
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, newTestToolRegistry(t), Config{
		Model: "gpt-6-sol", CompactionMode: "local",
		OnEvent: func(event Event) {
			eventsMu.Lock()
			defer eventsMu.Unlock()
			events = append(events, event)
		},
	})
	if _, err := engine.SubmitUserMessage(t.Context(), "input"); err != nil {
		t.Fatalf("preceding successful turn failed: %v", err)
	}
	waitEngineLifecycleTasks(t, engine)
	eventsMu.Lock()
	completedEvents := slices.Clone(events)
	eventsMu.Unlock()
	assertSingleDurableCompactionFailure(t, engine, completedEvents, compactionModeAuto)
	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.calls) != 2 {
		t.Fatalf("model calls = %d, want generation and one failed eager compaction", len(client.calls))
	}
}

func TestRegularNativeCompactionRetriesProviderOverload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &fakeCompactionClient{compactionErrors: []error{
			&llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload},
			nil,
		}}
		engine := mustNewTestEngine(t, mustCreateTestSession(t), client, newTestToolRegistry(t), Config{
			Model: "gpt-6-sol", CompactionMode: "native",
		})
		stepID := runtimeTestStepID("native-compaction-overload")
		startedAt := time.Now()
		err := runTestActiveStep(engine, stepID, func() error {
			request, err := engine.compactionRequest(t.Context(), llm.ItemsFromMessages([]llm.Message{
				{Role: llm.RoleUser, Content: textutil.Value("history")},
			}), "summarize")
			if err != nil {
				return err
			}
			_, err = engine.compactWithRetry(t.Context(), stepID, newObservedModelClient(client), request, modelRequestRetriesAllowed)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(client.compactionCalls) != 2 || time.Since(startedAt) != 20*time.Second {
			t.Fatalf("native compaction calls=%d elapsed=%s, want retry after 20s", len(client.compactionCalls), time.Since(startedAt))
		}
		if !reflect.DeepEqual(client.compactionCalls[0], client.compactionCalls[1]) {
			t.Fatal("native compaction retry did not reuse its prepared request")
		}
	})
}

func TestRegularLocalCompactionRetriesProviderOverload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &fakeCompactionClient{
			errors: []error{
				&llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload},
				nil,
			},
			responses: []llm.Response{{
				Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("summary")},
			}},
		}
		engine := mustNewTestEngine(t, mustCreateTestSession(t), client, newTestToolRegistry(t), Config{
			Model: "gpt-6-sol", CompactionMode: "local",
		})
		stepID := runtimeTestStepID("local-compaction-overload")
		startedAt := time.Now()
		var result compactionResult
		err := runTestActiveStep(engine, stepID, func() error {
			factory, err := engine.localCompactionDispatchRequestFactory(stepID)
			if err != nil {
				return err
			}
			var compactErr error
			result, compactErr = engine.compactLocal(
				t.Context(),
				stepID,
				llm.ItemsFromMessages([]llm.Message{{Role: llm.RoleUser, Content: textutil.Value("history")}}),
				"summarize",
				factory,
				modelRequestRetriesAllowed,
			)
			return compactErr
		})
		if err != nil {
			t.Fatal(err)
		}
		if result.engine != "local" || len(client.calls) != 2 || time.Since(startedAt) != 20*time.Second {
			t.Fatalf("local compaction engine=%q calls=%d elapsed=%s, want retry after 20s", result.engine, len(client.calls), time.Since(startedAt))
		}
		if !reflect.DeepEqual(client.calls[0], client.calls[1]) {
			t.Fatal("local compaction retry did not reuse its prepared request")
		}
	})
}

func TestFailedManualCompactionPublishesStatusWhenErrorPersistenceFails(t *testing.T) {
	store := mustCreateFileTestSession(t)
	client := &compactionCallbackClient{fakeCompactionClient: &fakeCompactionClient{
		responses: []llm.Response{{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done")},
		}},
		compactionErr: llm.ErrInvalidRequest,
	}}
	var events []Event
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{
		Model: "gpt-6-sol", CompactionMode: "native",
		OnEvent: func(event Event) { events = append(events, event) },
	})
	if _, err := engine.SubmitUserMessage(t.Context(), "input"); err != nil {
		t.Fatalf("complete initial Agent Step: %v", err)
	}
	client.onCompact = func() {
		blocker := mustBlockTestEventLogAppends(t, store)
		t.Cleanup(func() {
			if err := blocker.Restore(); err != nil {
				t.Errorf("restore event-log appends: %v", err)
			}
		})
	}
	scheduleManualCompactionAndWait(t, engine)
	failures := 0
	for _, event := range events {
		if event.Kind == EventCompactionFailed {
			failures++
			if event.Compaction == nil || event.Compaction.Error == "" {
				t.Fatalf("missing failure details: %+v", event)
			}
		}
	}
	if failures != 1 {
		t.Fatalf("compaction failure events = %d, want one", failures)
	}
	if engine.ChatSnapshot().StreamingError == "" {
		t.Fatal("failed error persistence left no operator-visible diagnostic")
	}
}

func TestFailedStandaloneCompactionPersistsOneErrorAndPublishesFailureStatus(t *testing.T) {
	for _, test := range []struct {
		name string
		mode compactionMode
		run  func(*Engine) error
	}{
		{
			name: "workflow", mode: compactionModeWorkflowPostCompletion,
			run: func(engine *Engine) error {
				_, err := engine.CompactContextForWorkflowPostCompletion(t.Context())
				return err
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeCompactionClient{responses: []llm.Response{{
				Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done")},
			}}}
			var events []Event
			engine := mustNewTestEngine(t, mustCreateTestSession(t), client, newTestToolRegistry(t), Config{
				Model: "gpt-6-sol", CompactionMode: "local",
				OnEvent: func(event Event) { events = append(events, event) },
			})
			if _, err := engine.SubmitUserMessage(t.Context(), "input"); err != nil {
				t.Fatalf("complete initial Agent Step: %v", err)
			}
			if err := test.run(engine); err == nil {
				t.Fatal("empty local compaction summary succeeded")
			}
			assertSingleDurableCompactionFailure(t, engine, events, test.mode)
		})
	}
}

func assertSingleDurableCompactionFailure(t *testing.T, engine *Engine, events []Event, mode compactionMode) {
	t.Helper()
	failures := 0
	for _, event := range events {
		if event.Kind != EventCompactionFailed {
			continue
		}
		failures++
		if event.Compaction == nil || event.Compaction.Mode != string(mode) || event.Compaction.Error == "" {
			t.Fatalf("missing typed compaction failure details: %+v", event)
		}
	}
	if failures != 1 {
		t.Fatalf("compaction failure status events = %d, want one", failures)
	}
	errors := 0
	for _, row := range mustNewestTranscriptFacts(t, engine) {
		if row.Notice == nil || row.Notice.Severity != transcript.NoticeSeverityError {
			continue
		}
		errors++
		if row.Notice.DiagnosticDetail == "" && (row.Notice.LegacyText == nil || *row.Notice.LegacyText == "") {
			t.Fatalf("durable error has no diagnostic: %+v", row)
		}
	}
	if errors != 1 {
		t.Fatalf("durable compaction errors = %d, want one", errors)
	}
}
