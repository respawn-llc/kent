package workflowattention

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"core/server/workflow"
	"core/server/workflowstore"
	"core/shared/clientui"
	"core/shared/runtimeids"
)

type PendingProjections interface {
	PendingApprovalAttentionProjection(context.Context, workflow.ApprovalID) (workflowstore.ApprovalAttentionProjection, bool, error)
	PendingInterruptedCurrentNodeAttentionProjection(context.Context, workflow.CurrentNodeReference) (workflowstore.InterruptedCurrentNodeAttentionProjection, bool, error)
}

type Publisher interface {
	PublishPending(clientui.AttentionNotification) error
	PublishResolved(*string, clientui.AttentionNotificationID, time.Time) error
}

type Finalizer struct {
	mu        sync.Mutex
	store     PendingProjections
	publisher Publisher
}

func NewFinalizer(store PendingProjections, publisher Publisher) *Finalizer {
	return &Finalizer{store: store, publisher: publisher}
}

func (f *Finalizer) PublishPendingApproval(ctx context.Context, approvalID workflow.ApprovalID) {
	if f == nil || f.store == nil || f.publisher == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	projection, ok, err := f.pendingApprovalProjection(ctx, approvalID)
	if err != nil {
		slog.Warn("workflow approval attention projection failed", "approval_id", approvalID.String(), "error", err)
		return
	}
	if !ok {
		return
	}
	f.publishPendingApproval(projection)
}

func (f *Finalizer) PublishPendingInterruptedCurrentNode(ctx context.Context, reference workflow.CurrentNodeReference) {
	if f == nil || f.store == nil || f.publisher == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	projection, ok, err := f.pendingInterruptedCurrentNodeProjection(ctx, reference)
	if err != nil {
		slog.Warn("workflow interrupted-current-node attention projection failed", "task_id", reference.TaskID, "node_id", reference.NodeID, "error", err)
		return
	}
	if !ok {
		return
	}
	f.publishPendingInterruptedCurrentNode(projection)
}

func (f *Finalizer) pendingApprovalProjection(ctx context.Context, approvalID workflow.ApprovalID) (workflowstore.ApprovalAttentionProjection, bool, error) {
	projection, ok, err := f.store.PendingApprovalAttentionProjection(ctx, approvalID)
	if err != nil || !ok {
		return workflowstore.ApprovalAttentionProjection{}, ok, err
	}
	if projection.ApprovalID != approvalID {
		return workflowstore.ApprovalAttentionProjection{}, false, fmt.Errorf(
			"workflow approval attention projection identity mismatch: requested %q, got %q",
			approvalID,
			projection.ApprovalID,
		)
	}
	if err := validateApprovalOccurrence(projection); err != nil {
		return workflowstore.ApprovalAttentionProjection{}, false, err
	}
	return projection, true, nil
}

func (f *Finalizer) pendingInterruptedCurrentNodeProjection(ctx context.Context, reference workflow.CurrentNodeReference) (workflowstore.InterruptedCurrentNodeAttentionProjection, bool, error) {
	projection, ok, err := f.store.PendingInterruptedCurrentNodeAttentionProjection(ctx, reference)
	if err != nil || !ok {
		return workflowstore.InterruptedCurrentNodeAttentionProjection{}, ok, err
	}
	if !projection.CurrentNode.Equal(reference) {
		return workflowstore.InterruptedCurrentNodeAttentionProjection{}, false, fmt.Errorf(
			"workflow interrupted-current-node attention projection identity mismatch: requested %+v, got %+v",
			reference,
			projection.CurrentNode,
		)
	}
	if err := validateInterruptedCurrentNodeOccurrence(projection); err != nil {
		return workflowstore.InterruptedCurrentNodeAttentionProjection{}, false, err
	}
	return projection, true, nil
}

func (f *Finalizer) FinalizeTaskResolution(resolution workflowstore.TaskAttentionResolution) {
	if f == nil {
		return
	}
	for _, approval := range resolution.Approvals {
		f.resolveApproval(approval)
	}
	for _, interrupted := range resolution.InterruptedCurrentNodes {
		f.resolveInterruptedCurrentNode(interrupted)
	}
}

func (f *Finalizer) publishPendingApproval(projection workflowstore.ApprovalAttentionProjection) {
	if err := f.publisher.PublishPending(approvalNotification(projection)); err != nil {
		slog.Warn("workflow approval attention publish failed", "approval_id", projection.ApprovalID.String(), "task_id", projection.Source.TaskID, "error", err)
	}
}

func (f *Finalizer) publishPendingInterruptedCurrentNode(projection workflowstore.InterruptedCurrentNodeAttentionProjection) {
	if err := f.publisher.PublishPending(interruptedCurrentNodeNotification(projection)); err != nil {
		slog.Warn("workflow interrupted-current-node attention publish failed", "task_id", projection.CurrentNode.TaskID, "node_id", projection.CurrentNode.NodeID, "error", err)
	}
}

