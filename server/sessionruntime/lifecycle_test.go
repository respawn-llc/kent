package sessionruntime

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"core/internal/testharness/filemode"
	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/clientui"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/serverapi"
	"core/shared/textutil"
	"core/shared/toolspec"
)

func TestWorktreeDeletionRejectsConcurrentSettingsAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newSessionRuntimeFixture(t)
		id := lifecycleSessionID(t, fixture)
		plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
		openLifecycleRuntime(t, fixture.authority, id, &plan)
		block, err := fixture.authority.TryBlockSessionStarts(t.Context(), []runtimeids.SessionID{id})
		if err != nil {
			t.Fatal(err)
		}
		defer block.Release()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		err = fixture.authority.WithSessionChatSettings(ctx, id.String(), func(context.Context, *session.Store, *runtime.Engine) (bool, error) {
			retired, err := fixture.authority.RetireIdleRuntime(ctx, id.String())
			if retired {
				t.Error("retired during settings admission")
			}
			return false, err
		})
		if err != nil {
			t.Fatalf("deletion should return busy immediately: %v", err)
		}
	})
}

type registrationBarrier struct {
	entered    chan struct{}
	release    chan struct{}
	registered atomic.Bool
}

func (b *registrationBarrier) ResourceReady(context.Context, AgentResourceDescriptor, *runtime.Engine, AgentResourceObserver) error {
	close(b.entered)
	<-b.release
	b.registered.Store(true)
	return nil
}

func (b *registrationBarrier) ResourceDraining(context.Context, AgentResourceDescriptor) error {
	b.registered.Store(false)
	return nil
}

func TestShutdownDrainsRegistrationDuringActivation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newSessionRuntimeFixture(t)
		id := lifecycleSessionID(t, fixture)
		plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
		barrier := &registrationBarrier{entered: make(chan struct{}), release: make(chan struct{})}
		authority := fixture.authority
		authority.options.ResourceLifecycle = barrier
		opened, closed := make(chan error, 1), make(chan error, 1)
		go func() {
			_, err := authority.OpenRuntime(t.Context(), RuntimeOpenRequest{SessionID: id, Runtime: &plan})
			opened <- err
		}()
		select {
		case <-barrier.entered:
		case err := <-opened:
			t.Fatalf("activation bypassed registration: %v", err)
		}
		go func() { closed <- authority.Close(t.Context()) }()
		synctest.Wait()
		close(barrier.release)
		openErr, closeErr := <-opened, <-closed
		if closeErr != nil || barrier.registered.Load() {
			t.Fatalf("shutdown left registration=%t: open=%v close=%v", barrier.registered.Load(), openErr, closeErr)
		}
	})
}

func TestUnwatchedIdleRuntimeRetiresAfterThreeMinutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newSessionRuntimeFixture(t)
		sessionID := lifecycleSessionID(t, fixture)
		plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
		openLifecycleRuntime(t, fixture.authority, sessionID, &plan)
		read := func() error {
			return fixture.authority.WithCurrentRuntime(t.Context(), sessionID, func(context.Context, *runtime.Engine) error {
				return nil
			})
		}
		time.Sleep(3*time.Minute - time.Second)
		if err := read(); err != nil {
			t.Fatalf("Runtime unavailable before idle deadline: %v", err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if err := read(); !errors.Is(err, serverapi.ErrRuntimeUnavailable) {
			t.Fatalf("Runtime after idle deadline = %v, want unavailable", err)
		}
	})
}

func TestAcceptedActivationRefreshesIdleRuntime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newSessionRuntimeFixture(t)
		sessionID := lifecycleSessionID(t, fixture)
		plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
		openLifecycleRuntime(t, fixture.authority, sessionID, &plan)
		time.Sleep(2 * time.Minute)
		openLifecycleRuntime(t, fixture.authority, sessionID, &plan)
		time.Sleep(2 * time.Minute)
		if err := fixture.authority.WithCurrentRuntime(t.Context(), sessionID, func(context.Context, *runtime.Engine) error {
			return nil
		}); err != nil {
			t.Fatalf("accepted activation did not refresh Runtime: %v", err)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if err := fixture.authority.WithCurrentRuntime(t.Context(), sessionID, func(context.Context, *runtime.Engine) error {
			return nil
		}); !errors.Is(err, serverapi.ErrRuntimeUnavailable) {
			t.Fatalf("Runtime three minutes after activation = %v, want unavailable", err)
		}
	})
}

func TestAcceptedExecutionGetsFullIdleIntervalAfterCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newSessionRuntimeFixture(t)
		sessionID := lifecycleSessionID(t, fixture)
		plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
		openLifecycleRuntime(t, fixture.authority, sessionID, &plan)
		time.Sleep(2 * time.Minute)
		finish := make(chan struct{})
		handle, err := fixture.authority.StartAgentExecution(t.Context(), AgentExecutionRequest{
			Descriptor: mustOpenSessionDescriptor(t, sessionID),
			Resource:   CurrentAgentResource{},
			Runner: func(context.Context, ExecutionScope, AgentRuntimeBridge) error {
				<-finish
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(4 * time.Minute)
		assertLifecycleRuntimeAvailable(t, fixture.authority, sessionID, true)
		close(finish)
		if err := handle.Wait(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(3*time.Minute - time.Second)
		assertLifecycleRuntimeAvailable(t, fixture.authority, sessionID, true)
		time.Sleep(time.Second)
		synctest.Wait()
		assertLifecycleRuntimeAvailable(t, fixture.authority, sessionID, false)
	})
}

func assertLifecycleRuntimeAvailable(t *testing.T, authority *Authority, sessionID runtimeids.SessionID, available bool) {
	t.Helper()
	err := authority.WithCurrentRuntime(t.Context(), sessionID, func(context.Context, *runtime.Engine) error { return nil })
	if available && err != nil {
		t.Fatalf("Runtime unavailable: %v", err)
	}
	if !available && !errors.Is(err, serverapi.ErrRuntimeUnavailable) {
		t.Fatalf("Runtime availability = %v, want unavailable", err)
	}
}

func TestRejectedProvisionalTurnPreservesIdleDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newSessionRuntimeFixture(t)
		sessionID := lifecycleSessionID(t, fixture)
		plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
		openLifecycleRuntime(t, fixture.authority, sessionID, &plan)
		time.Sleep(2 * time.Minute)
		rejected := errors.New("admission rejected")
		err := fixture.authority.RunCurrentTurn(t.Context(), mustOpenSessionDescriptor(t, sessionID),
			func(func() (bool, error)) (bool, error) {
				time.Sleep(2 * time.Minute)
				return false, rejected
			},
			func(ctx context.Context, engine *runtime.Engine, accept runtime.CommandAcceptance) error {
				_, err := engine.AdmitUserInput(ctx, runtimeinput.PendingWorkLaneQueue, runtime.QueuedUserInput{ID: runtimeids.NewQueueItemID().String(), ExecutionText: "rejected", CanonicalPresentation: "rejected"}, accept)
				return err
			})
		if !errors.Is(err, rejected) {
			t.Fatalf("turn error = %v, want admission rejection", err)
		}
		synctest.Wait()
		assertLifecycleRuntimeAvailable(t, fixture.authority, sessionID, false)
	})
}

