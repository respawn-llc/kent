package runtime

import (
	"context"

	"core/server/agentruntime/internal/eiq"
)

var ErrEngineClosed = eiq.ErrClosed

type runtimeReducer struct{ engine *Engine }

func sendIntent[T any](e *Engine, intent eiq.Intent[runtimeReducer, T]) (eiq.Deferred[T], bool) {
	var fifo *eiq.Queue[runtimeReducer]
	if e != nil && !e.closed.Load() {
		fifo = e.runtimeFIFO
	}
	return eiq.Enqueue(fifo, intent)
}

func await[T any](ctx context.Context, e *Engine, intent eiq.Intent[runtimeReducer, T]) (T, error) {
	result, _ := sendIntent(e, intent)
	return result.Await(ctx)
}

func (e *Engine) pauseRuntimeOperations(ctx context.Context) error {
	if e == nil {
		return ErrEngineClosed
	}
	return e.runtimeFIFO.Pause(ctx)
}

func (e *Engine) pauseRuntimeOperationsThrough(ctx context.Context) (uint64, error) {
	if e == nil {
		return 0, ErrEngineClosed
	}
	return e.runtimeFIFO.PauseThrough(ctx)
}

func (e *Engine) drainRuntimeOperations(ctx context.Context) error {
	if e == nil {
		return ErrEngineClosed
	}
	return e.runtimeFIFO.Drain(ctx)
}

func (e *Engine) drainRuntimeOperationsThrough(ctx context.Context) (uint64, error) {
	if e == nil {
		return 0, ErrEngineClosed
	}
	return e.runtimeFIFO.DrainThrough(ctx)
}

func (e *Engine) hasPendingRuntimeOperations() bool {
	return e.HasPendingRuntimeOperations()
}

func (e *Engine) HasPendingRuntimeOperations() bool {
	if e == nil {
		return false
	}
	return e.runtimeFIFO.Pending()
}
