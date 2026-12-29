// Package eiq owns Engine Intent Queue admission and ordered reduction.
package eiq

import (
	"context"
	"errors"
	"sync"
)

var ErrClosed = errors.New("runtime engine is closed")

const MaxPending = 9_999

type Deferred[T any] struct {
	state *Promise[T]
}

// A submitter receives only the read side of a promise.
type Promise[T any] struct {
	once   sync.Once
	done   chan struct{}
	result T
	err    error
}

func NewPromise[T any]() *Promise[T] {
	return &Promise[T]{done: make(chan struct{})}
}

func (p *Promise[T]) Deferred() Deferred[T] { return Deferred[T]{state: p} }

func (d Deferred[T]) Await(ctx context.Context) (T, error) {
	if d.state == nil {
		var zero T
		return zero, ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-d.state.done:
		return d.state.result, d.state.err
	case <-ctx.Done():
		var zero T
		return zero, context.Cause(ctx)
	}
}

func (p *Promise[T]) Complete(result T, err error) {
	p.once.Do(func() {
		p.result = result
		p.err = err
		close(p.done)
	})
}

func (d Deferred[T]) Done() <-chan struct{} {
	if d.state == nil {
		return nil
	}
	return d.state.done
}

// Intent binds a typed result to one of the private data variants in intents.go.
// Only the queue's own reducer can interpret it.
type Intent[R, T any] struct{ variant variant[R, T] }

type variant[R, T any] interface {
	reduce(context.Context, R) (T, error)
}

type operation[R any] interface {
	execute(context.Context, R)
	unavailable()
}

type request[R, T any] struct {
	intent Intent[R, T]
	result *Promise[T]
}

func (r request[R, T]) execute(ctx context.Context, reducer R) {
	r.result.Complete(r.intent.variant.reduce(ctx, reducer))
}

func (r request[R, T]) unavailable() {
	var zero T
	r.result.Complete(zero, ErrClosed)
}

func Enqueue[R, T any](f *Queue[R], intent Intent[R, T]) (Deferred[T], bool) {
	req := request[R, T]{intent, NewPromise[T]()}
	accepted := f != nil && intent.variant != nil && f.submit(req)
	if !accepted {
		req.unavailable()
	}
	return req.result.Deferred(), accepted
}

type Queue[R any] struct {
	reducer       R
	mu            sync.Mutex
	ready         *sync.Cond
	pending       []operation[R]
	pendingCount  int
	accepted      uint64
	completed     uint64
	paused        bool
	pauseTarget   uint64
	pauseDone     chan struct{}
	pauseWaiters  int
	idleDone      chan struct{}
	closed        bool
	currentCancel context.CancelFunc
	workerDone    chan struct{}
}

func New[R any](reducer R) *Queue[R] {
	idleDone := make(chan struct{})
	close(idleDone)
	fifo := &Queue[R]{
		reducer:    reducer,
		idleDone:   idleDone,
		workerDone: make(chan struct{}),
	}
	fifo.ready = sync.NewCond(&fifo.mu)
	go fifo.run()
	return fifo
}

func (f *Queue[R]) submit(operation operation[R]) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return false
	}
	if f.pendingCount == MaxPending {
		panic("Runtime operation FIFO cannot retain 10,000 pending operations")
	}
	f.accepted++

	if f.pendingCount == 0 {
		f.idleDone = make(chan struct{})
	}
	f.pending = append(f.pending, operation)
	f.pendingCount++
	f.ready.Signal()
	return true
}

func (f *Queue[R]) Pause(ctx context.Context) error {
	_, err := f.PauseThrough(ctx)
	return err
}

