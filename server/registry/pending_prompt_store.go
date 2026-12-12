package registry

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"core/server/sessionruntime"
	askquestion "core/server/tools"
	"core/shared/clientui"
	"core/shared/runtimeids"
)

type PendingPromptSnapshot struct {
	Request   askquestion.AskQuestionRequest
	CreatedAt time.Time
	Resource  runtimeids.SessionResourceRef
	ScopeID   runtimeids.ExecutionScopeID
	Batch     *clientui.QuestionBatch
}

type pendingQuestionBatch struct {
	stepID         string
	toolCallIDs    []string
	unmaterialized map[string]struct{}
}

func (e *authorityRuntimeEntry) prepareBatch(stepID string, toolCallIDs []string) error {
	if _, err := runtimeids.ParseStepID(stepID); err != nil {
		return err
	}
	if len(toolCallIDs) == 0 {
		return fmt.Errorf("prepared Question batch is empty")
	}
	unmaterialized := make(map[string]struct{}, len(toolCallIDs))
	for _, id := range toolCallIDs {
		if err := runtimeids.ToolCallID(id).Validate(); err != nil {
			return err
		}
		if _, exists := unmaterialized[id]; exists {
			return fmt.Errorf("prepared Question batch repeats tool call %q", id)
		}
		unmaterialized[id] = struct{}{}
	}
	e.batch = &pendingQuestionBatch{
		stepID: stepID, toolCallIDs: slices.Clone(toolCallIDs), unmaterialized: unmaterialized,
	}
	return nil
}

func (e *authorityRuntimeEntry) finishCandidate(stepID, toolCallID string) bool {
	batch := e.batch
	if batch == nil || batch.stepID != stepID {
		return false
	}
	if _, exists := batch.unmaterialized[toolCallID]; !exists {
		return false
	}
	delete(batch.unmaterialized, toolCallID)
	e.storePrompts(maps.Clone(e.prompts()))
	return true
}

// publicationMu owns mutations. Readers use the latest immutable projection.
func (e *authorityRuntimeEntry) storePrompts(pending map[string]PendingPromptSnapshot) {
	if len(pending) == 0 {
		e.pending.Store(nil)
		if e.batch != nil && len(e.batch.unmaterialized) == 0 {
			e.batch = nil
		}
		return
	}
	if batch := e.batch; batch != nil {
		projection := &clientui.QuestionBatch{
			ToolCallIDs: batch.toolCallIDs, UnmaterializedCount: uint32(len(batch.unmaterialized)),
		}
		for id, item := range pending {
			if item.Request.StepID == batch.stepID {
				item.Batch = projection
				pending[id] = item
			}
		}
	}
	e.pending.Store(&pending)
}

func (e *authorityRuntimeEntry) beginPrompt(scopeID runtimeids.ExecutionScopeID, req askquestion.AskQuestionRequest, createdAt time.Time) (PendingPromptSnapshot, bool) {
	toolCallID := strings.TrimSpace(string(req.ToolCallID))
	if req.QuestionBatch != nil {
		batch := e.batch
		if batch == nil || batch.stepID != req.StepID || !slices.Equal(batch.toolCallIDs, req.QuestionBatch.BatchToolCallIDs) {
			return PendingPromptSnapshot{}, false
		}
		delete(batch.unmaterialized, toolCallID)
	}
	pending := maps.Clone(e.prompts())
	if pending == nil {
		pending = make(map[string]PendingPromptSnapshot)
	}
	pending[toolCallID] = PendingPromptSnapshot{Request: req.Clone(), CreatedAt: createdAt, Resource: e.ref, ScopeID: scopeID}
	e.storePrompts(pending)
	return clonePendingPromptSnapshot(pending[toolCallID]), true
}

func (e *authorityRuntimeEntry) completePrompt(scopeID runtimeids.ExecutionScopeID, requestID string) (PendingPromptSnapshot, bool) {
	askID := strings.TrimSpace(requestID)
	pending := e.prompts()
	entry, exists := pending[askID]
	if !exists || entry.ScopeID != scopeID {
		return PendingPromptSnapshot{}, false
	}
	next := maps.Clone(pending)
	delete(next, askID)
	e.storePrompts(next)
	return clonePendingPromptSnapshot(entry), true
}

func (e *authorityRuntimeEntry) prompts() map[string]PendingPromptSnapshot {
	if e != nil {
		if pending := e.pending.Load(); pending != nil {
			return *pending
		}
	}
	return nil
}

func listPendingPrompts(pending map[string]PendingPromptSnapshot) []PendingPromptSnapshot {
	items := make([]PendingPromptSnapshot, 0, len(pending))
	stepCreatedAt := make(map[string]time.Time)
	for _, item := range pending {
		items = append(items, clonePendingPromptSnapshot(item))
		createdAt, exists := stepCreatedAt[item.Request.StepID]
		if !exists || item.CreatedAt.Before(createdAt) {
			stepCreatedAt[item.Request.StepID] = item.CreatedAt
		}
	}
	sort.Slice(items, func(i, j int) bool {
		left, right := items[i], items[j]
		if left.Request.StepID != right.Request.StepID {
			leftTime, rightTime := stepCreatedAt[left.Request.StepID], stepCreatedAt[right.Request.StepID]
			if !leftTime.Equal(rightTime) {
				return leftTime.Before(rightTime)
			}
			return left.Request.StepID < right.Request.StepID
		}
		return sessionruntime.SameStepPendingPromptOrderLess(left.Request, left.CreatedAt, right.Request, right.CreatedAt)
	})
	return items
}

func clonePendingPromptSnapshot(snapshot PendingPromptSnapshot) PendingPromptSnapshot {
	snapshot.Request = snapshot.Request.Clone()
	if snapshot.Batch != nil {
		batch := *snapshot.Batch
		batch.ToolCallIDs = append([]string(nil), batch.ToolCallIDs...)
		snapshot.Batch = &batch
	}
	return snapshot
}