func (f *Finalizer) resolveApproval(projection workflowstore.ApprovalAttentionProjection) {
	if f == nil || f.publisher == nil {
		return
	}
	if err := projection.ApprovalID.Validate(); err != nil {
		slog.Warn("workflow approval resolution has invalid identity", "error", err)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.publisher.PublishResolved(projection.SessionID, approvalNotificationID(projection.ApprovalID), time.Now().UTC()); err != nil {
		slog.Warn("workflow approval attention resolved publish failed", "approval_id", projection.ApprovalID.String(), "error", err)
	}
}

func (f *Finalizer) resolveInterruptedCurrentNode(projection workflowstore.InterruptedCurrentNodeAttentionProjection) {
	if f == nil || f.publisher == nil {
		return
	}
	if err := validateInterruptedCurrentNodeOccurrence(projection); err != nil {
		slog.Warn("workflow interrupted-current-node resolution is invalid", "error", err)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.publisher.PublishResolved(projection.SessionID, interruptedCurrentNodeNotificationID(projection.CurrentNode), time.Now().UTC()); err != nil {
		slog.Warn("workflow interrupted-current-node attention resolved publish failed", "task_id", projection.CurrentNode.TaskID, "node_id", projection.CurrentNode.NodeID, "error", err)
	}
}

func validateApprovalOccurrence(projection workflowstore.ApprovalAttentionProjection) error {
	if err := projection.ApprovalID.Validate(); err != nil {
		return err
	}
	if err := projection.Source.Validate(); err != nil {
		return err
	}
	if projection.WorkflowID.IsZero() {
		return errors.New("workflow approval workflow id is required")
	}
	if projection.OccurredAtUnixMs <= 0 {
		return fmt.Errorf("workflow approval occurrence time is required")
	}
	return nil
}

func validateInterruptedCurrentNodeOccurrence(projection workflowstore.InterruptedCurrentNodeAttentionProjection) error {
	if err := projection.CurrentNode.Validate(); err != nil {
		return err
	}
	if projection.WorkflowID.IsZero() {
		return errors.New("interrupted current node workflow id is required")
	}
	if projection.OccurredAtUnixMs <= 0 {
		return fmt.Errorf("interrupted current node occurrence time is required")
	}
	return nil
}

func approvalNotification(projection workflowstore.ApprovalAttentionProjection) clientui.AttentionNotification {
	return clientui.AttentionNotification{
		ID:         approvalNotificationID(projection.ApprovalID),
		OccurredAt: time.UnixMilli(projection.OccurredAtUnixMs).UTC(),
		Revision:   1,
		WorkflowApproval: &clientui.AttentionNotificationWorkflowApprovalState{
			SourceNodeName: projection.SourceNodeName, TargetNodeNames: projection.TargetNodeNames,
		},
		Target: workflowTaskTarget(projection.ProjectID, projection.WorkflowID, projection.Source, projection.TaskShortID, projection.TaskTitle, projection.SessionID,
			clientui.AttentionNotificationTaskDetailFocus{Kind: clientui.AttentionNotificationFocusApproval, ApprovalID: projection.ApprovalID.String()}),
	}
}

func interruptedCurrentNodeNotification(projection workflowstore.InterruptedCurrentNodeAttentionProjection) clientui.AttentionNotification {
	return clientui.AttentionNotification{
		ID:         interruptedCurrentNodeNotificationID(projection.CurrentNode),
		OccurredAt: time.UnixMilli(projection.OccurredAtUnixMs).UTC(),
		Revision:   1,
		InterruptedCurrentNode: &clientui.AttentionNotificationInterruptedCurrentNodeState{
			Reason:     strings.TrimSpace(projection.InterruptionReason),
			DetailJSON: strings.TrimSpace(projection.InterruptionDetailJSON),
		},
		Target: workflowTaskTarget(projection.ProjectID, projection.WorkflowID, projection.CurrentNode, projection.TaskShortID, projection.TaskTitle, projection.SessionID,
			clientui.AttentionNotificationTaskDetailFocus{Kind: clientui.AttentionNotificationFocusInterruptedCurrentNode}),
	}
}

func workflowTaskTarget(projectID string, workflowID runtimeids.WorkflowID, reference workflow.CurrentNodeReference, shortID, title string, sessionID *string, focus clientui.AttentionNotificationTaskDetailFocus) clientui.AttentionNotificationTarget {
	nodeID := string(reference.NodeID)
	target := clientui.AttentionNotificationTarget{
		Kind:          clientui.AttentionNotificationTargetWorkflowTask,
		ProjectID:     strings.TrimSpace(projectID),
		WorkflowID:    &workflowID,
		TaskID:        reference.TaskID.String(),
		TaskShortID:   strings.TrimSpace(shortID),
		TaskTitle:     strings.TrimSpace(title),
		CurrentNodeID: &nodeID,
		Focus:         &focus,
	}
	if sessionID != nil {
		target.SessionID = *sessionID
	}
	if branchKey, branchScoped := reference.TransitionBranchKey(); branchScoped {
		value := string(branchKey)
		target.CurrentNodeBranchKey = &value
	}
	return target
}

func approvalNotificationID(approvalID workflow.ApprovalID) clientui.AttentionNotificationID {
	return clientui.AttentionNotificationID{Kind: clientui.AttentionNotificationKindWorkflowApproval, UUID: approvalID.String()}
}

func interruptedCurrentNodeNotificationID(reference workflow.CurrentNodeReference) clientui.AttentionNotificationID {
	branchKey, branchScoped := reference.TransitionBranchKey()
	id := reference.TaskID.String() + ":" + string(reference.NodeID)
	if branchScoped {
		id += ":" + string(branchKey)
	}
	return clientui.AttentionNotificationID{Kind: clientui.AttentionNotificationKindInterruptedCurrentNode, UUID: id}
}
