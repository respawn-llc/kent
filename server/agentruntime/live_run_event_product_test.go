package runtime

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

func TestEnginePublishesLiveRunTerminalFactsThroughSubmitSeam(t *testing.T) {
	t.Parallel()
	t.Run("completed final answer", func(t *testing.T) {
		store := mustCreateTestSession(t)
		events := &liveRunEventCollector{}
		eng := mustNewTestEngine(t, store, &fakeClient{responses: []llm.Response{finalTextResponse("done")}}, tools.NewRegistry(), Config{
			Model:   "gpt-6-sol",
			OnEvent: events.accept,
		})

		if _, err := eng.SubmitUserMessage(t.Context(), "finish"); err != nil {
			t.Fatalf("SubmitUserMessage: %v", err)
		}
		result := events.single(t)
		if result.Status != RunStatusCompleted ||
			result.ResultKind != LiveRunResultAssistantFinalAnswer ||
			messageContent(result.AssistantMessage) != "done" {
			t.Fatalf("result = %+v", result)
		}
	})

	t.Run("runtime failure", func(t *testing.T) {
		store := mustCreateTestSession(t)
		failure := errors.Join(llm.ErrInvalidRequest, errors.New("provider failed"))
		events := &liveRunEventCollector{}
		eng := mustNewTestEngine(t, store, &fakeClient{errors: []error{failure}}, tools.NewRegistry(), Config{
			Model:   "gpt-6-sol",
			OnEvent: events.accept,
		})

		if _, err := eng.SubmitUserMessage(t.Context(), "fail"); !errors.Is(err, failure) {
			t.Fatalf("SubmitUserMessage error = %v, want %v", err, failure)
		}
		result := events.single(t)
		if result.Status != RunStatusFailed ||
			!errors.Is(result.Error, failure) {
			t.Fatalf("result = %+v", result)
		}
	})

	t.Run("completed blank final", func(t *testing.T) {
		store := mustCreateTestSession(t)
		events := &liveRunEventCollector{}
		eng := mustNewTestEngine(t, store, &fakeClient{responses: []llm.Response{{
			Assistant: llm.Message{
				Role:    llm.RoleAssistant,
				Phase:   textutil.Value(llm.MessagePhaseFinal),
				Content: textutil.Value(""),
			},
			Usage: llm.Usage{WindowTokens: 200_000},
		}}}, tools.NewRegistry(), Config{
			Model:        "gpt-6-sol",
			OnEvent:      events.accept,
			EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
		})

		message, err := eng.SubmitUserMessage(t.Context(), "finish silently")
		if err != nil {
			t.Fatalf("SubmitUserMessage: %v", err)
		}
		if message.Content != nil {
			t.Fatalf("blank final content = %#v, want absent", message.Content)
		}
		result := events.single(t)
		if result.Status != RunStatusCompleted ||
			result.ResultKind != LiveRunResultNoFinalAnswer ||
			result.NoFinalReason != LiveRunNoFinalAnswerReasonUnknown {
			t.Fatalf("result = %+v", result)
		}
	})

	t.Run("active goal remains in the same run after the first reply", func(t *testing.T) {
		store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
		events := &liveRunEventCollector{}
		client := newScriptedGoalLoopClient()
		eng := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
			Model:        "gpt-6-sol",
			OnEvent:      events.accept,
			EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
		})
		client.beforeReturn = func(call int) {
			if call == 2 {
				mustQueueAgentGoalCompletion(eng)
			}
		}
		if _, err := eng.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
			t.Fatalf("SetGoal: %v", err)
		}

		done := make(chan error, 1)
		go func() {
			_, err := eng.SubmitUserMessage(t.Context(), "continue")
			done <- err
		}()
		client.waitStarted(t, 1)
		first, err := eng.CaptureActiveRunResult()
		if err != nil {
			t.Fatal(err)
		}
		client.releaseCall(1)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		client.waitStarted(t, 2)
		duringGoal, err := eng.CaptureActiveRunResult()
		if err != nil {
			t.Fatal(err)
		}
		if got := events.count(); got != 0 {
			t.Fatalf("Run finished while Goal work was executing: %d terminal events", got)
		}
		client.releaseCall(2)
		waitEngineLifecycleTasks(t, eng)
		result := events.single(t)
		if result.Status != RunStatusCompleted || result.ResultKind != LiveRunResultAssistantFinalAnswer || messageContent(result.AssistantMessage) != "reply 1" {
			t.Fatalf("result = %+v", result)
		}
		for _, observer := range []*LiveRunWaitHandle{first, duringGoal} {
			waited, err := observer.Wait(t.Context())
			if err != nil || waited.GroupID != result.GroupID || waited.StepID != result.StepID || messageContent(waited.AssistantMessage) != "reply 1" {
				t.Fatalf("Goal continuation observation = %+v, %v", waited, err)
			}
		}
	})

	t.Run("a Goal saved mid-turn cannot erase a completed reply", func(t *testing.T) {
		store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
		events := &liveRunEventCollector{}
		client := newScriptedGoalLoopClient()
		eng := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
			Model: "gpt-6-sol", OnEvent: events.accept,
			EnabledTools: []toolspec.ID{toolspec.ToolExecCommand},
		})
		done := make(chan error, 1)
		go func() {
			_, err := eng.SubmitUserMessage(t.Context(), "continue")
			done <- err
		}()
		client.waitStarted(t, 1)
		if _, err := eng.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "ship the feature", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
			t.Fatal(err)
		}
		client.releaseCall(1)
		if err := <-done; err != nil {
			t.Fatalf("completed reply returned an error: %v", err)
		}
		result := events.single(t)
		if result.Status != RunStatusCompleted || result.ResultKind != LiveRunResultAssistantFinalAnswer || result.Error != nil {
			t.Fatalf("completed reply result = %+v", result)
		}
		if got := client.callCount(); got != 1 {
			t.Fatalf("provider calls = %d, want only the user turn", got)
		}
		if !slices.ContainsFunc(eng.ChatSnapshot().Entries, func(entry ChatEntry) bool {
			return entry.Role == string(transcript.EntryRoleDeveloperErrorFeedback)
		}) {
			t.Fatal("Goal admission failure did not appear in the transcript")
		}
	})

	t.Run("interruption is excluded", func(t *testing.T) {
		store := mustCreateTestSession(t)
		started := make(chan struct{})
		client := &interruptibleLiveRunClient{started: started}
		events := &liveRunEventCollector{}
		eng := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
			Model:   "gpt-6-sol",
			OnEvent: events.accept,
		})
		done := make(chan error, 1)
		go func() {
			_, err := eng.SubmitUserMessage(context.Background(), "interrupt")
			done <- err
		}()
		<-started
		stopped, err := eng.TryInterruptActiveRun()
		if err != nil || !stopped {
			t.Fatalf("TryInterruptActiveRun stopped=%t err=%v", stopped, err)
		}
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("SubmitUserMessage error = %v, want context canceled", err)
		}
		if got := events.count(); got != 0 {
			t.Fatalf("interruption published live-run terminal facts: %+v", events.snapshot())
		}
	})

	t.Run("non-error no-final shell run is excluded", func(t *testing.T) {
		store := mustCreateTestSession(t)
		events := &liveRunEventCollector{}
		eng := mustNewExecTestEngine(t, store, &fakeClient{}, Config{
			Model:   "gpt-6-sol",
			OnEvent: events.accept,
		})
		if err := executeTestShell(t.Context(), eng, "pwd"); err != nil {
			t.Fatalf("SubmitUserShellCommand: %v", err)
		}
		if got := events.count(); got != 0 {
			t.Fatalf("shell run published %d live-run terminal facts", got)
		}
	})

	t.Run("terminal callback does not hold waiters", func(t *testing.T) {
		store := mustCreateTestSession(t)
		client := &fakeClient{responses: []llm.Response{
			finalTextResponse("first"),
		}}
		endedStarted := make(chan struct{}, 1)
		releaseEnded := make(chan struct{})
		callbackStarted := make(chan struct{})
		releaseCallback := make(chan struct{})
		var terminalCallbacks int
		var callbackMu sync.Mutex
		eng := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
			Model: "gpt-6-sol",
			StepLifecycle: func(_ string, snapshot RunSnapshot) error {
				if snapshot.Status != RunStatusRunning {
					endedStarted <- struct{}{}
					<-releaseEnded
				}
				return nil
			},
			OnEvent: func(event Event) {
				if event.Kind != EventLiveRunFinished {
					return
				}
				callbackMu.Lock()
				terminalCallbacks++
				index := terminalCallbacks
				callbackMu.Unlock()
				if index == 1 {
					close(callbackStarted)
					<-releaseCallback
				}
			},
		})

		firstDone := make(chan error, 1)
		go func() {
			_, err := eng.SubmitUserMessage(context.Background(), "first")
			firstDone <- err
		}()
		<-endedStarted
		waitHandle, err := eng.CaptureActiveRunResult()
		if err != nil {
			t.Fatalf("capture active live-run waiter: %v", err)
		}
		waitDone := make(chan error, 1)
		go func() {
			_, err := waitHandle.Wait(t.Context())
			waitDone <- err
		}()
		close(releaseEnded)
		<-callbackStarted
		if err := <-waitDone; err != nil {
			t.Fatalf("live-run waiter: %v", err)
		}
		close(releaseCallback)
		if err := <-firstDone; err != nil {
			t.Fatalf("first SubmitUserMessage: %v", err)
		}
		waitEngineLifecycleTasks(t, eng)
	})
}

type liveRunEventCollector struct {
	mu      sync.Mutex
	results []LiveRunResult
}

func (c *liveRunEventCollector) accept(event Event) {
	if event.Kind != EventLiveRunFinished || event.LiveRunResult == nil {
		return
	}
	c.mu.Lock()
	c.results = append(c.results, *event.LiveRunResult)
	c.mu.Unlock()
}

func (c *liveRunEventCollector) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.results)
}

func (c *liveRunEventCollector) snapshot() []LiveRunResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]LiveRunResult(nil), c.results...)
}

func (c *liveRunEventCollector) single(t *testing.T) LiveRunResult {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.results) != 1 {
		t.Fatalf("live-run terminal facts = %d, want 1", len(c.results))
	}
	return c.results[0]
}

type interruptibleLiveRunClient struct {
	started chan<- struct{}
}

func (c *interruptibleLiveRunClient) Generate(ctx context.Context, _ llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	close(c.started)
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}

func (*interruptibleLiveRunClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{
		ProviderID:           "openai",
		SupportsResponsesAPI: true,
		IsOpenAIFirstParty:   true,
	}, nil
}
