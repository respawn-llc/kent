package registry

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"core/server/runtimeview"
	"core/server/sessionruntime"
	askquestion "core/server/tools"
	"core/shared/clientui"
	"core/shared/runtimeids"
)

type pendingQuestionBatch struct {
	stepID             string
	toolCallIDs        []string
	unmaterialized     map[string]struct{}
	attentionPublished bool
}

func (e *authorityRuntimeEntry) prepareBatch(stepID string, batch *askquestion.AskQuestionBatchMetadata) error {
	if _, err := runtimeids.ParseStepID(stepID); err != nil {
		return err
	}
	toolCallIDs := batch.ToolCallIDs()
	if len(toolCallIDs) == 0 {
		return fmt.Errorf("prepared Question batch is empty")
	}
	unmaterialized := make(map[string]struct{}, len(toolCallIDs))
	for _, id := range toolCallIDs {
		unmaterialized[id] = struct{}{}
	}
	e.batch = &pendingQuestionBatch{
		stepID: stepID, toolCallIDs: toolCallIDs, unmaterialized: unmaterialized,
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
	e.storePrompts(slices.Clone(e.prompts()))
	return true
}

// publicationMu owns mutations. Readers use the latest immutable projection.
func (e *authorityRuntimeEntry) storePrompts(pending pendingPrompts) {
	if len(pending) == 0 {
		e.pending.Store(nil)
		return
	}
	if batch := e.batch; batch != nil {
		projection := &clientui.QuestionBatch{
			ToolCallIDs: batch.toolCallIDs, UnmaterializedCount: uint32(len(batch.unmaterialized)),
		}
		for i, item := range pending {
			if item.Request.StepID == batch.stepID {
				pending[i].Batch = projection
			}
		}
	}
	pending.sort()
	e.pending.Store(&pending)
}

func (e *authorityRuntimeEntry) beginPrompt(scopeID runtimeids.ExecutionScopeID, req askquestion.AskQuestionRequest, createdAt time.Time) (runtimeview.PendingPromptSnapshot, bool) {
	toolCallID := strings.TrimSpace(string(req.ToolCallID))
	if req.QuestionBatch != nil {
		batch := e.batch
		if batch == nil || batch.stepID != req.StepID || !req.QuestionBatch.Matches(batch.toolCallIDs) {
			return runtimeview.PendingPromptSnapshot{}, false
		}
		if _, awaiting := batch.unmaterialized[toolCallID]; !awaiting {
			return runtimeview.PendingPromptSnapshot{}, false
		}
		delete(batch.unmaterialized, toolCallID)
	}
	pending := slices.Clone(e.prompts())
	if i := pending.index(toolCallID); i >= 0 {
		pending = slices.Delete(pending, i, i+1)
	}
	pending = append(pending, runtimeview.PendingPromptSnapshot{Request: req.Clone(), CreatedAt: createdAt, ScopeID: scopeID})
	e.storePrompts(pending)
	return pending[pending.index(toolCallID)], true
}

func (e *authorityRuntimeEntry) completePrompt(scopeID runtimeids.ExecutionScopeID, requestID string) (runtimeview.PendingPromptSnapshot, bool) {
	pending := e.prompts()
	i := pending.index(strings.TrimSpace(requestID))
	if i < 0 || pending[i].ScopeID != scopeID {
		return runtimeview.PendingPromptSnapshot{}, false
	}
	e.storePrompts(slices.Delete(slices.Clone(pending), i, i+1))
	return pending[i], true
}

type pendingPrompts []runtimeview.PendingPromptSnapshot

func (items pendingPrompts) index(id string) int {
	return slices.IndexFunc(items, func(item runtimeview.PendingPromptSnapshot) bool {
		return strings.TrimSpace(string(item.Request.ToolCallID)) == id
	})
}

func (e *authorityRuntimeEntry) prompts() pendingPrompts {
	if e != nil {
		if pending := e.pending.Load(); pending != nil {
			return *pending
		}
	}
	return nil
}

func (items pendingPrompts) sort() {
	stepCreatedAt := make(map[string]time.Time)
	for _, item := range items {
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
}

func (items pendingPrompts) clone() []runtimeview.PendingPromptSnapshot {
	out := make([]runtimeview.PendingPromptSnapshot, len(items))
	for i, snapshot := range items {
		snapshot.Request = snapshot.Request.Clone()
		if snapshot.Batch != nil {
			batch := *snapshot.Batch
			batch.ToolCallIDs = slices.Clone(batch.ToolCallIDs)
			snapshot.Batch = &batch
		}
		out[i] = snapshot
	}
	return out
}
