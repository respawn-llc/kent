package sessionruntime

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"core/server/agentruntime"
	"core/server/llm"
	"core/shared/runtimeids"
)

func TestReplacementLetsAdmittedMaintenanceFinish(t *testing.T) {
	duringReplacement(t, func(ctx context.Context, a *Authority, id runtimeids.SessionID) error {
		block, err := a.BlockSessionStarts(ctx, []runtimeids.SessionID{id})
		if err == nil {
			block.Release()
		}
		return err
	})
}

func TestIdleStopDuringReplacementReleasesTheSelectedGeneration(t *testing.T) {
	duringReplacement(t, func(ctx context.Context, a *Authority, id runtimeids.SessionID) error {
		interrupted, err := a.InterruptSession(ctx, id)
		if interrupted {
			return errors.New("Stop targeted the successor")
		}
		return err
	})
}

func duringReplacement(t *testing.T, operation func(context.Context, *Authority, runtimeids.SessionID) error) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		fixture := newSessionRuntimeFixture(t)
		authority := fixture.authority
		id := lifecycleSessionID(t, fixture)
		plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
		ref := openLifecycleRuntime(t, authority, id, &plan)
		descriptor := mustOpenSessionDescriptor(t, id)
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		started := make(chan error, 1)
		err := authority.WithRuntime(ctx, ref, func(context.Context, *runtime.Engine) error {
			go func() {
				handle, err := authority.StartAgentExecution(ctx, AgentExecutionRequest{
					Descriptor: descriptor, Resource: ReplaceAgentResource{}, Runtime: &plan,
					Runner: func(context.Context, ExecutionScope, AgentRuntimeBridge) error { return nil },
				})
				if err == nil {
					err = handle.Wait(ctx)
				}
				started <- err
			}()
			synctest.Wait()
			return operation(ctx, authority, id)
		})
		if startErr := <-started; startErr != nil || err != nil {
			t.Fatalf("replacement = %v, operation = %v", startErr, err)
		}
	})
}

type interruptReplacementLLMClient struct {
	entered chan context.Context
}

func (c *interruptReplacementLLMClient) Generate(
	ctx context.Context,
	_ llm.Request,
	_ llm.StreamCallbacks,
) (llm.Response, error) {
	c.entered <- ctx
	<-ctx.Done()
	return llm.Response{}, context.Cause(ctx)
}

func (*interruptReplacementLLMClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return sessionRuntimeTestProviderCapabilities(), nil
}

func TestInterruptSessionDoesNotCancelSuccessorStep(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	sessionID := lifecycleSessionID(t, fixture)
	client := &interruptReplacementLLMClient{entered: make(chan context.Context, 1)}
	plan := authorityTestRuntimePlan(t, fixture, client)
	openLifecycleRuntime(t, fixture.authority, sessionID, &plan)
	descriptor := mustOpenSessionDescriptor(t, sessionID)
	original, err := fixture.authority.StartAgentExecution(t.Context(), AgentExecutionRequest{
		Descriptor: descriptor,
		Resource:   CurrentAgentResource{},
		Runner: func(ctx context.Context, _ ExecutionScope, _ AgentRuntimeBridge) error {
			<-ctx.Done()
			return context.Cause(ctx)
		},
	})
	if err != nil {
		t.Fatalf("start original execution: %v", err)
	}

	// Pause the existing cancellation boundary so A can finish while Stop
	// still has its captured execution and has not yet interrupted the engine.
	execution := original.(*execution)
	cancel := execution.cancel
	canceled := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	execution.cancel = func() {
		cancel()
		close(canceled)
		<-release
	}
	interruptDone := make(chan error, 1)
	go func() {
		interrupted, err := fixture.authority.InterruptSession(t.Context(), sessionID)
		if err == nil && !interrupted {
			err = errors.New("captured execution was not interrupted")
		}
		interruptDone <- err
	}()
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("captured cancellation did not start")
	}

	type startResult struct {
		handle ExecutionHandle
		err    error
	}
	successorDone := make(chan startResult, 1)
	admissionCtx, stopAdmission := context.WithTimeout(t.Context(), 3*time.Second)
	defer stopAdmission()
	startSuccessor := func() (ExecutionHandle, error) {
		return fixture.authority.StartAgentExecution(admissionCtx, AgentExecutionRequest{
			Descriptor: descriptor,
			Resource:   CurrentAgentResource{},
			Runner: func(ctx context.Context, _ ExecutionScope, bridge AgentRuntimeBridge) error {
				return bridge.WithEngine(ctx, func(ctx context.Context, engine *runtime.Engine) error {
					_, err := engine.SubmitUserMessage(ctx, "successor")
					return err
				})
			},
		})
	}
	go func() {
		for {
			handle, err := startSuccessor()
			if errors.Is(err, ErrSessionRunActive) {
				continue
			}
			successorDone <- startResult{handle: handle, err: err}
			return
		}
	}()
	var providerCtx context.Context
	select {
	case providerCtx = <-client.entered:
		// Admission before Stop returns is permitted provided Stop does not
		// cancel this successor's provider request.
	case <-time.After(250 * time.Millisecond):
	}
	unblock()
	if err := <-interruptDone; err != nil {
		t.Fatalf("interrupt original execution: %v", err)
	}
	if err := original.Wait(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatalf("original execution outcome = %v, want cancellation", err)
	}
	successor := <-successorDone
	if successor.err != nil {
		t.Fatalf("start successor execution: %v", successor.err)
	}
	t.Cleanup(func() {
		if err := successor.handle.Stop(context.Background()); err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("stop successor: %v", err)
		}
	})
	if providerCtx == nil {
		select {
		case providerCtx = <-client.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("successor provider request did not start")
		}
	}
	if err := context.Cause(providerCtx); err != nil {
		t.Fatalf("captured Stop canceled successor provider request: %v", err)
	}
}
