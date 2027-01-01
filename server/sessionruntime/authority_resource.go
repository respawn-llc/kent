package sessionruntime

import (
	"context"
	"core/server/agentruntime"
	"core/server/runlog"
	"core/server/runtimewire"
	"core/server/sessionstore"
	"core/server/tools"
	shelltool "core/server/tools/shell"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
)

type AgentResourceState uint8

var ErrSessionRunActive = errors.New("session has an active run")

var ErrSessionStartsBlocked = errors.New("session starts are blocked")

var ErrSessionWorkflowActivationActive = errors.New("session has a retained workflow activation")

const (
	AgentResourceBuilding AgentResourceState = iota + 1
	AgentResourceReady
	AgentResourceDraining
	AgentResourceClosed
)

type AgentResourceDescriptor struct {
	Ref   runtimeids.SessionResourceRef
	State AgentResourceState
}

type AgentResourceEventFeed func(runtimeids.SessionResourceRef, runtime.Event)

type AgentResourceObserver func() (io.Closer, error)

type AgentResourceLifecycle interface {
	ResourceReady(context.Context, AgentResourceDescriptor, *runtime.Engine, AgentResourceObserver) error
	ResourceDraining(context.Context, AgentResourceDescriptor) error
}

type resourceObservation struct {
	resource *agentResource
	once     sync.Once
	err      error
}

func (r *resourceObservation) Close() error {
	r.once.Do(func() {
		resource := r.resource
		resource.mu.Lock()
		defer resource.mu.Unlock()
		if resource.observers == 0 {
			r.err = resource.authority.invariant("close observation", errors.New("Session Runtime observation underflow"))
			return
		}
		resource.observers--
		resource.updateIdleLocked(false)
		resource.signalLocked()
	})
	return r.err
}

type agentResource struct {
	authority *Authority
	ref       runtimeids.SessionResourceRef
	ctx       context.Context
	cancel    context.CancelFunc

	// Turn admission and completion share this lock. Resource replacement
	// uses the Session gate and may wait for execution completion.
	turnMu             *semaphore.Weighted
	mu                 sync.Mutex
	changed            chan struct{}
	state              AgentResourceState
	store              *session.Store
	engine             *runtime.Engine
	logger             *runlog.RunLogger
	localTools         *runtimewire.LocalToolRegistryBinding
	askBroker          *tools.AskQuestionBroker
	close              func() error
	backgroundLimit    int
	backgroundMode     shelltool.BackgroundOutputMode
	current            *execution
	eventMu            sync.Mutex
	eventObservers     []*resourceEventObserver
	pins               int
	callbacks          int
	steps              int
	drainObserver      AgentResourceLifecycle
	idleDeadline       *time.Time
	pendingWorkChanged chan struct{}
	observers          int
}

func (r *agentResource) lockTurn() {
	if err := r.turnMu.Acquire(context.Background(), 1); err != nil {
		panic(err)
	}
}

func (r *agentResource) unlockTurn() {
	r.turnMu.Release(1)
}

func (r *agentResource) descriptorLocked() AgentResourceDescriptor {
	return AgentResourceDescriptor{
		Ref:   r.ref,
		State: r.state,
	}
}

func (r *agentResource) descriptor() AgentResourceDescriptor {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.descriptorLocked()
}

func (r *agentResource) signalLocked() {
	close(r.changed)
	r.changed = make(chan struct{})
}

func (r *agentResource) currentExecution() (ExecutionHandle, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil {
		return nil, false
	}
	return r.current, true
}

func (r *agentResource) busyLocked() bool {
	return r.current != nil || r.callbacks != 0 || r.steps != 0
}

func (r *agentResource) inUseLocked() bool {
	return r.busyLocked() || r.pins != 0
}

func (r *agentResource) releasePin() {
	r.mu.Lock()
	if r.pins <= 0 {
		panic(fmt.Sprintf("agent resource %s generation %d pin underflow", r.ref.SessionID(), r.ref.Generation()))
	}
	r.pins--
	r.signalLocked()
	r.mu.Unlock()
}

func (r *agentResource) withEngine(ctx context.Context, callback func(context.Context, *runtime.Engine) error) error {
	if callback == nil {
		return errors.New("agent resource callback is required")
	}
	engine, err := r.beginEngineCallback()
	if err != nil {
		return err
	}
	defer r.releaseCallback()
	return callback(ctx, engine)
}

func (r *agentResource) unavailable() error {
	return errors.Join(serverapi.ErrRuntimeUnavailable,
		fmt.Errorf("agent resource %s generation %d is unavailable", r.ref.SessionID(), r.ref.Generation()))
}

// withStoreUnderAdmission runs while the caller owns the Session admission
// gate. Resource retirement must be attempted only after that gate is
// released, because retirement acquires the same gate.
func (r *agentResource) withStoreUnderAdmission(ctx context.Context, callback func(context.Context, *session.Store) error) error {
	r.mu.Lock()
	if r.rejectsNewUseLocked() || r.store == nil {
		r.mu.Unlock()
		return fmt.Errorf("agent resource %s generation %d is unavailable", r.ref.SessionID(), r.ref.Generation())
	}
	store := r.store
	r.callbacks++
	r.signalLocked()
	r.mu.Unlock()
	defer r.releaseCallback()
	return callback(ctx, store)
}