func TestUnscheduledAcceptedQueueDefersIdleRetirement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newSessionRuntimeFixture(t)
		sessionID := lifecycleSessionID(t, fixture)
		plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
		openLifecycleRuntime(t, fixture.authority, sessionID, &plan)
		time.Sleep(2 * time.Minute)
		var queued runtime.QueuedUserMessage
		err := fixture.authority.RunCurrentTurn(t.Context(), mustOpenSessionDescriptor(t, sessionID),
			func(commit func() (bool, error)) (bool, error) { return commit() },
			func(ctx context.Context, engine *runtime.Engine, accept runtime.CommandAcceptance) error {
				_, err := accept(func() (bool, error) {
					var queueErr error
					queued, queueErr = engine.QueueUserMessage(ctx, "queued")
					return queueErr == nil, queueErr
				})
				return err
			})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(4 * time.Minute)
		assertLifecycleRuntimeAvailable(t, fixture.authority, sessionID, true)
		err = fixture.authority.WithCurrentRuntime(t.Context(), sessionID, func(ctx context.Context, engine *runtime.Engine) error {
			id, err := runtimeids.ParseQueueItemID(queued.ID)
			if err != nil {
				return err
			}
			_, err = engine.RemovePendingWork(ctx, id)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(3*time.Minute - time.Second)
		assertLifecycleRuntimeAvailable(t, fixture.authority, sessionID, true)
		time.Sleep(time.Second)
		synctest.Wait()
		assertLifecycleRuntimeAvailable(t, fixture.authority, sessionID, false)
	})
}

func TestAcceptedStepBeforeRejectedInputRefreshesRuntime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newSessionRuntimeFixture(t)
		sessionID := lifecycleSessionID(t, fixture)
		plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
		openLifecycleRuntime(t, fixture.authority, sessionID, &plan)
		time.Sleep(2 * time.Minute)
		rejected := errors.New("input rejected after maintenance")
		err := fixture.authority.RunCurrentTurn(t.Context(), mustOpenSessionDescriptor(t, sessionID),
			func(func() (bool, error)) (bool, error) { return false, rejected },
			func(ctx context.Context, engine *runtime.Engine, _ runtime.CommandAcceptance) error {
				if err := engine.RunWhenIdle(ctx, runtime.ActiveKindCompaction, func() error { return nil }); err != nil {
					return err
				}
				return rejected
			})
		if !errors.Is(err, rejected) {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Minute)
		assertLifecycleRuntimeAvailable(t, fixture.authority, sessionID, true)
		time.Sleep(time.Minute)
		synctest.Wait()
		assertLifecycleRuntimeAvailable(t, fixture.authority, sessionID, false)
	})
}

func TestWatchingDefersRetirementUntilLastObserverLeaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newSessionRuntimeFixture(t)
		sessionID := lifecycleSessionID(t, fixture)
		lifecycle := &authorityLifecycleProbe{draining: make(chan struct{}, 1)}
		authority := NewAuthority(AuthorityOptions{
			ConnectionResolver: fixture.connections,
			OpenRunLog:         testsetup.OpenMemoryRunLog,
			PersistenceRoot:    fixture.config.PersistenceRoot,
			StoreOptions:       fixture.metadata.AuthoritativeSessionStoreOptions(),
			ResourceLifecycle:  lifecycle,
		})
		t.Cleanup(func() {
			if err := authority.Close(context.Background()); err != nil {
				t.Error(err)
			}
		})
		plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
		openLifecycleRuntime(t, authority, sessionID, &plan)
		first, err := lifecycle.retain()
		if err != nil {
			t.Fatal(err)
		}
		second, err := lifecycle.retain()
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(4 * time.Minute)
		assertLifecycleRuntimeAvailable(t, authority, sessionID, true)
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(4 * time.Minute)
		assertLifecycleRuntimeAvailable(t, authority, sessionID, true)
		if err := second.Close(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(3*time.Minute - time.Second)
		assertLifecycleRuntimeAvailable(t, authority, sessionID, true)
		time.Sleep(time.Second)
		synctest.Wait()
		assertLifecycleRuntimeAvailable(t, authority, sessionID, false)
	})
}

func lifecycleSessionID(t *testing.T, fixture sessionRuntimeFixture) runtimeids.SessionID {
	t.Helper()
	sessionID, err := runtimeids.ParseSessionID(fixture.store.Meta().SessionID)
	if err != nil {
		t.Fatalf("parse session id: %v", err)
	}
	return sessionID
}

func openLifecycleRuntime(t *testing.T, authority *Authority, sessionID runtimeids.SessionID, plan *AgentRuntimePlan) runtimeids.SessionResourceRef {
	t.Helper()
	attachment, err := authority.OpenRuntime(context.Background(), RuntimeOpenRequest{
		SessionID: sessionID,

		Runtime: plan,
	})
	if err != nil {
		t.Fatalf("open runtime: %v", err)
	}
	return attachment
}

type lifecycleRequestCaptureClient chan llm.Request

type lifecycleRuntimeAbort struct {
	committed bool
	cause     error
}

type lifecycleMalformedRuntimeAbort struct {
	cause error
}

type lifecycleBarrierFailureObserver struct {
	armed   atomic.Bool
	failure error
}

