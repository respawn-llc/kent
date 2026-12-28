package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

func TestBackgroundNoticeSchedulerCancelsQueuedContinuationOnEngineClose(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	eng := mustNewTestEngine(t, mustCreateTestSession(t), cancellationAwareModelClient{started: started}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	eng.backgroundFlow.QueueBackgroundShellContinuation(BackgroundShellEvent{Type: BackgroundShellEventCompleted, ID: "shell", NoticeText: "queued background notice"})
	pendingWorkTestWait(t, started, "background model call")
	closeDone := make(chan error, 1)
	go func() { closeDone <- eng.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("engine close did not cancel and join the background continuation")
	}
	if active := eng.ActiveStepSnapshot(); active != nil {
		t.Fatalf("background continuation remained active after Close: %+v", active)
	}
}

func TestSteerBackgroundContinuationFailureUsesDeveloperErrorFeedback(t *testing.T) {
	store := mustCreateFileTestSession(t)
	engine := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})

	if err := engine.SteerBackgroundContinuationFailure(errors.New("provider unavailable")); err != nil {
		t.Fatalf("steer background continuation failure: %v", err)
	}
	entries := engine.ChatSnapshot().Entries
	if len(entries) != 1 ||
		entries[0].Role != string(transcript.EntryRoleDeveloperErrorFeedback) ||
		entries[0].Text == "" {
		t.Fatalf("background failure entries = %+v, want one developer error feedback entry", entries)
	}

	mustBlockTestEventLogAppends(t, store)
	if err := engine.SteerBackgroundContinuationFailure(errors.New("retry failed")); err == nil {
		t.Fatal("background continuation failure steering swallowed persistence error")
	}
}

func TestBackgroundNoticeSchedulerSchedulingRaceWithEngineCloseDoesNotPanic(t *testing.T) {
	t.Parallel()
	for i := 0; i < 200; i++ {
		eng := mustNewTestEngine(t, mustCreateTestSession(t), cancellationAwareModelClient{started: make(chan struct{})}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
		scheduler := eng.backgroundFlow
		panicErrs := make(chan error, 4)
		start := make(chan struct{})
		var wg sync.WaitGroup

		runSafe := func(fn func()) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					if recovered := recover(); recovered != nil {
						panicErrs <- fmt.Errorf("panic: %v", recovered)
					}
				}()
				<-start
				fn()
			}()
		}

		runSafe(func() {
			scheduler.QueueBackgroundShellContinuation(BackgroundShellEvent{Type: BackgroundShellEventCompleted, ID: "shell", NoticeText: "queued background notice"})
		})
		runSafe(func() {
			scheduler.QueueBackgroundShellContinuation(BackgroundShellEvent{Type: BackgroundShellEventCompleted, ID: "shell", NoticeText: "queued schedule-if-idle"})
			scheduler.ScheduleIfIdle()
		})
		runSafe(func() {
			_ = eng.Close()
		})

		close(start)
		wg.Wait()
		close(panicErrs)
		for err := range panicErrs {
			if err != nil {
				t.Fatalf("iteration %d: %v", i, err)
			}
		}

		closeDone := make(chan struct{})
		go func() {
			_ = eng.Close()
			close(closeDone)
		}()
		select {
		case <-closeDone:
		case <-time.After(runtimeTestSynchronizationTimeout):
			t.Fatalf("iteration %d: close remained blocked after race", i)
		}
	}
}

func TestBackgroundNoticeSchedulerPreservesNoticeWhenMetaContextPreparationFails(t *testing.T) {
	store := mustCreateFileTestSession(t)
	client := &fakeClient{}
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
	mustBlockTestEventLogAppends(t, store)
	scheduler := engine.backgroundFlow

	scheduler.QueueBackgroundShellContinuation(BackgroundShellEvent{Type: BackgroundShellEventCompleted, ID: "shell", NoticeText: "queued background notice"})
	waitEngineLifecycleTasks(t, engine)

	if len(client.calls) != 0 || engine.ChatSnapshot().StreamingError == "" {
		t.Fatal("background notice preparation did not surface its persistence failure before provider dispatch")
	}
	if !scheduler.HasPendingNotices() {
		t.Fatal("background notice was lost after meta-context preparation failed")
	}
}

