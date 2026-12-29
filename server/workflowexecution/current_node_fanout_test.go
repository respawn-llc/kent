package workflowexecution

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"core/internal/testharness/testsetup"
	"core/server/sessionruntime"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/shared/workflowcontract"
)

func TestTaskInterruptDrainsSuccessorDuringAssignment(t *testing.T) {
	queue := newControllerQueueFixture(t, 2)
	task := queue.tasks[0]
	delayed, sibling := task.reference(t, 0), task.reference(t, 1)
	blocked, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	store := queue.store()
	store.assignment = &currentNodeAssignmentRecorder{outcome: func(ref workflow.CurrentNodeReference) (bool, error) {
		if ref.Equal(delayed) {
			close(blocked)
			<-resume
		}
		return true, nil
	}}
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &recordingScriptRunner{
		authority: authority, started: make(chan workflow.CurrentNodeReference, 2),
		agents:  []workflow.CurrentNodeReference{delayed, sibling},
		command: sessionruntime.ScriptCommand{Path: "/bin/sh", Args: []string{"-c", "exec sleep 30"}},
	}
	controller := newCurrentNodeControllerForTest(t, store, runner, authority, 2)
	t.Cleanup(func() {
		release()
		_ = controller.Close()
		_ = authority.Close(context.Background())
	})
	source, err := queue.startAutomaticCompletion(controller, delayed.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-blocked:
	case <-ctx.Done():
		t.Fatal("assignment never blocked")
	}
	select {
	case started := <-runner.started:
		if !started.Equal(sibling) {
			t.Fatalf("unexpected start: %v", started)
		}
	case <-ctx.Done():
		t.Fatal("sibling never started")
	}
	if err := controller.Interrupt(ctx, InterruptSelector{TaskID: delayed.TaskID}); err != nil {
		t.Fatal(err)
	}
	release()
	if err := source.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if err := controller.EnsureTaskQuiescent(delayed.TaskID); err != nil {
		t.Fatalf("assignment restarted Task after Interrupt: %v", err)
	}
	for _, ref := range []workflow.CurrentNodeReference{delayed, sibling} {
		if record, ok := store.interruption(ref); !ok || record.reason != workflow.CurrentNodeInterruptionReasonUserInterrupt {
			t.Fatalf("expected user interruption for %v, got %+v", ref, record)
		}
	}
}

func TestAutomaticSuccessorsStartAccordingToTheirOwnAssignment(t *testing.T) {
	queue := newControllerQueueFixture(t, 3)
	task := queue.tasks[0]
	failed, diagnosed := task.reference(t, 0), task.reference(t, 1)
	lost := errors.New("assignment lost")
	warning := errors.New("assignment committed with diagnostic")
	deliveryBlocked, releaseDelivery := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseDelivery) }) }
	store := queue.store()
	store.assignment = &currentNodeAssignmentRecorder{outcome: func(ref workflow.CurrentNodeReference) (bool, error) {
		switch {
		case ref.Equal(failed):
			close(deliveryBlocked)
			<-releaseDelivery
			return false, lost
		case ref.Equal(diagnosed):
			return true, warning
		default:
			return true, nil
		}
	}}
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &countingCurrentNodeRunner{}
	controller := newCurrentNodeControllerForTest(t, store, runner, authority, 3)
	t.Cleanup(func() {
		release()
		_ = controller.Close()
		_ = authority.Close(context.Background())
	})
	source, err := queue.startAutomaticCompletion(controller, failed.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-deliveryBlocked:
	case <-time.After(3 * time.Second):
		t.Fatal("failing successor did not reach assignment delivery")
	}
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		return runner.starts() == 2
	}, "both committed successors should launch while the failed assignment is blocked")
	release()
	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err = source.Wait(waitCtx)
	if !errors.Is(err, lost) || !errors.Is(err, warning) {
		t.Fatalf("assignment diagnostics: %v", err)
	}
	for i := range task.branches {
		ref := task.reference(t, i)
		if _, interrupted := store.interruption(ref); interrupted != ref.Equal(failed) {
			t.Fatalf("branch %v interrupted=%v", ref, interrupted)
		}
	}
}

