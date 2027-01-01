package runtimecontrol

import (
	"context"
	"errors"
	"testing"
	"time"

	"core/internal/testharness/requestfixture"
	"core/server/leases"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	resourcepb "core/shared/protoapi/gen/kent/api/resource"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

func TestLiveWaitRejectsCycleThroughEarlierResourceWait(t *testing.T) {
	fixture, caller := startLiveRunWithResourceWait(t)
	_, err := fixture.service.LiveWait(fixture.ctx, &runtimepb.LiveWaitRequest{
		SessionId: requestfixture.Selector(t, fixture.sessionID.String()), CallerSessionId: new(caller.String()),
	})
	assertPossibleObservationCycle(t, err, caller, fixture.sessionID)
	owner := fixture.service.authority.Leases()
	if pool := owner.Inspect("test-lab"); len(pool.Queue) != 1 || pool.Queue[0].Session.ID != fixture.sessionID {
		t.Fatalf("resource wait was not preserved: %+v", pool)
	}
}

func TestLiveWaitBlocksResourceCycleUntilObservationCanceled(t *testing.T) {
	fixture, caller := startLiveRunWithResourceWait(t)
	owner := fixture.service.authority.Leases()
	if !owner.Cancel(fixture.sessionID, "test-lab") {
		t.Fatal("cancel setup resource wait")
	}
	ctx, cancel := context.WithCancel(fixture.ctx)
	defer cancel()
	done := make(chan error, 1)
	selector := requestfixture.Selector(t, fixture.sessionID.String())
	go func() {
		_, err := fixture.service.LiveWait(ctx, &runtimepb.LiveWaitRequest{
			SessionId: selector, CallerSessionId: new(caller.String()), Force: true,
		})
		done <- err
	}()

	// The forced observation can register even if an earlier probe has queued.
	wait := time.Minute
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		claim := owner.Claim(runtimeids.SessionIdentity{ID: fixture.sessionID}, "test-lab", leases.Options{Wait: &wait})
		if claim.Pending == nil {
			if len(claim.Cycle) != 2 {
				t.Fatalf("resource wait did not report the observation cycle: %+v", claim)
			}
			break
		}
		if !owner.Cancel(fixture.sessionID, "test-lab") {
			t.Fatal("cancel resource wait probe")
		}
		select {
		case err := <-done:
			t.Fatalf("LiveWait returned before cancellation: %v", err)
		case <-fixture.ctx.Done():
			t.Fatalf("resource wait did not detect the observation: %v", fixture.ctx.Err())
		case <-ticker.C:
		}
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled LiveWait = %v", err)
		}
	case <-fixture.ctx.Done():
		t.Fatalf("LiveWait did not return after cancellation: %v", fixture.ctx.Err())
	}
	retry := owner.Claim(runtimeids.SessionIdentity{ID: fixture.sessionID}, "test-lab", leases.Options{Wait: &wait})
	if retry.Pending == nil {
		t.Fatalf("retried resource wait should queue behind the original holder: %+v", retry)
	}
}

func TestLiveWatchRejectsCycleThroughEarlierResourceWait(t *testing.T) {
	fixture, caller := startLiveRunWithResourceWait(t)
	_, err := fixture.service.LiveWatch(fixture.ctx, &promptpb.LiveWatchRequest{
		SessionId: requestfixture.Selector(t, fixture.sessionID.String()), CallerSessionId: new(caller.String()),
	})
	assertPossibleObservationCycle(t, err, caller, fixture.sessionID)
}

func TestLiveWatchReturnsPendingQuestionBeforeCycleAdmission(t *testing.T) {
	fixture, caller := startLiveRunWithResourceWait(t)
	fixture.prompts.set(liveWatchQuestionSnapshot("ask-1", mustRuntimeControlStepID(t).String(), "Continue?", time.Now()))
	result, err := fixture.service.LiveWatch(fixture.ctx, &promptpb.LiveWatchRequest{
		SessionId: requestfixture.Selector(t, fixture.sessionID.String()), CallerSessionId: new(caller.String()),
	})
	if err != nil || result.GetOutcome().GetQuestion().GetAsk().GetToolCallId() != "ask-1" {
		t.Fatalf("LiveWatch = %v, %v; want the pending Question", result, err)
	}
}

