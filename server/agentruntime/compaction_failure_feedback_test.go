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

func TestRegularCompactionRetriesProviderOverloadThroughManualCompaction(t *testing.T) {
	for _, mode := range []string{"native", "local"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				overload := &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload}
				client := &fakeCompactionClient{
					errors: []error{nil},
					responses: []llm.Response{
						finalOutputItemResponse("initial answer"),
					},
				}
				if mode == "native" {
					client.compactionErrors = []error{overload, nil}
					client.compactionResponses = []llm.CompactionResponse{remoteCompactionReplacement(100, 10, 200_000)}
				} else {
					client.errors = []error{nil, overload, nil}
					client.responses = append(client.responses, finalOutputItemResponse("summary"))
				}
				engine := mustNewTestEngine(t, mustCreateTestSession(t), client, newTestToolRegistry(t), Config{
					Model: "gpt-6-sol", CompactionMode: mode,
				})
				if _, err := engine.SubmitUserMessage(t.Context(), "prepare regular compaction"); err != nil {
					t.Fatalf("complete initial Agent Step: %v", err)
				}

				startedAt := time.Now()
				scheduleManualCompactionAndWait(t, engine)
				if elapsed := time.Since(startedAt); elapsed != 20*time.Second {
					t.Fatalf("compaction recovery elapsed = %s, want initial overload wait", elapsed)
				}

				client.mu.Lock()
				defer client.mu.Unlock()
				if mode == "native" {
					if len(client.compactionCalls) != 2 || len(client.calls) != 1 {
						t.Fatalf("native compaction/provider calls = %d/%d, want two/one", len(client.compactionCalls), len(client.calls))
					}
					if !reflect.DeepEqual(client.compactionCalls[0], client.compactionCalls[1]) {
						t.Fatal("native compaction retry did not reuse its prepared request")
					}
					return
				}
				if len(client.calls) != 3 || len(client.compactionCalls) != 0 {
					t.Fatalf("local compaction/provider calls = %d/%d, want three/zero", len(client.calls), len(client.compactionCalls))
				}
				if !reflect.DeepEqual(client.calls[1], client.calls[2]) {
					t.Fatal("local compaction retry did not reuse its prepared request")
				}
			})
		})
	}
}

func TestRegularCompactionVetoReturnsOriginalProviderError(t *testing.T) {
	for _, mode := range []string{"native", "local"} {
		t.Run(mode, func(t *testing.T) {
			veto := &llm.ProviderAPIError{
				ProviderID: "grok-cli-proxy", Code: llm.UnifiedErrorCodeProviderOverload,
				RetryVeto: true, Message: "proxy declined retry",
			}
			client := &fakeCompactionClient{
				errors:    []error{nil},
				responses: []llm.Response{finalOutputItemResponse("initial answer")},
			}
			if mode == "native" {
				client.compactionErrors = []error{veto}
				client.compactionResponses = []llm.CompactionResponse{remoteCompactionReplacement(100, 10, 200_000)}
			} else {
				client.errors = []error{nil, veto}
				client.responses = []llm.Response{finalOutputItemResponse("initial answer")}
			}
			var events []Event
			engine := mustNewTestEngine(t, mustCreateTestSession(t), client, newTestToolRegistry(t), Config{
				Model: "gpt-6-sol", CompactionMode: mode,
				OnEvent: func(event Event) { events = append(events, event) },
			})
			if _, err := engine.SubmitUserMessage(t.Context(), "prepare compaction"); err != nil {
				t.Fatalf("complete initial Agent Step: %v", err)
			}

			scheduleManualCompactionAndWait(t, engine)
			var failureEvents int
			for _, event := range events {
				if event.Kind != EventCompactionFailed {
					continue
				}
				failureEvents++
				if event.Compaction == nil || event.Compaction.Error != veto.Error() {
					t.Fatalf("compaction veto error = %q, want original provider error %q", event.Compaction.Error, veto.Error())
				}
			}
			if failureEvents != 1 {
				t.Fatalf("compaction failure events = %d, want one", failureEvents)
			}

			client.mu.Lock()
			defer client.mu.Unlock()
			if mode == "native" {
				if len(client.compactionCalls) != 1 || len(client.calls) != 1 {
					t.Fatalf("native compaction/provider calls = %d/%d, want one/one", len(client.compactionCalls), len(client.calls))
				}
				return
			}
			if len(client.calls) != 2 || len(client.compactionCalls) != 0 {
				t.Fatalf("local compaction/provider calls = %d/%d, want two/zero", len(client.calls), len(client.compactionCalls))
			}
		})
	}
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
