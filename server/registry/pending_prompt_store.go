package registry

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"core/server/runtimeview"
	"core/server/sessionruntime"
	askquestion "core/server/tools"
	"core/shared/clientui"
	"core/shared/runtimeids"
	"github.com/google/uuid"
)

type pendingQuestionBatch struct {
	stepID             string
	toolCallIDs        []string
	unmaterialized     map[string]struct{}
	notificationID     *string
	attentionPublished bool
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
func (e *authorityRuntimeEntry) storePrompts(pending map[string]runtimeview.PendingPromptSnapshot) {
	if len(pending) == 0 {
		e.pending.Store(nil)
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

func (e *authorityRuntimeEntry) beginPrompt(scopeID runtimeids.ExecutionScopeID, req askquestion.AskQuestionRequest, createdAt time.Time) (snapshot runtimeview.PendingPromptSnapshot, admitted, firstBatchQuestion bool) {
	toolCallID := strings.TrimSpace(string(req.ToolCallID))
	var notificationID *string
	if req.QuestionBatch != nil {
		batch := e.batch
		if batch == nil || batch.stepID != req.StepID || !slices.Equal(batch.toolCallIDs, req.QuestionBatch.BatchToolCallIDs) {
			return runtimeview.PendingPromptSnapshot{}, false, false
		}
		if _, awaiting := batch.unmaterialized[toolCallID]; !awaiting {
			return runtimeview.PendingPromptSnapshot{}, false, false
		}
		delete(batch.unmaterialized, toolCallID)
		if len(batch.toolCallIDs) > 1 && !req.Approval &&
			(req.AttentionTarget == nil || req.AttentionTarget.Kind == clientui.AttentionNotificationTargetSessionPrompt) {
			if batch.notificationID == nil {
				batch.notificationID = new(uuid.NewString())
				firstBatchQuestion = true
			}
			notificationID = batch.notificationID
		}
	}
	pending := maps.Clone(e.prompts())
	if pending == nil {
		pending = make(map[string]runtimeview.PendingPromptSnapshot)
	}
	pending[toolCallID] = runtimeview.PendingPromptSnapshot{
		Request: req.Clone(), CreatedAt: createdAt, ScopeID: scopeID, QuestionBatchNotificationID: notificationID,
	}
	e.storePrompts(pending)
	return clonePendingPromptSnapshot(pending[toolCallID]), true, firstBatchQuestion
}

func (e *authorityRuntimeEntry) completePrompt(scopeID runtimeids.ExecutionScopeID, requestID string) (runtimeview.PendingPromptSnapshot, bool) {
	askID := strings.TrimSpace(requestID)
	pending := e.prompts()
	entry, exists := pending[askID]
	if !exists || entry.ScopeID != scopeID {
		return runtimeview.PendingPromptSnapshot{}, false
	}
	next := maps.Clone(pending)
	delete(next, askID)
	e.storePrompts(next)
	return clonePendingPromptSnapshot(entry), true
}

func (e *authorityRuntimeEntry) prompts() map[string]runtimeview.PendingPromptSnapshot {
	if e != nil {
		if pending := e.pending.Load(); pending != nil {
			return *pending
		}
	}
	return nil
}

func listPendingPrompts(pending map[string]runtimeview.PendingPromptSnapshot) []runtimeview.PendingPromptSnapshot {
	items := make([]runtimeview.PendingPromptSnapshot, 0, len(pending))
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

func clonePendingPromptSnapshot(snapshot runtimeview.PendingPromptSnapshot) runtimeview.PendingPromptSnapshot {
	snapshot.Request = snapshot.Request.Clone()
	if snapshot.QuestionBatchNotificationID != nil {
		snapshot.QuestionBatchNotificationID = new(*snapshot.QuestionBatchNotificationID)
	}
	if snapshot.Batch != nil {
		batch := *snapshot.Batch
		batch.ToolCallIDs = append([]string(nil), batch.ToolCallIDs...)
		snapshot.Batch = &batch
	}
	return snapshot
}