func TestTerminalBackgroundUpdateQueuesAcrossClosingOrInterruptedStep(t *testing.T) {
	for _, test := range []struct {
		name        string
		interrupted bool
	}{
		{name: "closing"},
		{name: "interrupted", interrupted: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			engine := mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
			stepID, finish := holdActiveTestRun(t, engine, ActiveKindUserTurn)
			if test.interrupted {
				if err := engine.Interrupt(); err != nil {
					t.Fatalf("interrupt Step: %v", err)
				}
			} else {
				engine.stepLifecycle.closeActiveStepQueue(stepID)
			}

			admitted := make(chan error, 1)
			done := make(chan struct{})
			go func() {
				admitted <- engine.HandleBackgroundShellUpdate(BackgroundShellEvent{
					Type:  BackgroundShellEventCompleted,
					ID:    "shell",
					State: "completed",
				}, true)
				close(done)
			}()
			deadline := time.Now().Add(runtimeTestSynchronizationTimeout)
			for !engine.hasPendingRuntimeOperations() {
				if !time.Now().Before(deadline) {
					t.Fatal("timed out waiting for queued background update")
				}
				time.Sleep(time.Millisecond)
			}
			if engine.backgroundFlow.HasPendingNotices() {
				t.Fatal("terminal background continuation queued before its live update was applied")
			}

			finish()
			select {
			case <-done:
			case <-time.After(runtimeTestSynchronizationTimeout):
				t.Fatal("queued background update did not complete after Runtime drain")
			}
			if admissionErr := <-admitted; admissionErr != nil {
				t.Fatalf("open Runtime rejected terminal background update admission: %v", admissionErr)
			}
			deadline = time.Now().Add(runtimeTestSynchronizationTimeout)
			for {
				foundNotice := false
				for _, entry := range engine.ChatSnapshot().Entries {
					if entry.MessageType == llm.MessageTypeBackgroundNotice {
						foundNotice = true
						break
					}
				}
				if foundNotice {
					break
				}
				if !time.Now().Before(deadline) {
					t.Fatalf(
						"terminal background continuation was not eventually persisted; pending=%t",
						engine.backgroundFlow.HasPendingNotices(),
					)
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

func TestTerminalBackgroundUpdateDoesNotQueueWhenRuntimeIsClosed(t *testing.T) {
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	engine.closed.Store(true)

	if err := engine.HandleBackgroundShellUpdate(BackgroundShellEvent{
		Type:  BackgroundShellEventCompleted,
		ID:    "shell",
		State: "completed",
	}, true); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("closed Runtime admission error = %v, want ErrEngineClosed", err)
	}

	if engine.backgroundFlow.HasPendingNotices() {
		t.Fatal("closed Runtime retained a notice for an unrecorded background completion")
	}
}

func TestRuntimeSteeringRejectsClosedEngineWithoutQueueing(t *testing.T) {
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	engine.closed.Store(true)

	err := engine.steerRuntime(
		steering.StreamingErrorUpdated[*outputReducer](nil),
	)
	if !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("closed Runtime steering error = %v, want ErrEngineClosed", err)
	}
	if engine.hasPendingRuntimeOperations() {
		t.Fatal("closed Runtime accepted pending Steering")
	}
}

func TestBackgroundFinalAnswerAppliesRuntimeMutationAtStepBoundary(t *testing.T) {
	providerStarted := make(chan struct{})
	releaseProvider := make(chan struct{})
	client := &hookClient{
		response: llm.Response{
			Assistant: llm.Message{
				Role:    llm.RoleAssistant,
				Phase:   textutil.Value(llm.MessagePhaseFinal),
				Content: textutil.Value("background work handled"),
			},
		},
		beforeReturn: func() error {
			close(providerStarted)
			<-releaseProvider
			return nil
		},
	}
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), client, tools.NewRegistry(), Config{
		Model:                   "gpt-6-sol",
		SupportedThinkingValues: []string{"low", "medium"},
	})
	scheduler := engine.backgroundFlow
	scheduler.queueDeveloperNotice(BackgroundShellEvent{Type: BackgroundShellEventCompleted, ID: "shell", NoticeText: "background process completed"}, false)

	backgroundDone := make(chan error, 1)
	go func() {
		_, err := scheduler.runQueuedNotices(t.Context())
		backgroundDone <- err
	}()
	select {
	case <-providerStarted:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("timed out waiting for background provider request")
	}

	mutationDone := make(chan error, 1)
	go func() {
		mutationDone <- engine.SetThinkingLevel(t.Context(), "low")
	}()
	select {
	case err := <-mutationDone:
		t.Fatalf("Runtime mutation completed during protected background Agent Step: %v", err)
	case <-time.After(25 * time.Millisecond):
	}

	close(releaseProvider)
	select {
	case err := <-mutationDone:
		if err != nil {
			t.Fatalf("apply Runtime mutation at background Step Boundary: %v", err)
		}
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("background Step Boundary stranded the Runtime mutation")
	}
	select {
	case err := <-backgroundDone:
		if err != nil {
			t.Fatalf("background final answer: %v", err)
		}
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("timed out waiting for background final answer")
	}
	if err := engine.SetThinkingLevel(t.Context(), "medium"); err != nil {
		t.Fatalf("apply Runtime mutation after background final answer: %v", err)
	}
}

func TestBackgroundNoticeOwnershipFollowsWriteStdinCompletionCommitReceipt(t *testing.T) {
	for _, tt := range []struct {
		name        string
		block       bool
		wantPending bool
	}{
		{name: "committed"},
		{name: "uncommitted append failure", block: true, wantPending: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := mustCreateFileTestSession(t)
			engine := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
			stepID, finish := holdActiveTestRun(t, engine, ActiveKindUserTurn)
			defer finish()
			scheduler := engine.backgroundFlow
			call := prepareWriteStdinResultGroupCall(t, engine, stepID)

			scheduler.QueueBackgroundShellContinuation(BackgroundShellEvent{Type: BackgroundShellEventCompleted, NoticeText: "queued background notice", ID: "42"})
			if tt.block {
				blocker := mustBlockTestEventLogAppends(t, store)
				defer func() {
					if err := blocker.Restore(); err != nil {
						t.Errorf("restore event-log appends: %v", err)
					}
				}()
			}

			err := reportAndFlushSingleResult(t, engine, stepID, call, tools.Result{
				CallID:                       call.ID,
				Name:                         toolspec.ToolWriteStdin,
				Output:                       json.RawMessage(`{"background_session_id":42,"background_running":false,"backgrounded":true}`),
				CompletedBackgroundSessionID: textutil.Value(42),
			})
			if tt.block {
				if fatal, ok := resultGroupFatalFromError(err); !ok || fatal.Committed {
					t.Fatalf("blocked append error = %v, want uncommitted result group failure", err)
				}
			} else if err != nil {
				t.Fatalf("persist committed completion: %v", err)
			}
			if got := scheduler.HasPendingNotices(); got != tt.wantPending {
				t.Fatalf("pending notice after completion = %t, want %t", got, tt.wantPending)
			}
		})
	}
}

