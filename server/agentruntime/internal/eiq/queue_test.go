package eiq_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"core/server/agentruntime/internal/eiq"
)

type testReducer struct{}

type message struct {
	started chan struct{}
	release <-chan struct{}
	value   string
}

type number struct {
	started chan struct{}
	release <-chan struct{}
	value   int
	err     error
}

func (testReducer) Steer(ctx context.Context, m message) (string, error) {
	if m.started != nil {
		close(m.started)
	}
	if m.release != nil {
		select {
		case <-m.release:
		case <-ctx.Done():
			return m.value, context.Cause(ctx)
		}
	}
	return m.value, nil
}

func (testReducer) PostJoin(_ context.Context, n number) (int, error) {
	if n.started != nil {
		close(n.started)
		<-n.release
	}
	return n.value, n.err
}

func TestRuntimeOperationFIFOCompletesTypedOperationsInAcceptanceOrder(t *testing.T) {
	synctest.Test(t, testRuntimeOperationFIFOCompletesTypedOperationsInAcceptanceOrder)
}

func testRuntimeOperationFIFOCompletesTypedOperationsInAcceptanceOrder(t *testing.T) {
	fifo := eiq.New(testReducer{})
	t.Cleanup(fifo.Close)

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	first, _ := eiq.Enqueue(fifo, eiq.PostJoin[testReducer](number{firstStarted, releaseFirst, 41, nil}))
	<-firstStarted

	secondStarted := make(chan struct{})
	second, _ := eiq.Enqueue(fifo, eiq.Steer[testReducer](message{started: secondStarted, value: "second"}))
	synctest.Wait()
	select {
	case <-secondStarted:
		t.Fatal("second Runtime operation started before the first completed")
	default:
	}

	close(releaseFirst)
	firstResult, err := first.Await(t.Context())
	if err != nil || firstResult != 41 {
		t.Fatalf("first Runtime operation = %d, %v; want 41, nil", firstResult, err)
	}
	secondResult, err := second.Await(t.Context())
	if err != nil || secondResult != "second" {
		t.Fatalf("second Runtime operation = %q, %v; want second, nil", secondResult, err)
	}
}

func TestRuntimeOperationFIFODefersAcceptedOperationsUntilTheProtectedStepBoundary(t *testing.T) {
	synctest.Test(t, testRuntimeOperationFIFODefersAcceptedOperationsUntilTheProtectedStepBoundary)
}

func testRuntimeOperationFIFODefersAcceptedOperationsUntilTheProtectedStepBoundary(t *testing.T) {
	fifo := eiq.New(testReducer{})
	t.Cleanup(fifo.Close)
	if err := fifo.Pause(t.Context()); err != nil {
		t.Fatalf("pause Runtime operations: %v", err)
	}

	started := make(chan struct{})
	deferred, _ := eiq.Enqueue(fifo, eiq.Steer[testReducer](message{started: started, value: "applied"}))
	synctest.Wait()
	select {
	case <-started:
		t.Fatal("Runtime operation applied during a protected Agent Step")
	default:
	}

	if err := fifo.Drain(t.Context()); err != nil {
		t.Fatalf("drain Runtime operations at Step Boundary: %v", err)
	}
	result, err := deferred.Await(t.Context())
	if err != nil || result != "applied" {
		t.Fatalf("deferred Runtime operation = %q, %v; want applied, nil", result, err)
	}
}

func TestRuntimeOperationFIFOPropagatesTypedFailure(t *testing.T) {
	fifo := eiq.New(testReducer{})
	t.Cleanup(fifo.Close)
	wantErr := errors.New("typed failure")

	deferred, _ := eiq.Enqueue(fifo, eiq.PostJoin[testReducer](number{value: 73, err: wantErr}))
	result, err := deferred.Await(t.Context())
	if result != 73 || !errors.Is(err, wantErr) {
		t.Fatalf("typed Runtime result = %d, %v; want 73, %v", result, err, wantErr)
	}
}

func TestRuntimeOperationFIFOIdleDrainWaitsForAcceptedWork(t *testing.T) {
	synctest.Test(t, testRuntimeOperationFIFOIdleDrainWaitsForAcceptedWork)
}

func testRuntimeOperationFIFOIdleDrainWaitsForAcceptedWork(t *testing.T) {
	fifo := eiq.New(testReducer{})
	t.Cleanup(fifo.Close)
	started := make(chan struct{})
	release := make(chan struct{})
	eiq.Enqueue(fifo, eiq.Steer[testReducer](message{started: started, release: release}))
	<-started

	drained := make(chan error, 1)
	go func() {
		drained <- fifo.Drain(t.Context())
	}()
	synctest.Wait()
	select {
	case err := <-drained:
		t.Fatalf("Idle drain completed before accepted work: %v", err)
	default:
	}
	close(release)
	if err := <-drained; err != nil {
		t.Fatalf("Idle drain: %v", err)
	}
}