func (o *lifecycleBarrierFailureObserver) ObservePersistedStore(
	context.Context,
	session.PersistedStoreSnapshot,
) (session.CommitReceipt, error) {
	if o.armed.CompareAndSwap(true, false) {
		return session.CommitReceipt{}, session.DefinitelyUncommittedMutation(o.failure)
	}
	return session.CommitReceipt{Committed: true}, nil
}

type lifecycleQuestionBarrierClient struct {
	calls atomic.Int32
}

func (c *lifecycleQuestionBarrierClient) Generate(
	context.Context,
	llm.Request,
	llm.StreamCallbacks,
) (llm.Response, error) {
	call := c.calls.Add(1)
	if call != 1 {
		return llm.Response{
			Assistant: llm.Message{
				Role:    llm.RoleAssistant,
				Content: textutil.Value("unexpected continuation"),
				Phase:   textutil.Value(llm.MessagePhaseFinal),
			},
			Usage: llm.Usage{WindowTokens: 200000},
		}, nil
	}
	question := llm.ToolCall{
		ID:    "lifecycle-question",
		Name:  string(toolspec.ToolAskQuestion),
		Input: json.RawMessage(`{"question":"Continue?"}`),
	}
	return llm.Response{
		Assistant: llm.Message{
			Role:    llm.RoleAssistant,
			Content: textutil.Value("working"),
			Phase:   textutil.Value(llm.MessagePhaseCommentary),
		},
		ToolCalls: []llm.ToolCall{question},
		OutputItems: []llm.ResponseItem{
			{
				Type: llm.ResponseItemTypeOther,
				ID:   textutil.Value("lifecycle-hosted"),
				Raw:  json.RawMessage(`{"type":"web_search_call","id":"lifecycle-hosted","status":"completed","action":{"type":"search","query":"kent"}}`),
			},
			{
				Type:   llm.ResponseItemTypeFunctionCall,
				ID:     (*string)(textutil.Value(question.ID)),
				CallID: (*string)(textutil.Value(question.ID)),
			},
		},
		Usage: llm.Usage{WindowTokens: 200000},
	}, nil
}

func (e *lifecycleRuntimeAbort) Error() string {
	return e.cause.Error()
}

func (e *lifecycleRuntimeAbort) Unwrap() error {
	return e.cause
}

func (e *lifecycleRuntimeAbort) RuntimeAbortDisposition() (bool, error) {
	return e.committed, e.cause
}

func (e *lifecycleMalformedRuntimeAbort) Error() string {
	return e.cause.Error()
}

func (e *lifecycleMalformedRuntimeAbort) RuntimeAbortDisposition() (bool, error) {
	return false, errors.New("unexposed abort cause")
}

func (c *lifecycleRequestCaptureClient) Generate(_ context.Context, request llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	*c <- request
	return llm.Response{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done"), Phase: textutil.Value(llm.MessagePhaseFinal)},
		Usage:     llm.Usage{WindowTokens: 200000},
	}, nil
}

func (c lifecycleRequestCaptureClient) await(t *testing.T) llm.Request {
	t.Helper()
	select {
	case request := <-c:
		return request
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for queued user work to reach the model")
		return llm.Request{}
	}
}

func TestRuntimeAbortRetiresCurrentOpenAndReplaceResourceGenerations(t *testing.T) {
	for _, test := range []struct {
		name      string
		selection AgentResourceSelection
		prepare   bool
	}{
		{name: "current", selection: CurrentAgentResource{}, prepare: true},
		{name: "open", selection: OpenAgentResource{}},
		{name: "replace", selection: ReplaceAgentResource{}, prepare: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newSessionRuntimeFixture(t)
			sessionID := lifecycleSessionID(t, fixture)
			lifecycle := &authorityLifecycleProbe{draining: make(chan struct{}, 2)}
			authority := NewAuthority(AuthorityOptions{
				ConnectionResolver: fixture.connections,
				OpenRunLog:         testsetup.OpenMemoryRunLog,
				PersistenceRoot:    fixture.config.PersistenceRoot,
				StoreOptions:       fixture.metadata.AuthoritativeSessionStoreOptions(),
				ResourceLifecycle:  lifecycle,
			})
			t.Cleanup(func() {
				if err := authority.Close(context.Background()); err != nil {
					t.Errorf("close authority: %v", err)
				}
			})
			plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
			if test.prepare {
				openLifecycleRuntime(t, authority, sessionID, &plan)
			}
			cause := errors.New("result group durability failure")
			abort := &lifecycleRuntimeAbort{committed: true, cause: cause}
			if _, current := test.selection.(CurrentAgentResource); current {
				authority.mu.Lock()
				failedResource := authority.resources[sessionID]
				authority.mu.Unlock()
				failedRef := failedResource.ref
				runErr := authority.RunCurrentTurn(
					context.Background(),
					mustOpenSessionDescriptor(t, sessionID),
					func(commit func() (bool, error)) (bool, error) { return commit() },
					func(context.Context, *runtime.Engine, runtime.CommandAcceptance) error {
						return abort
					},
				)
				assertRuntimeAbortResourceRetired(
					t,
					authority,
					lifecycle,
					sessionID,
					failedResource,
					failedRef,
					runErr,
					abort,
					&plan,
				)
				return
			}
			handle, err := authority.StartAgentExecution(context.Background(), AgentExecutionRequest{
				Descriptor: mustOpenSessionDescriptor(t, sessionID),
				Runtime:    &plan,
				Resource:   test.selection,
				Runner: func(context.Context, ExecutionScope, AgentRuntimeBridge) error {
					return abort
				},
			})
			if err != nil {
				t.Fatalf("start aborting execution: %v", err)
			}
			execution := handle.(*execution)
			failedResource := execution.resource
			failedRef := failedResource.ref
			waitErr := handle.Wait(context.Background())
			assertRuntimeAbortResourceRetired(
				t,
				authority,
				lifecycle,
				sessionID,
				failedResource,
				failedRef,
				waitErr,
				abort,
				&plan,
			)
		})
	}
}