func TestInvalidWriteStdinCompletionProvenanceFailsWithoutPersistence(t *testing.T) {
	for _, test := range []struct {
		name  string
		debug bool
	}{
		{name: "production", debug: false},
		{name: "debug", debug: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := mustCreateFileTestSession(t)
			engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{
				Model: "gpt-6-sol",
				Debug: test.debug,
			})
			stepID, finish := holdActiveTestRun(t, engine, ActiveKindUserTurn)
			defer finish()
			call := prepareWriteStdinResultGroupCall(t, engine, stepID)
			persist := func() error {
				return reportAndFlushSingleResult(t, engine, stepID, call, tools.Result{
					CallID:                       call.ID,
					Name:                         toolspec.ToolWriteStdin,
					Output:                       json.RawMessage(`{"error":"invalid completion"}`),
					IsError:                      true,
					CompletedBackgroundSessionID: textutil.Value(0),
				})
			}

			if test.debug {
				defer func() {
					recovered := recover()
					var provenanceErr invalidBackgroundCompletionProvenanceError
					panicErr, ok := recovered.(error)
					if !ok || !errors.As(panicErr, &provenanceErr) {
						t.Fatalf("debug invalid completion panic = %v, want typed provenance error", recovered)
					}
				}()
				_ = persist()
				t.Fatal("debug invalid completion did not panic")
			}

			err := persist()
			var provenanceErr invalidBackgroundCompletionProvenanceError
			if fatal, ok := resultGroupFatalFromError(err); !ok || fatal.Committed || !errors.As(err, &provenanceErr) {
				t.Fatalf("persist invalid completion error = %v, want uncommitted group with typed provenance error", err)
			}
			if _, found := engine.transcriptRuntimeState().ToolCompletionSnapshot(call.ID); found {
				t.Fatal("invalid completion provenance was applied to runtime state")
			}
		})
	}
}

