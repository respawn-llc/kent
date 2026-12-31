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
	"github.com/google/uuid"
)

type pendingQuestionBatch struct {
	stepID             string
	roster             askquestion.QuestionBatch
	unmaterialized     map[string]struct{}
	notificationID     *string
	attentionPublished bool
}

func (e *authorityRuntimeEntry) prepareBatch(stepID string, batch askquestion.QuestionBatch) error {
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
		stepID: stepID, roster: batch, unmaterialized: unmaterialized,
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
			ToolCallIDs: batch.roster.ToolCallIDs(), UnmaterializedCount: uint32(len(batch.unmaterialized)),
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

func (e *authorityRuntimeEntry) beginPrompt(scopeID runtimeids.ExecutionScopeID, req askquestion.AskQuestionRequest, createdAt time.Time) (snapshot runtimeview.PendingPromptSnapshot, admitted, firstBatchQuestion bool) {
	toolCallID := strings.TrimSpace(string(req.ToolCallID))
	var notificationID *string
	if req.QuestionBatch != nil {
		batch := e.batch
		if batch == nil || batch.stepID != req.StepID || !batch.roster.Equal(req.QuestionBatch) {
			return runtimeview.PendingPromptSnapshot{}, false, false
		}
		if _, awaiting := batch.unmaterialized[toolCallID]; !awaiting {
			return runtimeview.PendingPromptSnapshot{}, false, false
		}
		delete(batch.unmaterialized, toolCallID)
		if batch.roster.Len() > 1 && !req.Approval &&
			(req.AttentionTarget == nil || req.AttentionTarget.Kind == clientui.AttentionNotificationTargetSessionPrompt) {
			if batch.notificationID == nil {
				batch.notificationID = new(uuid.NewString())
				firstBatchQuestion = true
			}
			notificationID = batch.notificationID
		}
	}
	pending := slices.Clone(e.prompts())
	if i := pending.index(toolCallID); i != nil {
		pending = slices.Delete(pending, *i, *i+1)
	}
	pending = append(pending, runtimeview.PendingPromptSnapshot{
		Request: req.Clone(), CreatedAt: createdAt, ScopeID: scopeID, QuestionBatchNotificationID: notificationID,
	})
	e.storePrompts(pending)
	return pending[*pending.index(toolCallID)], true, firstBatchQuestion
}

func (e *authorityRuntimeEntry) completePrompt(scopeID runtimeids.ExecutionScopeID, requestID string) (runtimeview.PendingPromptSnapshot, bool) {
	pending := e.prompts()
	i := pending.index(strings.TrimSpace(requestID))
	if i == nil || pending[*i].ScopeID != scopeID {
		return runtimeview.PendingPromptSnapshot{}, false
	}
	e.storePrompts(slices.Delete(slices.Clone(pending), *i, *i+1))
	return pending[*i], true
}

type pendingPrompts []runtimeview.PendingPromptSnapshot

func (items pendingPrompts) index(id string) *int {
	for i, item := range items {
		if strings.TrimSpace(string(item.Request.ToolCallID)) == id {
			return &i
		}
	}
	return nil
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
		if snapshot.QuestionBatchNotificationID != nil {
			snapshot.QuestionBatchNotificationID = new(*snapshot.QuestionBatchNotificationID)
		}
		if snapshot.Batch != nil {
			batch := *snapshot.Batch
			batch.ToolCallIDs = slices.Clone(batch.ToolCallIDs)
			snapshot.Batch = &batch
		}
		out[i] = snapshot
	}
	return out
}