func TestIndeterminateWorktreeTransitionRetiresRuntimeDuringOuterStepCompletion(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	sessionID := lifecycleSessionID(t, fixture)
	lifecycle := &authorityLifecycleProbe{draining: make(chan struct{}, 1)}
	stepEnding := make(chan struct{})
	modelStarted, modelRelease, endRelease := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseModel := sync.OnceFunc(func() { close(modelRelease) })
	releaseEnd := sync.OnceFunc(func() { close(endRelease) })
	authority := NewAuthority(AuthorityOptions{
		ConnectionResolver:            fixture.connections,
		OpenRunLog:                    testsetup.OpenMemoryRunLog,
		PersistenceRoot:               fixture.config.PersistenceRoot,
		ProjectWorkspaceContextReader: fixture.metadata,
		StoreOptions:                  fixture.metadata.AuthoritativeSessionStoreOptions(),
		ResourceLifecycle:             lifecycle,
		StepLifecycle: func(_ string, snapshot runtime.RunSnapshot) error {
			if snapshot.ActiveKind == runtime.ActiveKindUserTurn && snapshot.Status != runtime.RunStatusRunning {
				close(stepEnding)
				<-endRelease
			}
			return nil
		},
	})
	t.Cleanup(func() {
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})
	t.Cleanup(releaseModel)
	t.Cleanup(releaseEnd)
	client := &lifecycleWorktreeClient{started: modelStarted, release: modelRelease}
	plan := authorityTestRuntimePlan(t, fixture, client)
	attachment := openLifecycleRuntime(t, authority, sessionID, &plan)
	turn, err := authority.StartAgentExecution(t.Context(), AgentExecutionRequest{
		Descriptor: mustOpenSessionDescriptor(t, sessionID),
		Resource:   CurrentAgentResource{},
		Runner: func(ctx context.Context, _ ExecutionScope, bridge AgentRuntimeBridge) error {
			return bridge.WithEngine(ctx, func(ctx context.Context, engine *runtime.Engine) error {
				_, err := engine.SubmitUserMessage(ctx, "start turn")
				return err
			})
		},
	})
	if err != nil {
		t.Fatalf("start user turn: %v", err)
	}
	await := func(ch <-chan struct{}, message string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatal(message)
		}
	}
	select {
	case <-modelStarted:
	case <-stepEnding:
		releaseEnd()
		await(turn.Done(), "user turn finalization hung")
		t.Fatalf("user turn ended before the provider request: %v", turn.Wait(t.Context()))
	case <-time.After(3 * time.Second):
		t.Fatal("user turn did not reach the model")
	}
	rollbackFailed := make(chan struct{})
	_, err = authority.RunWorktreeTransition(
		t.Context(),
		sessionID.String(),
		clientui.NewWorktreeTransitionID(),
		runtimeinput.PendingWorkWorktreeTransition{Transition: runtimeinput.PendingWorkWorktreeTransitionLeave},
		func(_ context.Context, apply WorktreeTransitionAuthority, _ WorktreeTransitionTargetSync, _ func(clientui.WorktreeTransitionOutcome) error) error {
			return apply(func(context.Context, *session.WorktreeReminderState) error {
				close(rollbackFailed)
				return &indeterminateWorktreeTargetSyncError{errors.New("rollback failed")}
			})
		},
	)
	if err != nil {
		t.Fatalf("schedule Worktree transition: %v", err)
	}
	releaseModel()
	await(rollbackFailed, "Worktree transition did not reach rollback")
	await(stepEnding, "user turn did not reach terminal publication")
	await(lifecycle.draining, "failed Worktree rollback did not retire the Runtime while the outer step drained")
	if err := authority.WithRuntime(t.Context(), attachment, func(context.Context, *runtime.Engine) error {
		t.Error("retiring Runtime admitted a callback")
		return nil
	}); !errors.Is(err, serverapi.ErrRuntimeUnavailable) {
		t.Fatalf("retiring Runtime access error = %v, want unavailable", err)
	}
	releaseEnd()
	await(turn.Done(), "user turn did not drain")
	if err := turn.Wait(t.Context()); err == nil {
		t.Fatal("user turn succeeded after the Runtime aborted")
	}
	if calls := client.calls.Load(); calls != 1 {
		t.Fatalf("provider calls = %d, want only the call before the rollback", calls)
	}
	if reopened := openLifecycleRuntime(t, authority, sessionID, &plan); reopened == attachment {
		t.Fatal("later open reused the failed Runtime generation")
	}
}

type lifecycleWorktreeClient struct {
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (*lifecycleWorktreeClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return sessionRuntimeTestProviderCapabilities(), nil
}

func (c *lifecycleWorktreeClient) Generate(ctx context.Context, _ llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	if c.calls.Add(1) != 1 {
		return llm.Response{}, errors.New("unexpected model continuation")
	}
	close(c.started)
	select {
	case <-c.release:
	case <-ctx.Done():
		return llm.Response{}, context.Cause(ctx)
	}
	return llm.Response{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("working"), Phase: textutil.Value(llm.MessagePhaseCommentary)},
		EndTurn:   textutil.Value(false),
	}, nil
}