func TestLiveWatchBlocksResourceCycleUntilObservationCanceled(t *testing.T) {
	for _, test := range []struct {
		name  string
		force bool
	}{
		{name: "ordinary observation"},
		{name: "forced observation", force: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, caller := startLiveRunWithResourceWait(t)
			owner := fixture.service.authority.Leases()
			if !test.force {
				owner.Cancel(fixture.sessionID, "test-lab")
			}
			receiving := make(chan struct{})
			fixture.service.WithLiveWatchPromptSources(fixture.prompts, &liveWatchObservedAttention{
				AttentionNotificationService: fixture.service.attention,
				receiving:                    receiving,
			})
			ctx, cancel := context.WithCancel(fixture.ctx)
			t.Cleanup(cancel)
			selector := requestfixture.Selector(t, fixture.sessionID.String())
			go func() {
				response, err := fixture.service.LiveWatch(ctx, &promptpb.LiveWatchRequest{
					SessionId: selector, CallerSessionId: new(caller.String()), Force: test.force,
				})
				fixture.watchDone <- liveWatchFixtureResult{response: response, err: err}
			}()
			select {
			case <-receiving:
			case result := <-fixture.watchDone:
				t.Fatalf("LiveWatch returned before blocking: %+v", result)
			case <-fixture.ctx.Done():
				t.Fatalf("LiveWatch did not start receiving: %v", fixture.ctx.Err())
			}
			if test.force && !owner.Cancel(fixture.sessionID, "test-lab") {
				t.Fatal("forced Watch displaced the earlier resource wait")
			}

			wait := time.Minute
			claim := owner.Claim(runtimeids.SessionIdentity{ID: fixture.sessionID}, "test-lab", leases.Options{Wait: &wait})
			if claim.Pending != nil || len(claim.Cycle) != 2 {
				t.Fatalf("new resource wait should close the cycle: %+v", claim)
			}
			cancel()
			if observed := fixture.observe(t); !errors.Is(observed.err, context.Canceled) {
				t.Fatalf("canceled LiveWatch = %+v", observed)
			}
			retry := owner.Claim(runtimeids.SessionIdentity{ID: fixture.sessionID}, "test-lab", leases.Options{Wait: &wait})
			if retry.Pending == nil {
				t.Fatalf("retried resource wait should queue behind the original holder: %+v", retry)
			}
		})
	}
}

func assertPossibleObservationCycle(t *testing.T, err error, caller, target runtimeids.SessionID) {
	t.Helper()
	var failure *serverapi.ResourceError
	if !errors.As(err, &failure) || failure.Details.GetKind() != resourcepb.FailureKind_FAILURE_KIND_POSSIBLE_DEADLOCK {
		t.Fatalf("observation error = %v, want possible deadlock", err)
	}
	edges := failure.Details.GetCycle().GetEdges()
	if len(edges) != 2 || edges[0].GetFrom().GetSessionId() != caller.String() ||
		edges[0].GetTo().GetSessionId() != target.String() || edges[0].Resource != nil ||
		edges[1].GetFrom().GetSessionId() != target.String() || edges[1].GetTo().GetSessionId() != caller.String() ||
		edges[1].GetResource() != "test-lab" {
		t.Fatalf("observation cycle = %v, want the observation and resource wait", edges)
	}
}

func startLiveRunWithResourceWait(t *testing.T) (*liveWatchFixture, runtimeids.SessionID) {
	t.Helper()
	client := newLiveWatchBlockingClient()
	fixture := startLiveObservationRun(t, client, client.started, nil)
	owner := fixture.service.authority.Leases()
	caller := fixture.persistedCaller(t)
	if claim := owner.Claim(runtimeids.SessionIdentity{ID: caller}, "test-lab", leases.Options{}); claim.Grant == nil {
		t.Fatalf("claim by caller: %+v", claim)
	}
	wait := time.Minute
	if claim := owner.Claim(runtimeids.SessionIdentity{ID: fixture.sessionID}, "test-lab", leases.Options{Wait: &wait}); claim.Pending == nil {
		t.Fatalf("wait by observed Session: %+v", claim)
	}
	t.Cleanup(func() { owner.Cancel(fixture.sessionID, "test-lab") })
	return fixture, caller
}

func (f *liveWatchFixture) persistedCaller(t *testing.T) runtimeids.SessionID {
	t.Helper()
	store := newRuntimeControlTestStore(t, f.persisted)
	return mustRuntimeControlSessionID(t, store.Meta().SessionID)
}
