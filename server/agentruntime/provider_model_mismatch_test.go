package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	"core/shared/modelcontract"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

func TestAcceptedResponsePersistsProviderModelMismatchAndAdjustedUsage(t *testing.T) {
	for _, test := range []struct {
		name       string
		debug      bool
		visibility transcript.EntryVisibility
	}{
		{name: "detail by default", visibility: transcript.EntryVisibilityDetail},
		{name: "ongoing in debug", debug: true, visibility: transcript.EntryVisibilityOngoing},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := mustCreateFileTestSession(t)
			response := finalTextResponse("done")
			response.ProviderEvidence.ServedModel = stringPointer("served-model")
			response.Usage = llm.Usage{InputTokens: textutil.Value(42), OutputTokens: textutil.Value(3), WindowTokens: 200000, ContextUsage: &llm.ContextUsage{Tokens: 42, MeasurementPoint: llm.ContextMeasurementInput}}
			engine := mustNewTestEngine(t, store, &fakeClient{responses: []llm.Response{response}}, newTestToolRegistry(t), Config{
				Model: "requested-model",
				Debug: test.debug,
			})
			if _, err := runStepLoopInActiveTestRun(t, context.Background(), engine); err != nil {
				t.Fatal(err)
			}
			warnings := providerModelMismatchWarnings(t, store)
			if len(warnings) != 1 {
				t.Fatalf("provider-model mismatch warning count = %d, want one", len(warnings))
			}
			warning := warnings[0]
			if warning.Visibility != test.visibility ||
				warning.ProviderModelMismatch.RequestedModel != "requested-model" ||
				warning.ProviderModelMismatch.ServedModel != "served-model" {
				t.Fatalf("warning = %+v", warning)
			}
			if usage := store.Meta().UsageState; usage == nil || usage.InputTokens == nil || *usage.InputTokens != 42 {
				t.Fatalf("usage state = %+v, want accepted response usage", store.Meta().UsageState)
			}
		})
	}
}

func TestAcceptedResponseWithoutModelMismatch(t *testing.T) {
	for _, test := range []struct {
		name        string
		servedModel *string
	}{
		{name: "absent served model"},
		{name: "same model", servedModel: stringPointer("requested-model")},
		{name: "normalized same model", servedModel: stringPointer(" requested-model ")},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := mustCreateFileTestSession(t)
			response := finalTextResponse("done")
			response.ProviderEvidence.ServedModel = test.servedModel
			engine := mustNewTestEngine(t, store, &fakeClient{responses: []llm.Response{response}}, newTestToolRegistry(t), Config{
				Model: "requested-model",
			})
			if _, err := runStepLoopInActiveTestRun(t, context.Background(), engine); err != nil {
				t.Fatal(err)
			}
			if warnings := providerModelMismatchWarnings(t, store); len(warnings) != 0 {
				t.Fatalf("provider-model mismatch warning count = %d, want none", len(warnings))
			}
		})
	}
}