func TestGoalLifecycleDurabilityAbortRetiresCurrentGeneration(t *testing.T) {
	previousMaxProcs := goruntime.GOMAXPROCS(1)
	defer goruntime.GOMAXPROCS(previousMaxProcs)

	fixture := newFileSessionRuntimeFixture(t)
	sessionID := lifecycleSessionID(t, fixture)
	lifecycle := &authorityLifecycleProbe{draining: make(chan struct{}, 1)}
	authority := NewAuthority(AuthorityOptions{
		ConnectionResolver:            fixture.connections,
		OpenRunLog:                    testsetup.OpenMemoryRunLog,
		PersistenceRoot:               fixture.config.PersistenceRoot,
		ProjectWorkspaceContextReader: fixture.metadata,
		StoreOptions:                  fixture.metadata.AuthoritativeSessionStoreOptions(),
		ResourceLifecycle:             lifecycle,
	})
	t.Cleanup(func() {
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})

	client := &lifecycleQuestionBarrierClient{}
	var failedResource *agentResource
	var blocker *filemode.EventLogAppendBlocker
	var blockErr error
	blocked := make(chan struct{})
	var blockOnce sync.Once
	plan := authorityTestRuntimePlan(t, fixture, client, func(event runtime.Event) {
		if event.Kind == runtime.EventToolCallStarted &&
			event.ToolCall != nil &&
			event.ToolCall.ID == "lifecycle-question" {
			blockOnce.Do(func() {
				blocker, blockErr = filemode.BlockEventLogAppends(
					filepath.Join(failedResource.store.Dir(), "events.jsonl"),
				)
				close(blocked)
			})
		}
	})
	plan.options.EnabledTools = []toolspec.ID{
		toolspec.ToolAskQuestion,
		toolspec.ToolWebSearch,
	}
	plan.options.Settings.Model = "gpt-5.6-sol"
	plan.options.Settings.WebSearch = "native"
	capabilities := llm.ProviderCapabilities{
		ProviderID:                    "openai",
		SupportsResponsesAPI:          true,
		SupportsResponsesCompact:      true,
		SupportsNativeWebSearch:       true,
		SupportsReasoningEncrypted:    true,
		SupportsServerSideContextEdit: true,
		IsOpenAIFirstParty:            true,
	}
	plan.options.ProviderCapabilitiesOverride = &capabilities
	attachment := openLifecycleRuntime(t, authority, sessionID, &plan)
	authority.mu.Lock()
	failedResource = authority.resources[sessionID]
	authority.mu.Unlock()
	callbackEntered := make(chan struct{})
	releaseCallback := make(chan struct{})
	var releaseCallbackOnce sync.Once
	releaseActiveCallback := func() {
		releaseCallbackOnce.Do(func() { close(releaseCallback) })
	}
	t.Cleanup(releaseActiveCallback)
	callbackDone := make(chan error, 1)
	go func() {
		callbackDone <- authority.WithCurrentRuntime(
			context.Background(),
			sessionID,
			func(context.Context, *runtime.Engine) error {
				close(callbackEntered)
				<-releaseCallback
				return nil
			},
		)
	}()
	select {
	case <-callbackEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("current runtime callback did not become active")
	}

	if err := authority.RunCurrentTurn(
		context.Background(),
		mustOpenSessionDescriptor(t, sessionID),
		func(commit func() (bool, error)) (bool, error) { return commit() },
		func(
			_ context.Context,
			engine *runtime.Engine,
			_ runtime.CommandAcceptance,
		) error {
			if _, err := engine.SetGoal(t.Context(), "continue autonomously", session.GoalActorUser); err != nil {
				return err
			}
			return engine.StartGoalLoop()
		}); err != nil {
		t.Fatalf("start Goal lifecycle turn: %v", err)
	}

	select {
	case <-blocked:
	case <-time.After(3 * time.Second):
		t.Fatal("Goal lifecycle turn did not reach Result Group append")
	}
	if blockErr != nil {
		t.Fatalf("block Goal lifecycle event-log append: %v", blockErr)
	}
	select {
	case <-lifecycle.draining:
	case <-time.After(3 * time.Second):
		t.Fatal("Goal lifecycle runtime abort did not retire the resource")
	}
	if state := failedResource.descriptor().State; state != AgentResourceDraining {
		t.Fatalf("Goal lifecycle resource state = %v, want draining while callback is active", state)
	}
	releaseActiveCallback()
	select {
	case callbackErr := <-callbackDone:
		if callbackErr != nil {
			t.Fatalf("release current runtime callback: %v", callbackErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("current runtime callback did not release")
	}
	if err := blocker.Restore(); err != nil {
		t.Fatalf("restore Goal lifecycle event log: %v", err)
	}
	var admitted *agentResource
	deadline := time.Now().Add(3 * time.Second)
	for {
		authority.mu.Lock()
		admitted = authority.resources[sessionID]
		authority.mu.Unlock()
		if admitted != failedResource || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if admitted == failedResource {
		t.Fatal("Goal lifecycle aborted resource remained admitted")
	}
	if state := failedResource.descriptor().State; state != AgentResourceClosed {
		t.Fatalf("Goal lifecycle aborted resource state = %v, want closed", state)
	}
	reopened := openLifecycleRuntime(t, authority, sessionID, &plan)
	if reopened == attachment {
		t.Fatal("Goal lifecycle abort reused the failed resource generation")
	}
}

func assertRuntimeAbortResourceRetired(
	t *testing.T,
	authority *Authority,
	lifecycle *authorityLifecycleProbe,
	sessionID runtimeids.SessionID,
	failedResource *agentResource,
	failedRef runtimeids.SessionResourceRef,
	runErr error,
	abort error,
	plan *AgentRuntimePlan,
) {
	t.Helper()
	if runErr != abort {
		t.Fatalf("execution error = %v, want exact runtime abort %p", runErr, abort)
	}
	if state := failedResource.descriptor().State; state != AgentResourceClosed {
		t.Fatalf("failed resource state = %v, want closed", state)
	}
	select {
	case <-lifecycle.draining:
	default:
		t.Fatal("failed resource did not publish Ready to Draining retirement")
	}
	authority.mu.Lock()
	admitted := authority.resources[sessionID]
	authority.mu.Unlock()
	if admitted == failedResource {
		t.Fatal("failed resource generation remained admitted")
	}
	reopened := openLifecycleRuntime(t, authority, sessionID, plan)
	if reopened == failedRef {
		t.Fatal("later open reused the failed resource generation")
	}
}

func TestOwnerlessRuntimeStepPublishesResourceLifecycle(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	sessionID := lifecycleSessionID(t, fixture)
	client := &ownerlessRetirementLLMClient{
		firstStarted: make(chan struct{}),
		releaseFirst: make(chan struct{}),
	}
	steps := make(chan runtime.RunSnapshot, 2)
	authority := NewAuthority(AuthorityOptions{
		ConnectionResolver:            fixture.connections,
		OpenRunLog:                    testsetup.OpenMemoryRunLog,
		PersistenceRoot:               fixture.config.PersistenceRoot,
		ProjectWorkspaceContextReader: fixture.metadata,
		StoreOptions:                  fixture.metadata.AuthoritativeSessionStoreOptions(),
		StepLifecycle: func(id string, snapshot runtime.RunSnapshot) error {
			if id != sessionID.String() {
				t.Errorf("lifecycle Session = %q, want %q", id, sessionID)
			}
			steps <- snapshot
			return nil
		},
	})
	t.Cleanup(func() {
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})
	plan := authorityTestRuntimePlan(t, fixture, client)
	attachment := openLifecycleRuntime(t, authority, sessionID, &plan)

	done := make(chan error, 1)
	go func() {
		done <- authority.WithRuntime(context.Background(), attachment, func(ctx context.Context, engine *runtime.Engine) error {
			_, err := engine.SubmitUserMessage(ctx, "ownerless step")
			return err
		})
	}()
	select {
	case <-client.firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ownerless runtime step")
	}
	var started runtime.RunSnapshot
	select {
	case started = <-steps:
		if started.Status != runtime.RunStatusRunning {
			t.Fatalf("began snapshot = %+v", started)
		}
	case <-time.After(time.Second):
		t.Fatal("ownerless runtime step did not publish began lifecycle")
	}

	close(client.releaseFirst)
	if err := <-done; err != nil {
		t.Fatalf("ownerless runtime step: %v", err)
	}
	select {
	case snapshot := <-steps:
		if snapshot.Status != runtime.RunStatusCompleted || snapshot.StepID != started.StepID {
			t.Fatalf("ended snapshot = %+v, started = %+v", snapshot, started)
		}
	case <-time.After(time.Second):
		t.Fatal("ownerless runtime step did not publish ended lifecycle")
	}
}

type lifecyclePersistenceObserver struct {
	failuresRemaining atomic.Int32
}

func (o *lifecyclePersistenceObserver) ObservePersistedStore(context.Context, session.PersistedStoreSnapshot) (session.CommitReceipt, error) {
	if o.failuresRemaining.Load() > 0 {
		o.failuresRemaining.Add(-1)
		return session.CommitReceipt{}, session.DefinitelyUncommittedMutation(errors.New("worktree reminder persistence failed"))
	}
	return session.CommitReceipt{Committed: true}, nil
}

type authorityStartBarrierLifecycle struct {
	*testsetup.StartBarrier
}

type startupRepairReadyProbe struct {
	callID string
	ready  atomic.Int32
}

func (p *startupRepairReadyProbe) ResourceReady(
	_ context.Context,
	_ AgentResourceDescriptor,
	engine *runtime.Engine,
	_ AgentResourceObserver,
) error {
	if p.callID != "" {
		if err := engine.WithTranscriptHydrationSnapshot(func(snapshot runtime.TranscriptHydrationSnapshot) error {
			for _, live := range snapshot.InFlightTools {
				if live.ToolCallID == runtimeids.ToolCallID(p.callID) {
					return errors.New("ResourceReady observed a stale live tool start")
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	p.ready.Add(1)
	return nil
}

func (*startupRepairReadyProbe) ResourceDraining(
	context.Context,
	AgentResourceDescriptor,
) error {
	return nil
}

func (l *authorityStartBarrierLifecycle) ResourceReady(ctx context.Context, _ AgentResourceDescriptor, _ *runtime.Engine, _ AgentResourceObserver) error {
	return l.ArriveAndWait(ctx)
}

func (l *authorityStartBarrierLifecycle) ResourceDraining(context.Context, AgentResourceDescriptor) error {
	return nil
}

func newLifecycleAuthority(t *testing.T, fixture sessionRuntimeFixture, observer session.PersistenceObserver, lifecycle AgentResourceLifecycle) *Authority {
	t.Helper()
	storeOptions := append(fixture.metadata.AuthoritativeSessionStoreOptions(), session.WithPersistenceObserver(observer))
	authority := NewAuthority(AuthorityOptions{
		ConnectionResolver: fixture.connections,
		OpenRunLog:         testsetup.OpenMemoryRunLog,
		PersistenceRoot:    fixture.config.PersistenceRoot,
		StoreOptions:       storeOptions,
		ResourceLifecycle:  lifecycle,
	})
	t.Cleanup(func() {
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close lifecycle authority: %v", err)
		}
	})
	return authority
}

func TestFreshResourceRepairFailureDoesNotPublishResourceReady(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	sessionID := lifecycleSessionID(t, fixture)
	eventLog, err := fixture.store.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize event log: %v", err)
	}
	if _, _, err := eventLog.AppendRecord(nil, session.MessageRecord{
		Role: session.MessageRoleAssistant,
		ToolCalls: []session.MessageToolCallRecord{{
			CallID: "unowned-dangling",
			Name:   string(toolspec.ToolAskQuestion),
			Kind:   session.ToolCallKindFunction,
			Input:  json.RawMessage(`{}`),
		}},
	}); err != nil {
		t.Fatalf("append unowned dangling call: %v", err)
	}

	ready := &startupRepairReadyProbe{}
	authority := NewAuthority(AuthorityOptions{
		ConnectionResolver: fixture.connections,
		OpenRunLog:         testsetup.OpenMemoryRunLog,
		PersistenceRoot:    fixture.config.PersistenceRoot,
		StoreOptions:       fixture.metadata.AuthoritativeSessionStoreOptions(),
		ResourceLifecycle:  ready,
	})
	t.Cleanup(func() {
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close recovery authority: %v", err)
		}
	})
	plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
	if _, err := authority.OpenRuntime(context.Background(), RuntimeOpenRequest{
		SessionID: sessionID,

		Runtime: &plan,
	}); err == nil {
		t.Fatal("fresh resource startup accepted a failed dangling-output repair")
	}
	if count := ready.ready.Load(); count != 0 {
		t.Fatalf("ResourceReady publications = %d, want zero after startup repair failure", count)
	}
	authority.mu.Lock()
	resource := authority.resources[sessionID]
	authority.mu.Unlock()
	if resource != nil {
		t.Fatalf("failed startup repair installed a resource: %+v", resource)
	}
}

func TestFreshResourceRepairCompletesBeforeResourceReady(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	sessionID := lifecycleSessionID(t, fixture)
	eventLog, err := fixture.store.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize event log: %v", err)
	}
	const callID = "startup-repair"
	if _, _, err := eventLog.AppendRecord(textutil.Value("recovery-step"), session.MessageRecord{
		Role: session.MessageRoleAssistant,
		ToolCalls: []session.MessageToolCallRecord{{
			CallID: callID,
			Name:   string(toolspec.ToolAskQuestion),
			Kind:   session.ToolCallKindFunction,
			Input:  json.RawMessage(`{}`),
		}},
	}); err != nil {
		t.Fatalf("append dangling call: %v", err)
	}

	ready := &startupRepairReadyProbe{callID: callID}
	authority := NewAuthority(AuthorityOptions{
		ConnectionResolver: fixture.connections,
		OpenRunLog:         testsetup.OpenMemoryRunLog,
		PersistenceRoot:    fixture.config.PersistenceRoot,
		StoreOptions:       fixture.metadata.AuthoritativeSessionStoreOptions(),
		ResourceLifecycle:  ready,
	})
	t.Cleanup(func() {
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close recovery authority: %v", err)
		}
	})
	plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
	if _, err := authority.OpenRuntime(context.Background(), RuntimeOpenRequest{
		SessionID: sessionID,

		Runtime: &plan,
	}); err != nil {
		t.Fatalf("open repaired runtime: %v", err)
	}
	if count := ready.ready.Load(); count != 1 {
		t.Fatalf("ResourceReady publications = %d, want one", count)
	}
}

func TestAuthorityTryBlockSessionStartsRejectsInFlightStart(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	sessionID := lifecycleSessionID(t, fixture)
	lifecycle := &authorityStartBarrierLifecycle{
		StartBarrier: testsetup.NewStartBarrier(),
	}
	authority := newLifecycleAuthority(t, fixture, &lifecyclePersistenceObserver{}, lifecycle)
	t.Cleanup(lifecycle.Unblock)
	plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
	started := testsetup.Start(func() (ExecutionHandle, error) {
		return authority.StartAgentExecution(context.Background(), AgentExecutionRequest{
			Descriptor: mustOpenSessionDescriptor(t, sessionID),
			Runtime:    &plan,
			Resource:   OpenAgentResource{},
			Runner:     func(context.Context, ExecutionScope, AgentRuntimeBridge) error { return nil },
		})
	})
	select {
	case <-lifecycle.Entered():
	case result := <-started:
		t.Fatalf("agent start completed before entering resource lifecycle: handle=%v error=%v", result.Value, result.Err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for agent start to enter resource lifecycle")
	}

	_, err := authority.TryBlockSessionStarts(
		context.Background(),
		[]runtimeids.SessionID{sessionID},
	)
	if !errors.Is(err, ErrSessionStartAdmissionBusy) {
		t.Fatalf("try block session starts while admission is in flight = %v, want ErrSessionStartAdmissionBusy", err)
	}

	lifecycle.Unblock()
	result := <-started
	if result.Err != nil {
		t.Fatalf("start agent execution: %v", result.Err)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := result.Value.Wait(waitCtx); err != nil {
		t.Fatalf("wait for agent execution: %v", err)
	}
}

func TestAuthorityTryBlockSessionStartsLeavesUncontendedBatchMemberUnblocked(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	busySessionID := lifecycleSessionID(t, fixture)
	uncontendedSessionID := runtimeids.NewSessionID()
	lifecycle := &authorityStartBarrierLifecycle{
		StartBarrier: testsetup.NewStartBarrier(),
	}
	authority := newLifecycleAuthority(t, fixture, &lifecyclePersistenceObserver{}, lifecycle)
	t.Cleanup(lifecycle.Unblock)
	plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
	started := testsetup.Start(func() (ExecutionHandle, error) {
		return authority.StartAgentExecution(context.Background(), AgentExecutionRequest{
			Descriptor: mustOpenSessionDescriptor(t, busySessionID),
			Runtime:    &plan,
			Resource:   OpenAgentResource{},
			Runner:     func(context.Context, ExecutionScope, AgentRuntimeBridge) error { return nil },
		})
	})
	select {
	case <-lifecycle.Entered():
	case result := <-started:
		t.Fatalf("agent start completed before entering resource lifecycle: handle=%v error=%v", result.Value, result.Err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for agent start to enter resource lifecycle")
	}

	_, err := authority.TryBlockSessionStarts(
		context.Background(),
		[]runtimeids.SessionID{uncontendedSessionID, busySessionID},
	)
	if !errors.Is(err, ErrSessionStartAdmissionBusy) {
		t.Fatalf("try block batch with busy member = %v, want ErrSessionStartAdmissionBusy", err)
	}
	uncontendedRelease, err := authority.TryBlockSessionStarts(
		context.Background(),
		[]runtimeids.SessionID{uncontendedSessionID},
	)
	if err != nil {
		t.Fatalf("try block uncontended batch member after rejected batch: %v", err)
	}
	uncontendedRelease.Release()

	lifecycle.Unblock()
	result := <-started
	if result.Err != nil {
		t.Fatalf("start agent execution: %v", result.Err)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := result.Value.Wait(waitCtx); err != nil {
		t.Fatalf("wait for agent execution: %v", err)
	}
}

func TestAuthorityBlocksSessionStartsDuringMaintenance(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	sessionID := lifecycleSessionID(t, fixture)
	plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
	release, err := fixture.authority.BlockSessionStarts(
		context.Background(),
		[]runtimeids.SessionID{sessionID},
	)
	if err != nil {
		t.Fatalf("block session starts: %v", err)
	}
	t.Cleanup(release.Release)

	request := AgentExecutionRequest{
		Descriptor: mustOpenSessionDescriptor(t, sessionID),
		Runtime:    &plan,
		Resource:   OpenAgentResource{},
		Runner:     func(context.Context, ExecutionScope, AgentRuntimeBridge) error { return nil },
	}
	if _, err := fixture.authority.StartAgentExecution(context.Background(), request); !errors.Is(err, ErrSessionStartsBlocked) {
		t.Fatalf("start while blocked error = %v, want ErrSessionStartsBlocked", err)
	}
	if _, err := fixture.authority.OpenRuntime(context.Background(), RuntimeOpenRequest{
		SessionID: sessionID,

		Runtime: &plan,
	}); !errors.Is(err, ErrSessionStartsBlocked) {
		t.Fatalf("open runtime while blocked error = %v, want ErrSessionStartsBlocked", err)
	}
	maintenanceCalled := false
	err = fixture.authority.RunSessionMaintenance(
		context.Background(),
		sessionID.String(),
		func(context.Context, *session.Store, *ActiveRuntimeMaintenance) error {
			maintenanceCalled = true
			return nil
		},
	)
	if !errors.Is(err, ErrSessionStartsBlocked) {
		t.Fatalf("unauthorized maintenance error = %v, want ErrSessionStartsBlocked", err)
	}
	if maintenanceCalled {
		t.Fatal("blocked maintenance callback ran")
	}
	authorizedCtx := release.AuthorizeMaintenance(context.Background())
	if err := fixture.authority.RunSessionMaintenance(
		authorizedCtx,
		sessionID.String(),
		func(context.Context, *session.Store, *ActiveRuntimeMaintenance) error {
			maintenanceCalled = true
			return nil
		},
	); err != nil {
		t.Fatalf("authorized maintenance: %v", err)
	}
	if !maintenanceCalled {
		t.Fatal("authorized maintenance callback did not run")
	}
	release.Release()
}

func TestNilAuthorityHasNoBlockingRuntimeActivity(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	var authority *Authority
	active, err := authority.HasBlockingRuntimeActivity(context.Background(), fixture.store.Meta().SessionID)
	if err != nil || active {
		t.Fatalf("nil authority blocking activity = (%t, %v), want (false, nil)", active, err)
	}

	active, err = fixture.authority.HasBlockingRuntimeActivity(context.Background(), fixture.store.Meta().SessionID)
	if err != nil || active {
		t.Fatalf("dormant Session blocking activity = (%t, %v), want (false, nil)", active, err)
	}
}

func TestAuthorityMaintenanceRequiresEveryActiveBlockAuthorization(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	sessionID := lifecycleSessionID(t, fixture)
	outer, err := fixture.authority.BlockSessionStarts(
		context.Background(),
		[]runtimeids.SessionID{sessionID},
	)
	if err != nil {
		t.Fatalf("block outer session starts: %v", err)
	}
	defer outer.Release()
	inner, err := fixture.authority.BlockSessionStarts(
		context.Background(),
		[]runtimeids.SessionID{sessionID},
	)
	if err != nil {
		t.Fatalf("block inner session starts: %v", err)
	}
	defer inner.Release()

	callbackCalled := false
	err = fixture.authority.RunSessionMaintenance(
		inner.AuthorizeMaintenance(context.Background()),
		sessionID.String(),
		func(context.Context, *session.Store, *ActiveRuntimeMaintenance) error {
			callbackCalled = true
			return nil
		},
	)
	if !errors.Is(err, ErrSessionStartsBlocked) {
		t.Fatalf("partially authorized maintenance error = %v, want ErrSessionStartsBlocked", err)
	}
	if callbackCalled {
		t.Fatal("partially authorized maintenance callback ran")
	}

	authorizedCtx := inner.AuthorizeMaintenance(outer.AuthorizeMaintenance(context.Background()))
	if err := fixture.authority.RunSessionMaintenance(
		authorizedCtx,
		sessionID.String(),
		func(context.Context, *session.Store, *ActiveRuntimeMaintenance) error {
			callbackCalled = true
			return nil
		},
	); err != nil {
		t.Fatalf("fully authorized maintenance: %v", err)
	}
	if !callbackCalled {
		t.Fatal("fully authorized maintenance callback did not run")
	}
}

func TestAuthorityBlockingRuntimeActivityDoesNotInventMaintenanceStep(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	sessionID := lifecycleSessionID(t, fixture)
	plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
	openLifecycleRuntime(t, fixture.authority, sessionID, &plan)

	started := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	done := make(chan error, 1)
	go func() {
		done <- fixture.authority.RunSessionMaintenance(
			context.Background(),
			sessionID.String(),
			func(context.Context, *session.Store, *ActiveRuntimeMaintenance) error {
				close(started)
				<-release
				return nil
			},
		)
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for runtime maintenance")
	}
	active, err := fixture.authority.HasBlockingRuntimeActivity(context.Background(), sessionID.String())
	if err != nil {
		t.Fatalf("check blocking runtime activity: %v", err)
	}
	if active {
		t.Fatal("runtime maintenance fabricated live Runtime activity")
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("run session maintenance: %v", err)
	}
	active, err = fixture.authority.HasBlockingRuntimeActivity(context.Background(), sessionID.String())
	if err != nil {
		t.Fatalf("check blocking runtime activity after maintenance: %v", err)
	}
	if active {
		t.Fatal("completed runtime maintenance remained blocking")
	}
}

func TestAuthorityBlockingRuntimeActivityIncludesDrainingResource(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	sessionID := lifecycleSessionID(t, fixture)
	plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
	lifecycle := &authorityLifecycleProbe{draining: make(chan struct{}, 1)}
	authority := NewAuthority(AuthorityOptions{
		ConnectionResolver: fixture.connections,
		OpenRunLog:         testsetup.OpenMemoryRunLog,
		PersistenceRoot:    fixture.config.PersistenceRoot,
		StoreOptions:       fixture.metadata.AuthoritativeSessionStoreOptions(),
		ResourceLifecycle:  lifecycle,
	})
	t.Cleanup(func() {
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})
	attachment := openLifecycleRuntime(t, authority, sessionID, &plan)

	callbackStarted := make(chan struct{})
	releaseCallback := make(chan struct{})
	defer func() {
		select {
		case <-releaseCallback:
		default:
			close(releaseCallback)
		}
	}()
	callbackDone := make(chan error, 1)
	go func() {
		callbackDone <- authority.WithRuntime(context.Background(), attachment, func(context.Context, *runtime.Engine) error {
			close(callbackStarted)
			<-releaseCallback
			return nil
		})
	}()
	select {
	case <-callbackStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for runtime callback")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- authority.Close(context.Background())
	}()
	select {
	case <-lifecycle.draining:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for runtime draining")
	}
	active, err := authority.HasBlockingRuntimeActivity(context.Background(), sessionID.String())
	if err != nil {
		t.Fatalf("check draining runtime activity: %v", err)
	}
	if !active {
		t.Fatal("draining resource was not reported as blocking activity")
	}

	close(releaseCallback)
	if err := <-callbackDone; err != nil {
		t.Fatalf("runtime callback: %v", err)
	}
	if err := <-closeDone; err != nil {
		t.Fatalf("close draining runtime: %v", err)
	}
}