func prepareWriteStdinResultGroupCall(t *testing.T, engine *Engine, stepID string) llm.ToolCall {
	t.Helper()
	call := llm.ToolCall{
		ID:    "write-stdin-call",
		Name:  string(toolspec.ToolWriteStdin),
		Input: json.RawMessage(`{"session_id":42,"chars":""}`),
	}
	if err := seedMessages(engine, &stepID, steeringMessageEventNone, llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}}); err != nil {
		t.Fatalf("persist write_stdin call: %v", err)
	}
	recordResultGroupTestCallStart(t, engine, stepID, call)
	return call
}

func TestFlushPendingBackgroundNoticesContinuesAfterCommittedObserverFailure(t *testing.T) {
	observerErr := errors.New("background notice observer failed")
	gate := sessiontest.NewPersistenceGate(runtimeTestSessionPersistence)
	store := mustCreateFileTestSessionAt(t, t.TempDir(), session.WithPersistenceObserver(gate))
	engine := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	stepID, finish := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer finish()
	scheduler := engine.backgroundFlow
	for _, sessionID := range []string{"first", "second"} {
		scheduler.QueueBackgroundShellContinuation(BackgroundShellEvent{Type: BackgroundShellEventCompleted, NoticeText: sessionID + " notice", ID: sessionID})
	}
	gate.FailAfterCommit(observerErr)

	_, err := scheduler.flushPendingNotices(stepID)
	if !errors.Is(err, observerErr) {
		t.Fatalf("flush error = %v, want observer failure", err)
	}
	pending := scheduler.pendingSnapshot()
	if len(pending) != 0 {
		t.Fatalf("pending notices after committed observer failure = %+v, want both commits settled", pending)
	}
	committedNoticeIDs := map[string]bool{}
	for _, message := range engine.transcriptRuntimeState().SnapshotMessages() {
		if message.MessageType == nil || *message.MessageType != llm.MessageTypeBackgroundNotice || message.Name == nil {
			continue
		}
		committedNoticeIDs[*message.Name] = true
	}
	if !committedNoticeIDs["first"] || !committedNoticeIDs["second"] {
		t.Fatalf("committed background notice IDs = %+v, want both ordered completions", committedNoticeIDs)
	}
}
