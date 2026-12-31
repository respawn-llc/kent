package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"core/server/agentruntime"
	"core/server/sessionstore"
	"core/shared/runtimeids"
	"golang.org/x/sync/semaphore"
)

var ErrSessionStartAdmissionBusy = errors.New("session start admission is busy")

type SessionInUseError struct {
	SessionID runtimeids.SessionID
}

func (e *SessionInUseError) Error() string {
	return fmt.Sprintf("Session %q is in use", e.SessionID)
}

type sessionAdmissionGate struct {
	authority *Authority
	id        runtimeids.SessionID
	lock      *semaphore.Weighted
	blocks    map[*SessionStartBlock]struct{}
	users     int
}

type SessionStartBlock struct {
	authority  *Authority
	sessionIDs []runtimeids.SessionID
	once       sync.Once
}

type maintenanceAuthorization struct{ block *SessionStartBlock }

func (a *Authority) retainGate(sessionID runtimeids.SessionID) *sessionAdmissionGate {
	a.mu.Lock()
	gate := a.gates[sessionID]
	if gate == nil {
		gate = &sessionAdmissionGate{authority: a, id: sessionID, lock: semaphore.NewWeighted(1)}
		a.gates[sessionID] = gate
	}
	gate.users++
	a.mu.Unlock()
	return gate
}

func (gate *sessionAdmissionGate) release() {
	a := gate.authority
	a.mu.Lock()
	defer a.mu.Unlock()
	gate.users--
	if gate.users < 0 {
		panic("Session admission gate released more than once")
	}
	// At zero users only outstanding start blocks retain the gate.
	if gate.users == 0 && len(gate.blocks) == 0 {
		delete(a.gates, gate.id)
		if len(a.gates) == 0 {
			a.gates = make(map[runtimeids.SessionID]*sessionAdmissionGate)
		}
	}
}

func (a *Authority) lockSession(ctx context.Context, id runtimeids.SessionID) (*sessionAdmissionGate, error) {
	gate := a.retainGate(id)
	if err := gate.lock.Acquire(ctx, 1); err != nil {
		gate.release()
		return nil, context.Cause(ctx)
	}
	return gate, nil
}

func (a *Authority) tryLockSession(id runtimeids.SessionID) *sessionAdmissionGate {
	gate := a.retainGate(id)
	if gate.lock.TryAcquire(1) {
		return gate
	}
	gate.release()
	return nil
}

func (gate *sessionAdmissionGate) unlock() {
	gate.lock.Release(1)
	gate.release()
}

func (a *Authority) lockSessionUntilReady(id runtimeids.SessionID) *sessionAdmissionGate {
	gate, err := a.lockSession(context.Background(), id)
	if err != nil {
		panic(err)
	}
	return gate
}

func (a *Authority) BlockSessionStarts(ctx context.Context, sessionIDs []runtimeids.SessionID) (*SessionStartBlock, error) {
	normalizedSessionIDs, err := a.startBlockIDs(ctx, sessionIDs)
	if err != nil {
		return nil, err
	}
	block := &SessionStartBlock{authority: a}
	for _, sessionID := range normalizedSessionIDs {
		gate := a.lockSessionUntilReady(sessionID)
		if err := context.Cause(ctx); err != nil {
			gate.unlock()
			block.Release()
			return nil, err
		}
		block.addLocked(gate)
		gate.unlock()
	}
	return block, nil
}

