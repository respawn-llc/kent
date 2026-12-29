package operation

import (
	"context"
	"errors"
	"log/slog"
	"sync"
)

var ErrOperationOwnerClosed = errors.New("operation owner is closed")

type OperationOwner struct {
	mu         sync.Mutex
	closing    bool
	nextID     uint64
	operations map[uint64]context.CancelCauseFunc
	wait       sync.WaitGroup
}

type OperationScope struct {
	ctx context.Context
}

func (s OperationScope) Context() context.Context {
	return s.ctx
}

func NewOperationOwner() *OperationOwner {
	return &OperationOwner{
		operations: make(map[uint64]context.CancelCauseFunc),
	}
}

// Run starts server-owned work and waits only as long as the caller observes it.
func Run[T any](callerCtx context.Context, owner *OperationOwner, run func(OperationScope) (T, error)) (T, error) {
	return RunScheduled(callerCtx, owner, func(scope OperationScope, _ func(T)) (T, error) {
		return run(scope)
	})
}

// RunScheduled delivers the scheduling acknowledgement or the completed result,
// whichever comes first. The owner tracks the work through completion.
func RunScheduled[T any](
	callerCtx context.Context,
	o *OperationOwner,
	run func(OperationScope, func(T)) (T, error),
) (T, error) {
	var empty T
	if o == nil {
		return empty, errors.New("operation owner is required")
	}
	if run == nil {
		return empty, errors.New("operation is required")
	}
	if callerCtx == nil {
		callerCtx = context.Background()
	}
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(callerCtx))

	o.mu.Lock()
	if o.closing {
		o.mu.Unlock()
		cancel(ErrOperationOwnerClosed)
		return empty, ErrOperationOwnerClosed
	}
	o.nextID++
	id := o.nextID
	o.operations[id] = cancel
	o.wait.Add(1)
	o.mu.Unlock()

	type result struct {
		value T
		err   error
	}
	reply := make(chan result, 1)
	var once sync.Once
	go func() {
		defer func() {
			cancel(nil)
			o.mu.Lock()
			delete(o.operations, id)
			o.mu.Unlock()
			o.wait.Done()
		}()
		value, err := run(OperationScope{ctx: ctx}, func(ack T) {
			once.Do(func() { reply <- result{value: ack} })
		})
		// errors.Is would also suppress joined errors with independent failures.
		if err != nil && err != context.Cause(ctx) && err != ctx.Err() {
			slog.ErrorContext(ctx, "server operation failed", "error", err)
		}
		once.Do(func() { reply <- result{value: value, err: err} })
	}()
	select {
	case response := <-reply:
		return response.value, response.err
	case <-callerCtx.Done():
		return empty, context.Cause(callerCtx)
	}
}

func (o *OperationOwner) Close() error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	if !o.closing {
		o.closing = true
		for _, cancel := range o.operations {
			cancel(ErrOperationOwnerClosed)
		}
	}
	o.mu.Unlock()
	o.wait.Wait()
	return nil
}