func TestConsecutiveAcceptedToolLoopResponsesPersistOneMismatchEach(t *testing.T) {
	store := mustCreateFileTestSession(t)
	first := commentaryResponse("working", llm.ToolCall{ID: "call-1", Name: "exec_command", Input: json.RawMessage(`{"cmd":"true"}`)})
	first.ProviderEvidence.ServedModel = stringPointer("served-model")
	second := finalTextResponse("done")
	second.ProviderEvidence.ServedModel = stringPointer("served-model")
	engine := mustNewTestEngine(t, store, &fakeClient{responses: []llm.Response{first, second}}, newTestToolRegistry(t,
		tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand}}), Config{Model: "requested-model"})
	if _, err := runStepLoopInActiveTestRun(t, context.Background(), engine); err != nil {
		t.Fatal(err)
	}
	if warnings := providerModelMismatchWarnings(t, store); len(warnings) != 1 {
		t.Fatalf("provider-model mismatch warning count = %d, want one", len(warnings))
	}
}
func TestQueuedAgentSteerStartsNewMismatchWarningStep(t *testing.T) {
	first := commentaryResponse("working", llm.ToolCall{ID: "call-1", Name: "exec_command", Input: json.RawMessage(`{"cmd":"true"}`)})
	first.ProviderEvidence.ServedModel = stringPointer("served-model")
	second := finalTextResponse("done")
	second.ProviderEvidence.ServedModel = stringPointer("served-model")
	client, started, release := newGatedHookClient(first, second)
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), client,
		newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand}}),
		Config{Model: "requested-model"})
	done := make(chan error, 1)
	go func() {
		_, err := engine.SubmitUserMessage(context.Background(), "start")
		done <- err
	}()
	<-started
	steer := NewAgentSteer(runtimeids.SessionIdentity{ID: runtimeids.NewSessionID()}, "new instructions")
	queued := make(chan error, 1)
	go func() {
		_, _, accepted, err := engine.QueueAgentSteerForActiveRun(context.Background(), runtimeids.NewQueueItemID().String(), steer, nil)
		if err == nil && !accepted {
			err = errors.New("queue Agent Steer was not accepted")
		}
		queued <- err
	}()
	release()
	if err := <-queued; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if warnings := providerModelMismatchWarnings(t, engine.store); len(warnings) != 2 {
		t.Fatalf("provider-model mismatch warning count = %d, want one per Agent Step", len(warnings))
	}
}
func TestAcceptedResponsePersistenceAttemptsWarningAndUsageIndependently(t *testing.T) {
	stepID := runtimeTestStepID("step-1")
	t.Run("warning failure still attempts usage", func(t *testing.T) {
		warningErr := errors.New("warning observer failed")
		store, engine, gate := newAcceptedPersistenceTest(t)
		baselineSequence := store.Meta().LastSequence
		gate.FailWhen(func(snapshot session.PersistedStoreSnapshot) bool {
			return snapshot.Meta.LastSequence > baselineSequence && snapshot.Meta.UsageState == nil
		}, warningErr)
		_, err := engine.commitAcceptedResponseCandidate(stepID, acceptedMismatchCandidate(), false)
		requireErrorIs(t, err, warningErr)
		if store.Meta().UsageState == nil {
			t.Fatal("usage checkpoint was not attempted after warning failure")
		}
	})
	t.Run("usage failure follows warning", func(t *testing.T) {
		usageErr := errors.New("usage observer failed")
		store, engine, gate := newAcceptedPersistenceTest(t)
		gate.FailWhen(func(snapshot session.PersistedStoreSnapshot) bool {
			return snapshot.Meta.UsageState != nil
		}, usageErr)
		_, err := engine.commitAcceptedResponseCandidate(stepID, acceptedMismatchCandidate(), false)
		requireErrorIs(t, err, usageErr)
		if warnings := providerModelMismatchWarnings(t, store); len(warnings) != 1 {
			t.Fatalf("provider-model mismatch warning count = %d, want one", len(warnings))
		}
	})
	t.Run("both failures surface", func(t *testing.T) {
		usageErr := errors.New("usage observer failed")
		store, engine, gate := newAcceptedPersistenceTest(t)
		gate.FailWhen(func(snapshot session.PersistedStoreSnapshot) bool {
			return snapshot.Meta.UsageState != nil
		}, usageErr)
		blocker := mustBlockTestEventLogAppends(t, store)
		_, err := engine.commitAcceptedResponseCandidate(stepID, acceptedMismatchCandidate(), false)
		requireErrorIs(t, err, usageErr)
		joined, ok := err.(interface{ Unwrap() []error })
		if !ok || len(joined.Unwrap()) != 2 {
			t.Fatalf("commit error = %v, want both independent persistence failures", err)
		}
		if restoreErr := blocker.Restore(); restoreErr != nil {
			t.Fatalf("restore event log appends: %v", restoreErr)
		}
	})
}
func newAcceptedPersistenceTest(t *testing.T) (*session.Store, *Engine, *sessiontest.PersistenceGate) {
	t.Helper()
	gate := sessiontest.NewPersistenceGate(runtimeTestSessionPersistence)
	store := mustCreateFileTestSessionAt(t, t.TempDir(), session.WithPersistenceObserver(gate))
	return store, mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{Model: "requested-model"}), gate
}
func requireErrorIs(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v, want %v", got, want)
	}
}
func acceptedMismatchCandidate() successfulRequestCandidate {
	return successfulRequestCandidate{
		response: llm.Response{
			ProviderEvidence: modelcontract.ProviderUsageEvidence{ServedModel: stringPointer("served-model")},
			Usage:            llm.Usage{InputTokens: textutil.Value(42), OutputTokens: textutil.Value(3), WindowTokens: 200000, ContextUsage: &llm.ContextUsage{Tokens: 42, MeasurementPoint: llm.ContextMeasurementInput}},
		},
		requestedModel:          "requested-model",
		estimatedProviderTokens: 17,
	}
}
func providerModelMismatchWarnings(t *testing.T, store *session.Store) []storedLocalEntry {
	t.Helper()
	events, err := collectTestEventRecords(store)
	if err != nil {
		t.Fatalf("collect events: %v", err)
	}
	var warnings []storedLocalEntry
	for _, event := range events {
		if event.Kind == "local_entry" {
			entry := persistedLocalEntryForTest(t, event)
			if entry.ProviderModelMismatch != nil {
				warnings = append(warnings, entry)
			}
		}
	}
	return warnings
}
