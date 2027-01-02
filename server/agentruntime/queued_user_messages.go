package runtime

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"core/shared/runtimeids"
	"core/shared/runtimeinput"
)

var errInvalidQueuedUserMessage = errors.New("queued message requires a role and content")
var errDuplicateQueuedUserMessageID = errors.New("queued message identity is already pending")

type queuedUserMessageStore struct {
	mu    sync.Mutex
	items []queuedUserMessageEntry
}

type queuedUserMessage struct {
	message QueuedUserMessage
	*queuedUserMessageAssociation
	shellOutcome *userShellOutcome
}

type queuedUserMessageEntry struct {
	queuedUserMessage
	claim           *queuedUserMessageClaim
	removeOnRelease bool
}

func (e queuedUserMessageEntry) canRemoveUnstarted() bool {
	return e.claim == nil && e.shellOutcome == nil
}

func (m queuedUserMessage) runnable() bool {
	return m.steerAdmission != nil || m.autoStart
}

func (s *queuedUserMessageStore) nextRunnable() *queuedUserMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nextRunnableLocked()
}

func (s *queuedUserMessageStore) nextRunnableLocked() *queuedUserMessage {
	for _, pending := range s.items {
		if pending.claim == nil && pending.runnable() {
			return &pending.queuedUserMessage
		}
	}
	return nil
}

func (s *queuedUserMessageStore) SetShellOutcome(claim *queuedUserMessageClaim, index int, outcome userShellOutcome) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.items {
		pending := &s.items[i]
		if pending.claim == claim && pending.message.ID == claim.items[index].message.ID {
			pending.shellOutcome = &outcome
			claim.items[index].shellOutcome = &outcome
			return
		}
	}
	panic("Shell execution lost its claimed action")
}

type queuedUserMessageClaim struct {
	items []queuedUserMessage
}

func newQueuedUserMessageStore() *queuedUserMessageStore {
	return &queuedUserMessageStore{}
}

type queuedUserMessageAssociation struct {
	run            *liveRunGroup
	steerAdmission *pendingWorkSteerAdmission
	autoStart      bool
	owner          QueueInputOwner
}

type QueueInputOwner struct {
	Scope       *runtimeids.ExecutionScopeID
	Capture     *QueuedInputCapture
	HeadlessRun bool
}

type queuedInputBinding struct {
	handle *LiveRunWaitHandle
	err    error
}

type QueuedInputCapture struct {
	once   sync.Once
	bound  chan struct{}
	result queuedInputBinding
}

func NewQueuedInputCapture() *QueuedInputCapture {
	return &QueuedInputCapture{bound: make(chan struct{})}
}

func (c *QueuedInputCapture) resolve(handle *LiveRunWaitHandle, err error) {
	if c != nil {
		c.once.Do(func() {
			c.result = queuedInputBinding{handle: handle, err: err}
			close(c.bound)
		})
	}
}

// Settled follows the same Live Run completion that Wait hands to observers.
func (c *QueuedInputCapture) Settled() bool {
	select {
	case <-c.bound:
		if c.result.handle == nil {
			return true
		}
		select {
		case <-c.result.handle.Done():
			return true
		default:
		}
	default:
	}
	return false
}

