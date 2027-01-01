package runprompt

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"core/internal/testharness/requestfixture"
	"core/server/agentruntime"
	"core/server/launch"
	"core/server/llm"
	"core/server/sessionlaunch"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/serverapi"
	"core/shared/textutil"
)

type queuedDeadlineClient struct {
	firstStarted  chan struct{}
	releaseFirst  chan struct{}
	queuedStarted chan struct{}
}

func (c *queuedDeadlineClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{ProviderID: "openai", SupportsResponsesAPI: true}, nil
}

func (c *queuedDeadlineClient) Generate(ctx context.Context, _ llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	select {
	case <-c.firstStarted:
		close(c.queuedStarted)
		<-ctx.Done()
		return llm.Response{}, context.Cause(ctx)
	default:
		close(c.firstStarted)
		<-c.releaseFirst
		return llm.Response{Assistant: llm.Message{
			Role: llm.RoleAssistant, Phase: textutil.Value(llm.MessagePhaseFinal), Content: textutil.Value("done"),
		}}, nil
	}
}

func newDeadlineRun(t *testing.T, history promptHistoryStore) (selectedRunPromptFixture, *queuedDeadlineClient, *headlessPromptRuntime) {
	t.Helper()
	fixture := newSelectedRunPromptFixture(t, "http://127.0.0.1:1", history)
	launcher := fixture.client.(*inProcessRunPromptService).launcher
	id := mustRunPromptSessionID(t, fixture.store.Meta().SessionID)
	planned, err := launcher.boot.SessionLaunch.PlanLaunchSession(t.Context(), sessionlaunch.PlanRequest{
		Mode: launch.ModeHeadless, Intent: serverapi.OpenExistingSessionLaunchIntent(id),
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := launcher.runtimeLaunchRequest(planned.Plan, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &queuedDeadlineClient{make(chan struct{}), make(chan struct{}), make(chan struct{})}
	options, err := sessionruntime.SessionRuntimeOptions(planned.Plan, launcher.boot.ManagedWorktreeBaseDir, launch.ModeHeadless)
	if err != nil {
		t.Fatal(err)
	}
	options.Client = client
	plan, err := sessionruntime.NewAgentRuntimePlan(options)
	if err != nil {
		t.Fatal(err)
	}
	prepared.request.Runtime = &plan
	handle, err := fixture.authority.StartAgentExecution(t.Context(), prepared.request)
	if err != nil {
		t.Fatal(err)
	}
	prepared.plan.handle = handle
	return fixture, client, &headlessPromptRuntime{
		identity: planned.Identity, plan: prepared.plan, ctx: t.Context(), prompt: "start",
		liveRunObserver: launcher.boot.LiveRunObserver,
	}
}

func TestActiveContinuationExcludesHistoryFromRemainingDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		history := &gatedPromptHistoryStore{started: make(chan struct{}), release: make(chan struct{})}
		fixture, client, run := newDeadlineRun(t, history)
		req := requestfixture.RunPrompt(t, serverapi.RunPromptRequest{
			Intent: serverapi.OpenExistingSessionLaunchIntent(run.identity.ID), Prompt: "join", Timeout: 2 * time.Second,
		})
		joined := make(chan error, 1)
		start := time.Now()
		go func() {
			_, err := fixture.client.RunPrompt(t.Context(), req, nil)
			joined <- err
		}()
		time.Sleep(time.Second) // Admission waits for the live run.
		owner := make(chan error, 1)
		go func() {
			_, err := run.Complete(10 * time.Second)
			owner <- err
		}()
		select {
		case <-history.started:
		case err := <-joined:
			t.Fatalf("continuation ended before history saving: %v", err)
		}
		time.Sleep(3 * time.Second)
		history.Release()
		err := <-joined
		elapsed := time.Since(start)
		synctest.Wait()
		current, live := fixture.authority.SessionExecution(run.identity.ID)
		close(client.releaseFirst)
		if !errors.Is(err, context.DeadlineExceeded) || elapsed != 5*time.Second {
			t.Fatalf("continuation ended after %v: %v", elapsed, err)
		}
		if !live || current != run.plan.handle {
			t.Fatal("continuation timeout retired the original execution")
		}
		if err := <-owner; err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("owner ended with %v", err)
		}
	})
}

func TestRunPromptContinuationDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture, client, run := newDeadlineRun(t, nil)
		id := run.identity.ID
		// Hold the published execution before its first live run. Joining it
		// must time out independently and leave it available for submission.
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		start := time.Now()
		_, err := fixture.client.RunPrompt(ctx, requestfixture.RunPrompt(t, serverapi.RunPromptRequest{
			Intent: serverapi.OpenExistingSessionLaunchIntent(id), Prompt: "join", Timeout: 2 * time.Second,
		}), nil)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 2*time.Second {
			t.Fatalf("admission ended after %v: %v", time.Since(start), err)
		}
		done := make(chan error, 1)
		started := time.Now()
		go func() {
			_, err := run.Complete(2 * time.Second)
			done <- err
		}()
		select {
		case <-client.firstStarted:
		case err := <-done:
			t.Fatalf("RunPrompt completed before first request: %v", err)
		}
		descriptor, err := session.NewScopedOpenSessionDescriptor(id, fixture.store.Dir())
		if err != nil {
			t.Fatal(err)
		}
		err = fixture.authority.RunCurrentTurn(t.Context(), descriptor,
			func(commit func() (bool, error)) (bool, error) { return commit() },
			func(ctx context.Context, engine *runtime.Engine, accept runtime.CommandAcceptance) error {
				_, err := engine.AdmitUserInput(ctx, runtimeinput.PendingWorkLaneQueue, runtime.QueuedUserInput{
					ID: runtimeids.NewQueueItemID().String(), ExecutionText: "later", CanonicalPresentation: "later",
				}, accept)
				return err
			})
		if err != nil {
			t.Fatal(err)
		}
		close(client.releaseFirst)
		select {
		case <-client.queuedStarted:
		case err := <-done:
			t.Fatalf("RunPrompt completed before queued work started: %v", err)
		}
		if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("RunPrompt error = %v, want deadline exceeded", err)
		}
		if elapsed := time.Since(started); elapsed != 2*time.Second {
			t.Fatalf("RunPrompt completed after %v, want two-second deadline", elapsed)
		}
		if _, active := fixture.authority.SessionExecution(id); active {
			t.Fatal("timer expiry retained the queued execution")
		}
		if t.Context().Err() != nil {
			t.Fatal("parent context was canceled")
		}
	})
}