func TestRuntimeOperationFIFOPauseCutoffDetectsAcceptanceAfterIdleDrain(t *testing.T) {
	fifo := eiq.New(testReducer{})
	t.Cleanup(fifo.Close)

	drainedThrough, err := fifo.DrainThrough(t.Context())
	if err != nil {
		t.Fatalf("idle drain: %v", err)
	}
	applied, _ := eiq.Enqueue(fifo, eiq.Steer[testReducer](message{}))
	if _, err := applied.Await(t.Context()); err != nil {
		t.Fatalf("accepted Runtime operation: %v", err)
	}
	pausedThrough, err := fifo.PauseThrough(t.Context())
	if err != nil {
		t.Fatalf("pause after acceptance: %v", err)
	}
	if pausedThrough <= drainedThrough {
		t.Fatalf(
			"pause cutoff = %d, want newer than preceding drain cutoff %d",
			pausedThrough,
			drainedThrough,
		)
	}
}

func TestRuntimeOperationFIFOCanceledPauseDoesNotSuspendLaterAcceptedWork(t *testing.T) {
	synctest.Test(t, testRuntimeOperationFIFOCanceledPauseDoesNotSuspendLaterAcceptedWork)
}

func testRuntimeOperationFIFOCanceledPauseDoesNotSuspendLaterAcceptedWork(t *testing.T) {
	fifo := eiq.New(testReducer{})
	t.Cleanup(fifo.Close)
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	eiq.Enqueue(fifo, eiq.Steer[testReducer](message{started: firstStarted, release: releaseFirst}))
	<-firstStarted

	secondStarted := make(chan struct{})
	eiq.Enqueue(fifo, eiq.Steer[testReducer](message{started: secondStarted}))

	pauseCtx, cancelPause := context.WithCancel(t.Context())
	pauseDone := make(chan error, 1)
	go func() { pauseDone <- fifo.Pause(pauseCtx) }()
	synctest.Wait()
	cancelPause()
	if err := <-pauseDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled pause error = %v, want context canceled", err)
	}

	drained := make(chan error, 1)
	go func() { drained <- fifo.Drain(t.Context()) }()
	close(releaseFirst)
	<-secondStarted
	if err := <-drained; err != nil {
		t.Fatalf("drain after pause cancellation: %v", err)
	}
}

func TestRuntimeOperationFIFOCloseCancelsCurrentAndRejectsQueuedAndNewWork(t *testing.T) {
	fifo := eiq.New(testReducer{})
	currentStarted := make(chan struct{})
	current, _ := eiq.Enqueue(fifo, eiq.Steer[testReducer](message{started: currentStarted, release: make(chan struct{}), value: "current"}))
	<-currentStarted
	queuedStarted := make(chan struct{})
	queued, _ := eiq.Enqueue(fifo, eiq.Steer[testReducer](message{started: queuedStarted, value: "queued"}))

	closed := make(chan struct{})
	go func() {
		fifo.Close()
		close(closed)
	}()
	<-closed
	currentResult, currentErr := current.Await(t.Context())
	if currentResult != "current" || !errors.Is(currentErr, context.Canceled) {
		t.Fatalf("current Runtime result = %q, %v; want current, canceled", currentResult, currentErr)
	}
	queuedResult, queuedErr := queued.Await(t.Context())
	if queuedResult != "" || !errors.Is(queuedErr, eiq.ErrClosed) {
		t.Fatalf("queued Runtime result = %q, %v; want zero, Runtime closed", queuedResult, queuedErr)
	}
	select {
	case <-queuedStarted:
		t.Fatal("queued Runtime operation started during close")
	default:
	}
	next, _ := eiq.Enqueue(fifo, eiq.Steer[testReducer](message{value: "new"}))
	newResult, newErr := next.Await(t.Context())
	if newResult != "" || !errors.Is(newErr, eiq.ErrClosed) {
		t.Fatalf("new Runtime result = %q, %v; want zero, Runtime closed", newResult, newErr)
	}
}

func TestRuntimeOperationFIFOCloseWhileIdle(t *testing.T) {
	fifo := eiq.New(testReducer{})
	fifo.Close()
}

func TestRuntimeDeferredCallerCancellationDoesNotCancelAcceptedWork(t *testing.T) {
	fifo := eiq.New(testReducer{})
	t.Cleanup(fifo.Close)
	started := make(chan struct{})
	release := make(chan struct{})
	deferred, _ := eiq.Enqueue(fifo, eiq.Steer[testReducer](message{started: started, release: release, value: "applied"}))
	<-started

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if result, err := deferred.Await(canceled); result != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wait = %q, %v; want zero, canceled", result, err)
	}
	close(release)
	if result, err := deferred.Await(t.Context()); result != "applied" || err != nil {
		t.Fatalf("accepted Runtime operation = %q, %v; want applied, nil", result, err)
	}
}

func TestRuntimeOperationFIFORejectsTheTenThousandthPendingOperation(t *testing.T) {
	fifo := eiq.New(testReducer{})
	t.Cleanup(fifo.Close)
	if err := fifo.Pause(t.Context()); err != nil {
		t.Fatalf("pause Runtime FIFO: %v", err)
	}
	for range eiq.MaxPending {
		eiq.Enqueue(fifo, eiq.Steer[testReducer](message{}))
	}
	defer func() {
		if recovered := recover(); recovered == nil {
			t.Fatal("10,000th pending Runtime operation did not panic")
		}
	}()
	eiq.Enqueue(fifo, eiq.Steer[testReducer](message{}))
}