func TestAutomaticSuccessorsStartDuringSiblingInterruptionNotifications(t *testing.T) {
	queue := newControllerQueueFixture(t, 3)
	task := queue.tasks[0]
	failed, duringEvent := task.reference(t, 0), task.reference(t, 1)
	assignmentErr := errors.New("assignment failed")
	eventErr := errors.New("Task event delivery failed")
	eventStarted, attentionStarted := make(chan struct{}), make(chan struct{})
	eventRelease := make(chan error, 1)
	attentionRelease := make(chan struct{})
	var eventOnce, attentionOnce sync.Once
	releaseEvent := func(err error) { eventOnce.Do(func() { eventRelease <- err }) }
	releaseAttention := func() { attentionOnce.Do(func() { close(attentionRelease) }) }
	store := queue.store()
	task.store.SetWorkflowEventPublisher(interruptionEventPublisher(func() error {
		close(eventStarted)
		return <-eventRelease
	}))
	attention := &interruptionAttentionPublisher{
		publish: func(context.Context) {
			close(attentionStarted)
			<-attentionRelease
		},
	}
	store.assignment = &currentNodeAssignmentRecorder{outcome: func(ref workflow.CurrentNodeReference) (bool, error) {
		switch {
		case ref.Equal(failed):
			return false, assignmentErr
		case ref.Equal(duringEvent):
			select {
			case <-eventStarted:
			case <-attentionRelease:
			}
		default:
			select {
			case <-attentionStarted:
			case <-attentionRelease:
			}
		}
		return true, nil
	}}
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &countingCurrentNodeRunner{}
	controller := newCurrentNodeControllerWithAttentionForTest(t, store, runner, authority, 3, attention)
	t.Cleanup(func() {
		releaseEvent(nil)
		releaseAttention()
		_ = controller.Close()
		_ = authority.Close(context.Background())
	})
	source, err := queue.startAutomaticCompletion(controller, failed.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		return runner.starts() == 1
	}, "sibling did not start during blocked Task event publication")
	nodes, err := task.store.ListCurrentNodes(t.Context(), failed.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	failedIndex := slices.IndexFunc(nodes, func(node workflow.CurrentNode) bool {
		return node.Reference.Equal(failed)
	})
	if failedIndex < 0 || nodes[failedIndex].Scheduling == nil ||
		nodes[failedIndex].Scheduling.State != workflow.CurrentNodeSchedulingInterrupted {
		t.Fatal("failed branch was not durably interrupted before notification")
	}
	releaseEvent(eventErr)
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		return runner.starts() == 2
	}, "sibling did not start during blocked attention publication")
	releaseAttention()
	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := source.Wait(waitCtx); !errors.Is(err, assignmentErr) || !errors.Is(err, eventErr) {
		t.Fatalf("completion diagnostics = %v, want assignment and Task event errors", err)
	}
}

type interruptionEventPublisher func() error

func (p interruptionEventPublisher) PublishWorkflowEvent(_ context.Context, event workflowcontract.Event) error {
	if event.Action == workflowcontract.EventActionInterrupted {
		return p()
	}
	return nil
}

type interruptionAttentionPublisher struct {
	currentNodeAttentionRecorder
	publish func(context.Context)
}

func (p *interruptionAttentionPublisher) PublishPendingInterruptedCurrentNode(ctx context.Context, _ workflow.CurrentNodeReference) {
	p.publish(ctx)
}

func TestFailedAutomaticLaunchWakesCapacityQueuedSiblingBeforeNotification(t *testing.T) {
	queue := newControllerQueueFixture(t, 2)
	task := queue.tasks[0]
	failed, sibling := task.reference(t, 0), task.reference(t, 1)
	launchStarted, notificationStarted := make(chan struct{}), make(chan struct{})
	launchRelease, notificationRelease := make(chan struct{}), make(chan struct{})
	var launchOnce, notificationOnce sync.Once
	releaseLaunch := func() { launchOnce.Do(func() { close(launchRelease) }) }
	releaseNotification := func() { notificationOnce.Do(func() { close(notificationRelease) }) }
	store := queue.store()
	store.assignment = &currentNodeAssignmentRecorder{outcome: func(ref workflow.CurrentNodeReference) (bool, error) {
		if ref.Equal(sibling) {
			select {
			case <-launchStarted:
			case <-launchRelease:
			}
		}
		return true, nil
	}}
	task.store.SetWorkflowEventPublisher(interruptionEventPublisher(func() error {
		close(notificationStarted)
		<-notificationRelease
		return nil
	}))
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &failedAutomaticLaunchRunner{
		failed: failed, launchStarted: launchStarted, launchRelease: launchRelease,
	}
	controller := newCurrentNodeControllerForTest(t, store, runner, authority, 1)
	t.Cleanup(func() {
		releaseLaunch()
		releaseNotification()
		_ = controller.Close()
		_ = authority.Close(context.Background())
	})
	source, err := queue.startAutomaticCompletion(controller, failed.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := source.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		observation, err := controller.ObserveWorkflowTaskExecutions(nil)
		queued := observation.ConcurrencyQueued[failed.TaskID]
		return err == nil && len(queued) == 1 && queued[0].Equal(sibling)
	}, "sibling did not queue behind the occupied Agent capacity")
	releaseLaunch()
	select {
	case <-notificationStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("failed launch did not reach interruption notification")
	}
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		return runner.starts() == 1
	}, "capacity-queued sibling did not start during blocked interruption notification")
}

type failedAutomaticLaunchRunner struct {
	countingCurrentNodeRunner
	failed        workflow.CurrentNodeReference
	launchStarted chan<- struct{}
	launchRelease <-chan struct{}
}

func (r *failedAutomaticLaunchRunner) PrepareCurrentNode(ctx context.Context, reference workflow.CurrentNodeReference, delivery workflowruntime.TaskPromptDelivery) error {
	if reference.Equal(r.failed) {
		close(r.launchStarted)
		<-r.launchRelease
		return errors.New("Agent launch failed")
	}
	return r.countingCurrentNodeRunner.PrepareCurrentNode(ctx, reference, delivery)
}