func (f *Queue[R]) PauseThrough(ctx context.Context) (uint64, error) {
	if f == nil {
		return 0, ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return 0, ErrClosed
	}
	if f.paused {
		through := f.completed
		f.mu.Unlock()
		return through, nil
	}
	pauseTarget := f.pauseTarget
	if f.pauseDone == nil {
		pauseTarget = f.accepted
		f.pauseTarget = pauseTarget
		f.pauseDone = make(chan struct{})
		if f.completed >= f.pauseTarget {
			f.paused = true
			close(f.pauseDone)
			f.pauseDone = nil
			f.pauseTarget = 0
		}
	}
	pauseDone := f.pauseDone
	paused := f.paused
	if !paused {
		f.pauseWaiters++
	}
	f.mu.Unlock()
	if paused {
		return pauseTarget, nil
	}
	select {
	case <-pauseDone:
		return pauseTarget, nil
	case <-f.workerDone:
		return 0, ErrClosed
	case <-ctx.Done():
		f.withdrawPauseWaiter(pauseDone)
		return 0, context.Cause(ctx)
	}
}

func (f *Queue[R]) withdrawPauseWaiter(pauseDone <-chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pauseDone != pauseDone {
		return
	}
	f.pauseWaiters--
	if f.pauseWaiters < 0 {
		panic("Runtime operation FIFO pause waiter count became negative")
	}
	if f.pauseWaiters == 0 {
		f.pauseDone = nil
		f.pauseTarget = 0
	}
}

func (f *Queue[R]) Drain(ctx context.Context) error {
	_, err := f.DrainThrough(ctx)
	return err
}

func (f *Queue[R]) DrainThrough(ctx context.Context) (uint64, error) {
	if f == nil {
		return 0, ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return 0, ErrClosed
	}
	f.paused = false
	idleDone := f.idleDone
	f.ready.Broadcast()
	f.mu.Unlock()
	select {
	case <-idleDone:
		f.mu.Lock()
		through := f.completed
		closed := f.closed
		f.mu.Unlock()
		if closed {
			return 0, ErrClosed
		}
		return through, nil
	case <-f.workerDone:
		return 0, ErrClosed
	case <-ctx.Done():
		return 0, context.Cause(ctx)
	}
}

func (f *Queue[R]) Pending() bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pendingCount > 0
}

func (f *Queue[R]) BeginCloseIfIdle() bool {
	if f == nil {
		return true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return true
	}
	if f.pendingCount != 0 {
		return false
	}
	f.closed = true
	f.ready.Broadcast()
	return true
}

func (f *Queue[R]) Close() {
	if f == nil {
		return
	}
	f.BeginClose()
	<-f.workerDone
}

func (f *Queue[R]) BeginClose() {
	if f == nil {
		return
	}
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.closed = true
	cancel := f.currentCancel
	queued := f.pending
	f.pending = nil
	f.pendingCount -= len(queued)
	if f.pauseDone != nil {
		close(f.pauseDone)
		f.pauseDone = nil
		f.pauseTarget = 0
		f.pauseWaiters = 0
	}
	if f.pendingCount == 0 {
		closeRuntimeOperationSignal(f.idleDone)
	}
	f.ready.Broadcast()
	f.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, operation := range queued {
		operation.unavailable()
	}
}

func (f *Queue[R]) run() {
	defer close(f.workerDone)
	for {
		f.mu.Lock()
		for (len(f.pending) == 0 || f.paused) && !f.closed {
			f.ready.Wait()
		}
		if f.closed {
			f.mu.Unlock()
			return
		}
		operation := f.pending[0]
		f.pending[0] = nil
		f.pending = f.pending[1:]
		ctx, cancel := context.WithCancel(context.Background())
		f.currentCancel = cancel
		f.mu.Unlock()

		operation.execute(ctx, f.reducer)
		cancel()

		f.mu.Lock()
		f.currentCancel = nil
		f.pendingCount--
		f.completed++
		if f.pauseDone != nil && f.completed >= f.pauseTarget {
			f.paused = true
			close(f.pauseDone)
			f.pauseDone = nil
			f.pauseTarget = 0
			f.pauseWaiters = 0
		}
		if f.pendingCount == 0 {
			closeRuntimeOperationSignal(f.idleDone)
		}
		f.mu.Unlock()
	}
}

func closeRuntimeOperationSignal(signal chan struct{}) {
	select {
	case <-signal:
	default:
		close(signal)
	}
}