func (c *QueuedInputCapture) Wait(ctx context.Context, executionDone <-chan struct{}) (*LiveRunWaitHandle, error) {
	select {
	case <-c.bound:
		return c.result.handle, c.result.err
	case <-executionDone:
		select {
		case <-c.bound:
			return c.result.handle, c.result.err
		default:
			return nil, ErrNoActiveLiveRun
		}
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// The admission owner serializes inserts, so a checked identity stays available
// while the owner persists the first prompt preview.
func (s *queuedUserMessageStore) validateAdmission(item QueuedUserMessage) error {
	if (item.Message == nil) == (item.Shell == nil) {
		return errors.New("pending input requires exactly one message or Shell action")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, pending := range s.items {
		if pending.message.ID == item.ID {
			return errDuplicateQueuedUserMessageID
		}
	}
	return nil
}

func (s *queuedUserMessageStore) enqueue(item QueuedUserMessage, association queuedUserMessageAssociation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = append(s.items, queuedUserMessageEntry{queuedUserMessage: queuedUserMessage{
		message:                      item,
		queuedUserMessageAssociation: &association,
	}})
}

func (m QueuedUserMessage) DisplayText() string {
	return m.CanonicalPresentation
}

func (s *queuedUserMessageStore) DiscardItem(queueItemID string) (queuedUserMessage, bool) {
	id := strings.TrimSpace(queueItemID)
	if s == nil {
		return queuedUserMessage{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for index, pending := range s.items {
		if pending.message.ID == id && pending.canRemoveUnstarted() {
			pending.owner.Capture.resolve(nil, context.Canceled)
			s.items = slices.Delete(s.items, index, index+1)
			return pending.queuedUserMessage, true
		}
	}
	return queuedUserMessage{}, false
}

func (s *queuedUserMessageStore) ClaimSteers() *queuedUserMessageClaim {
	return s.claim(func(pending queuedUserMessage) bool {
		return pending.steerAdmission != nil
	})
}

// The Step admits one exact action. Discard stays available through the
// worktree boundary; a successor needs its own Step if that action disappears.
func (s *queuedUserMessageStore) ClaimQueuedTurn(admitted *queuedUserMessage) *queuedUserMessageClaim {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.nextRunnableLocked()
	if next == nil || next.queuedUserMessageAssociation != admitted.queuedUserMessageAssociation {
		return nil
	}
	selectedQueue := false
	steerLed := next.steerAdmission != nil && next.message.Disposition == runtimeinput.InputAdmissionStartedTurn
	return s.claimLocked(func(pending queuedUserMessage) bool {
		if next.message.Shell != nil {
			return pending.queuedUserMessageAssociation == next.queuedUserMessageAssociation
		}
		if pending.steerAdmission != nil {
			return true
		}
		if steerLed || !pending.autoStart || selectedQueue {
			return false
		}
		selectedQueue = true
		return true
	})
}

func (s *queuedUserMessageStore) claim(selected func(queuedUserMessage) bool) *queuedUserMessageClaim {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.claimLocked(selected)
}

func (s *queuedUserMessageStore) claimLocked(selected func(queuedUserMessage) bool) *queuedUserMessageClaim {
	var claim *queuedUserMessageClaim
	for index := range s.items {
		pending := &s.items[index]
		if pending.claim != nil || !selected(pending.queuedUserMessage) {
			continue
		}
		if claim == nil {
			claim = &queuedUserMessageClaim{}
		}
		pending.claim = claim
		claim.items = append(claim.items, pending.queuedUserMessage)
	}
	return claim
}

func (s *queuedUserMessageStore) FinalizeClaimItems(claim *queuedUserMessageClaim, ids map[string]struct{}) {
	s.finishClaimItems(claim, ids, nil)
}

func (s *queuedUserMessageStore) FailClaimItems(claim *queuedUserMessageClaim, ids map[string]struct{}) (technical []queuedUserMessage, stopped []QueuedUserMessage) {
	s.finishClaimItems(claim, ids, func(pending queuedUserMessageEntry) {
		if pending.removeOnRelease {
			stopped = append(stopped, pending.message)
		} else {
			technical = append(technical, pending.queuedUserMessage)
		}
	})
	return technical, stopped
}

func (s *queuedUserMessageStore) finishClaimItems(claim *queuedUserMessageClaim, ids map[string]struct{}, finish func(queuedUserMessageEntry)) {
	if s == nil || claim == nil || len(ids) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	s.removeMatching(func(pending *queuedUserMessageEntry) bool {
		_, selected := ids[pending.message.ID]
		if !selected || pending.claim != claim {
			return false
		}
		if finish != nil {
			finish(*pending)
		}
		count++
		return true
	})
	if count != len(ids) {
		panic("queued user message claim lost an owned item before settlement")
	}
}

func (s *queuedUserMessageStore) ClaimStopped(claim *queuedUserMessageClaim) bool {
	if claim == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, pending := range s.items {
		if pending.claim == claim && pending.removeOnRelease {
			return true
		}
	}
	return false
}

func (s *queuedUserMessageStore) ReleaseClaim(claim *queuedUserMessageClaim) (removed []QueuedUserMessage) {
	if s == nil || claim == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeMatching(func(pending *queuedUserMessageEntry) bool {
		if pending.claim != claim {
			return false
		}
		pending.claim = nil
		if pending.removeOnRelease && pending.canRemoveUnstarted() {
			removed = append(removed, pending.message)
			return true
		}
		return false
	})
	return removed
}

func (s *queuedUserMessageStore) Drain() []queuedUserMessage {
	return s.drain(nil, nil, false)
}

func (s *queuedUserMessageStore) DrainStopped(run *liveRunGroup) []queuedUserMessage {
	return s.drain(run, nil, true)
}

// A scoped drain also marks its claimed or started entries for Stop settlement.
func (s *queuedUserMessageStore) drain(run *liveRunGroup, scope *runtimeids.ExecutionScopeID, stopped bool) (drained []queuedUserMessage) {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeMatching(func(pending *queuedUserMessageEntry) bool {
		groupMatch := run != nil && pending.run == run
		scopeMatch := scope != nil && pending.owner.Scope != nil && *scope == *pending.owner.Scope
		if stopped && !groupMatch && !scopeMatch {
			return false
		}
		pending.owner.Capture.resolve(nil, context.Canceled)
		if pending.canRemoveUnstarted() {
			drained = append(drained, pending.queuedUserMessage)
			return true
		}
		if stopped {
			pending.removeOnRelease = true
		}
		return false
	})
	return drained
}

func (s *queuedUserMessageStore) bindClaim(claim *queuedUserMessageClaim, run *liveRunGroup) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range claim.items {
		item.run = run
		item.owner.Scope = nil
		item.owner.Capture.resolve(run.outcome, nil)
		item.owner.Capture = nil
	}
}

func (s *queuedUserMessageStore) hasSteerFor(run *liveRunGroup) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.items {
		if item.run == run && item.steerAdmission != nil {
			return true
		}
	}
	return false
}

// The caller holds mu. The predicate may update entries kept in the store.
func (s *queuedUserMessageStore) removeMatching(remove func(*queuedUserMessageEntry) bool) {
	kept := 0
	for i := range s.items {
		if !remove(&s.items[i]) {
			s.items[kept] = s.items[i]
			kept++
		}
	}
	clear(s.items[kept:])
	s.items = s.items[:kept]
}

func (s *queuedUserMessageStore) HasPending() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.items) > 0
}

func (s *queuedUserMessageStore) HasPendingSteers() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, pending := range s.items {
		if pending.steerAdmission != nil && pending.claim == nil {
			return true
		}
	}
	return false
}

func (s *queuedUserMessageStore) Snapshot() []QueuedUserMessage {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]QueuedUserMessage, 0, len(s.items))
	for _, pending := range s.items {
		out = append(out, pending.message)
	}
	return out
}

func (s *queuedUserMessageStore) EntrySnapshot() []queuedUserMessage {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]queuedUserMessage, 0, len(s.items))
	for _, pending := range s.items {
		entry := pending.queuedUserMessage
		association := *entry.queuedUserMessageAssociation
		entry.queuedUserMessageAssociation = &association
		entry.steerAdmission = clonePendingWorkSteerAdmission(entry.steerAdmission)
		out = append(out, entry)
	}
	return out
}

func clonePendingWorkSteerAdmission(value *pendingWorkSteerAdmission) *pendingWorkSteerAdmission {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}
