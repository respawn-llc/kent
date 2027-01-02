package sessionruntime

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"core/server/agentruntime"
	"core/server/leases"
	"core/server/llm"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/textutil"
)

func TestExactExecutionSettlesResourceClaimsOnFailureOrStop(t *testing.T) {
	for _, mode := range []string{"complete", "fail", "stop"} {
		t.Run(mode, func(t *testing.T) {
			fixture := newSessionRuntimeFixture(t)
			owner := leases.New()
			fixture.authority.options.Leases = owner
			id := lifecycleSessionID(t, fixture)
			resource := "exact-execution-claim"
			if owner.Claim(runtimeids.SessionIdentity{ID: id}, resource, leases.Options{}).Grant == nil {
				t.Fatal("failed to acquire resource")
			}
			plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
			openLifecycleRuntime(t, fixture.authority, id, &plan)
			runnerErr := errors.New("execution failed outside a model Step")
			handle, err := fixture.authority.StartAgentExecution(t.Context(), AgentExecutionRequest{
				Descriptor: mustOpenSessionDescriptor(t, id), Resource: CurrentAgentResource{},
				Runner: func(ctx context.Context, _ ExecutionScope, _ AgentRuntimeBridge) error {
					switch mode {
					case "fail":
						return runnerErr
					case "stop":
						<-ctx.Done()
						return context.Cause(ctx)
					default:
						return nil
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			var wantErr error
			switch mode {
			case "fail":
				wantErr = runnerErr
			case "stop":
				if err := handle.Stop(ctx); err != nil {
					t.Fatal(err)
				}
				wantErr = context.Canceled
			}
			if err := handle.Wait(ctx); !errors.Is(err, wantErr) {
				t.Fatalf("execution result = %v, want %v", err, wantErr)
			}
			if held := owner.Inspect(resource) != nil; held != (mode == "complete") {
				t.Fatalf("resource held after %s = %t", mode, held)
			}
		})
	}
}

func continuationTestMessage(text string) runtime.QueuedUserInput {
	return runtime.QueuedUserInput{ID: runtimeids.NewQueueItemID().String(), ExecutionText: text, CanonicalPresentation: text}
}

func TestExecutionStopJoinsQueuedModelWork(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	id := lifecycleSessionID(t, fixture)
	client := &interruptReplacementLLMClient{entered: make(chan context.Context, 1)}
	plan := authorityTestRuntimePlan(t, fixture, client)
	openLifecycleRuntime(t, fixture.authority, id, &plan)
	handle, err := fixture.authority.StartAgentExecution(t.Context(), AgentExecutionRequest{
		Descriptor: mustOpenSessionDescriptor(t, id), Resource: CurrentAgentResource{},
		Runner: func(ctx context.Context, _ ExecutionScope, bridge AgentRuntimeBridge) error {
			err := bridge.WithEngine(ctx, func(ctx context.Context, engine *runtime.Engine) error {
				_, err := engine.AdmitUserInput(ctx, runtimeinput.PendingWorkLaneQueue, runtime.QueuedUserInput{
					ID: runtimeids.NewQueueItemID().String(), ExecutionText: "queued", CanonicalPresentation: "queued",
				}, nil)
				return err
			})
			if err != nil {
				return err
			}
			<-ctx.Done()
			return context.Cause(ctx)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var providerContext context.Context
	select {
	case providerContext = <-client.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("queued model work did not start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := handle.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-providerContext.Done():
	default:
		t.Fatal("execution retired while its queued model request was still running")
	}
	if _, live := fixture.authority.SessionExecution(id); live {
		t.Fatal("stopped execution remains live")
	}
}

func TestExecutionStopCancelsScheduledWorkBeforeStep(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	id := lifecycleSessionID(t, fixture)
	client := &sessionRuntimeTestLLMClient{responses: []llm.Response{{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done"), Phase: textutil.Value(llm.MessagePhaseFinal)},
	}}}
	plan := authorityTestRuntimePlan(t, fixture, client)
	openLifecycleRuntime(t, fixture.authority, id, &plan)
	busy := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	maintenanceDone := make(chan error, 1)
	go func() {
		maintenanceDone <- fixture.authority.WithCurrentRuntime(t.Context(), id, func(ctx context.Context, engine *runtime.Engine) error {
			return engine.RunWhenIdle(ctx, runtime.ActiveKindRuntimeMaintenance, func() error {
				close(busy)
				<-release
				return nil
			})
		})
	}()
	<-busy
	scheduled := make(chan runtime.QueuedUserMessage, 1)
	handle, err := fixture.authority.StartAgentExecution(t.Context(), AgentExecutionRequest{
		Descriptor: mustOpenSessionDescriptor(t, id), Resource: CurrentAgentResource{},
		Runner: func(ctx context.Context, _ ExecutionScope, bridge AgentRuntimeBridge) error {
			err := bridge.WithEngine(ctx, func(ctx context.Context, engine *runtime.Engine) error {
				item, err := engine.AdmitUserInput(ctx, runtimeinput.PendingWorkLaneQueue, runtime.QueuedUserInput{
					ID: runtimeids.NewQueueItemID().String(), ExecutionText: "queued", CanonicalPresentation: "queued",
				}, nil)
				if err == nil && !engine.HasScheduledQueuedUserWork() {
					return errors.New("accepted input did not schedule a worker")
				}
				scheduled <- item
				return err
			})
			if err != nil {
				return err
			}
			<-ctx.Done()
			return context.Cause(ctx)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	item := <-scheduled
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := handle.Stop(ctx); err != nil {
		t.Fatalf("stop before Step entry: %v", err)
	}
	if len(client.requestSnapshot()) != 0 {
		t.Fatal("scheduled worker entered provider before startup was released")
	}
	if _, live := fixture.authority.SessionExecution(id); live {
		t.Fatal("stopped scheduled execution remains live")
	}
	// Stop leaves unconsumed Queue content intact. Discard that input explicitly
	// before releasing independent maintenance, which may schedule retained work.
	if err := fixture.authority.WithCurrentRuntime(t.Context(), id, func(ctx context.Context, engine *runtime.Engine) error {
		if engine.HasScheduledQueuedUserWork() {
			return errors.New("Stop returned before the worker exited")
		}
		itemID, err := runtimeids.ParseQueueItemID(item.ID)
		if err != nil {
			return err
		}
		_, err = engine.RemovePendingWork(ctx, itemID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	unblock()
	if err := <-maintenanceDone; err != nil {
		t.Fatal(err)
	}
	next, err := fixture.authority.StartAgentExecution(t.Context(), AgentExecutionRequest{
		Descriptor: mustOpenSessionDescriptor(t, id), Resource: CurrentAgentResource{},
		Runner: func(ctx context.Context, _ ExecutionScope, bridge AgentRuntimeBridge) error {
			return bridge.WithEngine(ctx, func(ctx context.Context, engine *runtime.Engine) error {
				_, err := engine.SubmitUserMessage(ctx, "next")
				return err
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Wait(ctx); err != nil {
		t.Fatalf("subsequent execution: %v", err)
	}
	if got := len(client.requestSnapshot()); got != 1 {
		t.Fatalf("provider calls after subsequent execution = %d, want one", got)
	}
}

func TestContinuationWakesWhenStartingLiveGroupBecomesReady(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	id := lifecycleSessionID(t, fixture)
	entered, release := make(chan struct{}), make(chan struct{})
	waitAtStart := sync.OnceFunc(func() { close(entered); <-release })
	fixture.authority.options.StepLifecycle = func(_ string, snapshot runtime.RunSnapshot) error {
		if snapshot.Status == runtime.RunStatusRunning {
			waitAtStart()
		}
		return nil
	}
	unblockStartup := sync.OnceFunc(func() { close(release) })
	defer unblockStartup()
	client := &ownerlessRetirementLLMClient{firstStarted: make(chan struct{}), releaseFirst: make(chan struct{})}
	unblockProvider := sync.OnceFunc(func() { close(client.releaseFirst) })
	defer unblockProvider()
	plan := authorityTestRuntimePlan(t, fixture, client)
	ref := openLifecycleRuntime(t, fixture.authority, id, &plan)
	original, err := fixture.authority.StartAgentExecution(t.Context(), AgentExecutionRequest{
		Descriptor: mustOpenSessionDescriptor(t, id), Resource: CurrentAgentResource{},
		Runner: func(ctx context.Context, _ ExecutionScope, bridge AgentRuntimeBridge) error {
			return bridge.WithEngine(ctx, func(ctx context.Context, engine *runtime.Engine) error {
				_, err := engine.SubmitUserMessage(ctx, "start")
				return err
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	attempted := make(chan struct{})
	markAttempt := sync.OnceFunc(func() { close(attempted) })
	fixture.authority.SetWorkflowSessionExecutionOwner(preparedWorkflowSession{
		admit: func(ctx context.Context, run func(context.Context) error) error {
			err := run(ctx)
			markAttempt()
			return err
		},
	})
	var observer *runtime.LiveRunWaitHandle
	done := make(chan error, 1)
	go func() {
		joined, changed, err := fixture.authority.AcceptContinuation(t.Context(), ContinuationInput{Session: id,
			Resource: &ref, Message: continuationTestMessage("redirect"), Capture: runtime.NewQueuedInputCapture()})
		if err == nil && (changed || joined.Scope().ID() != original.Scope().ID()) {
			err = errors.New("startup continuation did not join the starting execution")
		}
		if err == nil {
			observer, err = joined.Capture.Wait(t.Context(), joined.Done())
		}
		done <- err
	}()
	<-attempted
	unblockStartup()
	<-client.firstStarted
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("steering waited for provider completion after live-group creation")
	}
	unblockProvider()
	if _, err := observer.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := original.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	client.mu.Lock()
	request := client.requests[len(client.requests)-1]
	client.mu.Unlock()
	deliveries := 0
	for _, message := range llm.MessagesFromItems(request.Items) {
		if message.Role == llm.RoleUser && message.Content != nil && *message.Content == "redirect" {
			deliveries++
		}
	}
	if deliveries != 1 {
		t.Fatalf("steering deliveries = %d", deliveries)
	}
}

func TestContinuationAfterFinalizationChoosesIdleLaunch(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	id := lifecycleSessionID(t, fixture)
	client := &ownerlessRetirementLLMClient{firstStarted: make(chan struct{}), releaseFirst: make(chan struct{})}
	plan := authorityTestRuntimePlan(t, fixture, client)
	ref := openLifecycleRuntime(t, fixture.authority, id, &plan)
	request := AgentExecutionRequest{
		Descriptor: mustOpenSessionDescriptor(t, id), Resource: CurrentAgentResource{},
		Runner: func(ctx context.Context, _ ExecutionScope, bridge AgentRuntimeBridge) error {
			return bridge.WithEngine(ctx, func(ctx context.Context, engine *runtime.Engine) error {
				_, err := engine.SubmitUserMessage(ctx, "start")
				return err
			})
		},
	}
	original, err := fixture.authority.StartAgentExecution(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	<-client.firstStarted
	close(client.releaseFirst)
	if err := original.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, changed, err := fixture.authority.AcceptContinuation(t.Context(), ContinuationInput{Session: id, Resource: &ref,
		Message: continuationTestMessage("redirect")})
	if err != nil || !changed {
		t.Fatalf("preparation refresh = %t, err=%v", changed, err)
	}
	replacementClient := &sessionRuntimeTestLLMClient{responses: []llm.Response{{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("continued"), Phase: textutil.Value(llm.MessagePhaseFinal)},
		Usage:     llm.Usage{WindowTokens: 200000},
	}}}
	replacementPlan := authorityTestRuntimePlan(t, fixture, replacementClient)
	request.Runtime, request.Resource = &replacementPlan, ReplaceAgentResource{}
	next, err := fixture.authority.PrepareIdleContinuation(t.Context(), id, request)
	if err != nil || next == nil {
		t.Fatalf("prepare idle: %v, %v", next, err)
	}
	continued, changed, err := fixture.authority.AcceptContinuation(t.Context(), ContinuationInput{Session: id, Idle: true, Resource: next, Message: continuationTestMessage("continue")})
	if err != nil || changed {
		t.Fatalf("idle admission = %v, changed=%t, err=%v", continued, changed, err)
	}
	if continued.Scope().ID() == original.Scope().ID() {
		t.Fatal("idle continuation observed the finished execution")
	}
	if err := continued.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(replacementClient.requestSnapshot()) != 1 {
		t.Fatal("idle continuation did not deliver exactly once")
	}
}

func TestContinuationCompetingStartRetainsAcceptingResource(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	id := lifecycleSessionID(t, fixture)
	client := &ownerlessRetirementLLMClient{firstStarted: make(chan struct{}), releaseFirst: make(chan struct{})}
	plan := authorityTestRuntimePlan(t, fixture, client)
	ref := openLifecycleRuntime(t, fixture.authority, id, &plan)
	request := AgentExecutionRequest{
		Descriptor: mustOpenSessionDescriptor(t, id), Resource: CurrentAgentResource{},
		Runner: func(ctx context.Context, _ ExecutionScope, bridge AgentRuntimeBridge) error {
			return bridge.WithEngine(ctx, func(ctx context.Context, engine *runtime.Engine) error {
				_, err := engine.SubmitUserMessage(ctx, "start")
				return err
			})
		},
	}
	competing, err := fixture.authority.StartAgentExecution(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	<-client.firstStarted
	// An idle-prepared launch arrives after another caller has started work.
	otherClient := &sessionRuntimeTestLLMClient{}
	otherPlan := authorityTestRuntimePlan(t, fixture, otherClient)
	request.Runtime, request.Resource = &otherPlan, ReplaceAgentResource{}
	next, err := fixture.authority.PrepareIdleContinuation(t.Context(), id, request)
	if err != nil || next != nil {
		t.Fatalf("refresh = %v, err=%v", next, err)
	}
	joined, changed, err := fixture.authority.AcceptContinuation(t.Context(), ContinuationInput{Session: id, Resource: &ref,
		Message: continuationTestMessage("redirect"), Capture: runtime.NewQueuedInputCapture()})
	close(client.releaseFirst)
	if err != nil || changed || joined.Scope().ID() != competing.Scope().ID() {
		t.Fatalf("joined=%v changed=%t err=%v", joined, changed, err)
	}
	handle, err := joined.Capture.Wait(t.Context(), joined.Done())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handle.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := competing.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	if client.callCount() != 2 || len(otherClient.requestSnapshot()) != 0 {
		t.Fatal("continuation replaced active work or submitted to both resources")
	}
}