func (r *agentResource) beginEngineCallback() (*runtime.Engine, error) {
	r.mu.Lock()
	if r.rejectsNewUseLocked() || r.engine == nil {
		r.mu.Unlock()
		return nil, r.unavailable()
	}
	engine := r.engine
	r.callbacks++
	r.signalLocked()
	r.mu.Unlock()
	return engine, nil
}

func (r *agentResource) releaseCallback() {
	r.mu.Lock()
	if r.callbacks <= 0 {
		panic(fmt.Sprintf("agent resource %s generation %d callback underflow", r.ref.SessionID(), r.ref.Generation()))
	}
	r.callbacks--
	r.signalLocked()
	r.mu.Unlock()
}

func (r *agentResource) publishReady(ctx context.Context) error {
	if r.authority.options.ResourceLifecycle == nil {
		return nil
	}
	r.mu.Lock()
	if r.state != AgentResourceReady || r.engine == nil {
		r.mu.Unlock()
		return fmt.Errorf("agent resource %s generation %d is not ready", r.ref.SessionID(), r.ref.Generation())
	}
	r.drainObserver = r.authority.options.ResourceLifecycle
	descriptor := r.descriptorLocked()
	engine := r.engine
	r.mu.Unlock()
	if err := r.authority.options.ResourceLifecycle.ResourceReady(ctx, descriptor, engine, func() (io.Closer, error) {
		return r.observe()
	}); err != nil {
		return err
	}
	return engine.PublishConnectionReplacement()
}

func (r *agentResource) closeResource(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	switch r.state {
	case AgentResourceClosed:
		r.mu.Unlock()
		return nil
	case AgentResourceBuilding:
		r.mu.Unlock()
		return fmt.Errorf("agent resource %s generation %d is still building", r.ref.SessionID(), r.ref.Generation())
	}
	r.state = AgentResourceDraining
	r.cancel()
	r.signalLocked()
	observer := r.drainObserver
	r.drainObserver = nil
	descriptor := r.descriptorLocked()
	engine := r.engine
	r.mu.Unlock()
	var interruptErr error
	if engine != nil {
		interruptErr = engine.Interrupt()
	}
	var lifecycleErr error
	if observer != nil {
		lifecycleErr = observer.ResourceDraining(ctx, descriptor)
	}
	r.mu.Lock()
	for r.inUseLocked() {
		changed := r.changed
		r.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
		r.mu.Lock()
	}
	// Another close caller may have finished while this caller released the lock.
	if r.state == AgentResourceClosed {
		r.mu.Unlock()
		return errors.Join(lifecycleErr, interruptErr)
	}
	closeEngine := r.close
	r.state = AgentResourceClosed
	r.signalLocked()
	r.mu.Unlock()
	if closeEngine == nil {
		return lifecycleErr
	}
	return errors.Join(lifecycleErr, interruptErr, closeEngine())
}

func (r *agentResource) onStepLifecycle(sessionID string, snapshot runtime.RunSnapshot) error {
	running := snapshot.Status == runtime.RunStatusRunning
	r.mu.Lock()
	if running {
		if r.rejectsNewUseLocked() {
			r.mu.Unlock()
			return errors.Join(
				runtime.ErrEngineClosed,
				serverapi.ErrRuntimeUnavailable,
				fmt.Errorf("agent resource %s generation %d is retiring", r.ref.SessionID(), r.ref.Generation()),
			)
		}
		if r.steps != 0 {
			r.mu.Unlock()
			panic(fmt.Sprintf("agent resource %s generation %d admitted overlapping engine steps", r.ref.SessionID(), r.ref.Generation()))
		}
		r.steps++
		r.idleDeadline = nil
		if r.current != nil {
			r.current.admission = executionAccepted
		}
		r.signalLocked()
	} else if r.steps == 0 {
		rejected := r.rejectsNewUseLocked()
		r.mu.Unlock()
		if rejected {
			return nil
		}
		panic(fmt.Sprintf("agent resource %s generation %d engine step underflow", r.ref.SessionID(), r.ref.Generation()))
	}
	r.mu.Unlock()
	var publishErr error
	if publish := r.authority.options.StepLifecycle; publish != nil {
		publishErr = publish(sessionID, snapshot)
	}
	if running {
		return publishErr
	}
	pending, pendingErr := r.engine.PendingWorkSnapshot()
	r.mu.Lock()
	if r.steps != 1 {
		r.mu.Unlock()
		panic(fmt.Sprintf("agent resource %s generation %d engine step count changed during completion", r.ref.SessionID(), r.ref.Generation()))
	}
	r.steps--
	r.updateIdleLocked(len(pending.Items) != 0)
	r.signalLocked()
	r.mu.Unlock()
	return errors.Join(publishErr, pendingErr)
}

func (r *agentResource) rejectsNewUseLocked() bool {
	return r.state != AgentResourceReady
}

func (r *agentResource) observe() (io.Closer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state != AgentResourceReady {
		return nil, serverapi.ErrRuntimeUnavailable
	}
	r.observers++
	r.idleDeadline = nil
	r.signalLocked()
	return &resourceObservation{resource: r}, nil
}