func (a *Authority) TryBlockSessionStarts(ctx context.Context, sessionIDs []runtimeids.SessionID) (*SessionStartBlock, error) {
	normalizedSessionIDs, err := a.startBlockIDs(ctx, sessionIDs)
	if err != nil {
		return nil, err
	}
	block := &SessionStartBlock{authority: a}
	locked := make([]*sessionAdmissionGate, 0, len(normalizedSessionIDs))
	defer func() {
		for index := len(locked) - 1; index >= 0; index-- {
			locked[index].unlock()
		}
	}()
	for _, sessionID := range normalizedSessionIDs {
		gate := a.tryLockSession(sessionID)
		if gate == nil {
			return nil, sessionStartAdmissionBusyError(sessionID)
		}
		locked = append(locked, gate)
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	for _, gate := range locked {
		if len(gate.blocks) != 0 {
			return nil, sessionStartAdmissionBusyError(gate.id)
		}
	}
	for _, gate := range locked {
		block.addLocked(gate)
	}
	return block, nil
}

func (b *SessionStartBlock) addLocked(gate *sessionAdmissionGate) {
	if gate.blocks == nil {
		gate.blocks = make(map[*SessionStartBlock]struct{})
	}
	gate.blocks[b] = struct{}{}
	b.sessionIDs = append(b.sessionIDs, gate.id)
}

func (a *Authority) startBlockIDs(ctx context.Context, sessionIDs []runtimeids.SessionID) ([]runtimeids.SessionID, error) {
	if a == nil {
		return nil, errors.New("session runtime authority is required")
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if len(sessionIDs) == 0 {
		return nil, errors.New("session ids are required")
	}
	normalized := slices.Clone(sessionIDs)
	slices.SortFunc(normalized, func(left, right runtimeids.SessionID) int {
		return strings.Compare(left.String(), right.String())
	})
	return slices.Compact(normalized), nil
}

func sessionStartAdmissionBusyError(sessionID runtimeids.SessionID) error {
	return errors.Join(ErrSessionStartAdmissionBusy, fmt.Errorf("session %s admission is busy", sessionID))
}

func (b *SessionStartBlock) AuthorizeMaintenance(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, maintenanceAuthorization{b}, true)
}

func (b *SessionStartBlock) Release() {
	b.once.Do(func() {
		for index := len(b.sessionIDs) - 1; index >= 0; index-- {
			id := b.sessionIDs[index]
			gate := b.authority.lockSessionUntilReady(id)
			if _, exists := gate.blocks[b]; !exists {
				panic(fmt.Sprintf("session start block for session %s underflow", id))
			}
			delete(gate.blocks, b)
			gate.unlock()
		}
	})
}

func (g *sessionAdmissionGate) maintenanceAuthorized(ctx context.Context) bool {
	for block := range g.blocks {
		if ctx.Value(maintenanceAuthorization{block}) != true {
			return false
		}
	}
	return true
}

func sessionStartsBlockedError(sessionID runtimeids.SessionID) error {
	return errors.Join(ErrSessionStartsBlocked, fmt.Errorf("session %s starts are blocked", sessionID))
}

func (a *Authority) WithDestructiveSessionAdmission(
	ctx context.Context,
	sessionID runtimeids.SessionID,
	callback func(context.Context) error,
) error {
	if a == nil {
		return errors.New("session runtime authority is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if callback == nil {
		return errors.New("destructive Session callback is required")
	}
	release, err := a.BlockSessionStarts(
		ctx,
		[]runtimeids.SessionID{sessionID},
	)
	if err != nil {
		return err
	}
	defer release.Release()

	gate, err := a.lockSession(ctx, sessionID)
	if err != nil {
		return err
	}
	defer gate.unlock()
	if err := context.Cause(ctx); err != nil {
		return err
	}

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return ErrAuthorityClosed
	}
	resource := a.resources[sessionID]
	a.mu.Unlock()
	if resource != nil {
		resource.mu.Lock()
		if resource.state != AgentResourceReady ||
			resource.busyLocked() ||
			resource.engine == nil ||
			!resource.engine.BeginRetirement() {
			resource.mu.Unlock()
			return &SessionInUseError{SessionID: sessionID}
		}
		closed, closeErr := a.closeAdmittedResourceLocked(ctx, resource, runtime.QueuedUserMessageFailureClosing)
		if closeErr != nil {
			return closeErr
		}
		if !closed {
			return a.invariant(
				"destructive Session admission",
				fmt.Errorf("Session %s Runtime did not close after retirement", sessionID),
			)
		}
	}
	return callback(ctx)
}

func (a *Authority) WithSessionStore(ctx context.Context, descriptor session.SessionDescriptor, callback func(context.Context, *session.Store) error) error {
	if a == nil {
		return errors.New("session runtime authority is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	sessionID := descriptor.SessionID()
	if callback == nil {
		return errors.New("session store callback is required")
	}
	gate := a.lockSessionUntilReady(sessionID)
	defer gate.unlock()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	a.mu.Lock()
	resource := a.resources[sessionID]
	a.mu.Unlock()
	if resource != nil {
		return resource.withStoreUnderAdmission(ctx, callback)
	}
	store, err := a.materializeRuntimeStore(descriptor)
	if err != nil {
		return err
	}
	return callback(ctx, store)
}

type DormantSessionStoreAdmission struct {
	RuntimeAvailable bool
}

func (a *Authority) WithDormantSessionStore(
	ctx context.Context,
	descriptor session.SessionDescriptor,
	callback func(context.Context, *session.Store) error,
) (DormantSessionStoreAdmission, error) {
	if a == nil {
		return DormantSessionStoreAdmission{}, errors.New("session runtime authority is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := context.Cause(ctx); err != nil {
		return DormantSessionStoreAdmission{}, err
	}
	sessionID := descriptor.SessionID()
	if callback == nil {
		return DormantSessionStoreAdmission{}, errors.New("session store callback is required")
	}
	gate := a.lockSessionUntilReady(sessionID)
	defer gate.unlock()
	if len(gate.blocks) != 0 {
		return DormantSessionStoreAdmission{}, sessionStartsBlockedError(sessionID)
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return DormantSessionStoreAdmission{}, ErrAuthorityClosed
	}
	resource := a.resources[sessionID]
	a.mu.Unlock()
	if resource != nil {
		return DormantSessionStoreAdmission{RuntimeAvailable: true}, nil
	}
	store, err := a.materializeRuntimeStore(descriptor)
	if err != nil {
		return DormantSessionStoreAdmission{}, err
	}
	if err := callback(ctx, store); err != nil {
		return DormantSessionStoreAdmission{}, err
	}
	return DormantSessionStoreAdmission{}, nil
}

func (a *Authority) WithSessionChatSettings(
	ctx context.Context,
	sessionID string,
	callback func(context.Context, *session.Store, *runtime.Engine) (retire bool, err error),
) error {
	if callback == nil {
		return errors.New("Session Chat settings callback is required")
	}
	id := runtimeids.SessionIDFromProto(strings.TrimSpace(sessionID))
	return a.withMaintenanceResourceAdmission(ctx, id, maintenanceAdmissionSessionChatSettings, func(
		runCtx context.Context,
		store *session.Store,
		_ *agentResource,
		engine *runtime.Engine,
	) (bool, error) {
		return callback(runCtx, store, engine)
	})
}
