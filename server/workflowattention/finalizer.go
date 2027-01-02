package workflowattention

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"core/server/attentionnotify"
	"core/server/workflow"
	"core/server/workflowstore"
	"core/server/workflowview"
	"core/shared/clientui"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type PendingProjections interface {
	PendingApprovalAttentionProjection(context.Context, workflow.ApprovalID) (workflowstore.ApprovalAttentionProjection, bool, error)
	PendingInterruptedCurrentNodeAttentionProjection(context.Context, workflow.CurrentNodeReference) (workflowstore.InterruptedCurrentNodeAttentionProjection, bool, error)
}

type Publisher interface {
	PublishPending(*taskpb.AttentionNotification) error
	PublishResolved(*string, *taskpb.AttentionNotificationID, time.Time) error
}

type Finalizer struct {
	mu              sync.Mutex
	store           PendingProjections
	publisher       Publisher
	sessionIdentity func(context.Context, runtimeids.SessionID) (runtimeids.SessionIdentity, error)
}

func NewFinalizer(store PendingProjections, publisher Publisher, sessionIdentity func(context.Context, runtimeids.SessionID) (runtimeids.SessionIdentity, error)) *Finalizer {
	return &Finalizer{store: store, publisher: publisher, sessionIdentity: sessionIdentity}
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
	shortID, err := f.sessionShortID(ctx, projection.SessionID)
	if err == nil {
		err = f.publisher.PublishPending(approvalNotification(projection, shortID))
	}
	if err != nil {
		slog.Warn("workflow approval attention publish failed", "approval_id", projection.ApprovalID.String(), "task_id", projection.Source.TaskID, "error", err)
	}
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
	if err := f.publishPendingInterruptedCurrentNode(ctx, projection); err != nil {
		slog.Warn("workflow interrupted-current-node attention publish failed", "task_id", reference.TaskID, "node_id", reference.NodeID, "error", err)
	}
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

func (f *Finalizer) sessionShortID(ctx context.Context, sessionID *string) (*runtimeids.SessionShortID, error) {
	if sessionID == nil {
		return nil, nil
	}
	identity, err := f.sessionIdentity(ctx, runtimeids.SessionIDFromProto(*sessionID))
	if err != nil {
		return nil, fmt.Errorf("project Session identity for attention: %w", err)
	}
	return identity.ShortID, nil
}

func (f *Finalizer) publishPendingInterruptedCurrentNode(ctx context.Context, projection workflowstore.InterruptedCurrentNodeAttentionProjection) error {
	shortID, err := f.sessionShortID(ctx, projection.SessionID)
	if err != nil {
		return err
	}
	notification, err := interruptedCurrentNodeNotification(projection, shortID)
	if err != nil {
		return err
	}
	return f.publisher.PublishPending(notification)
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
	if err := f.publisher.PublishResolved(nil, approvalNotificationID(projection.ApprovalID), time.Now().UTC()); err != nil {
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
	if err := f.publisher.PublishResolved(nil, interruptedCurrentNodeNotificationID(projection.CurrentNode), time.Now().UTC()); err != nil {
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

func approvalNotification(projection workflowstore.ApprovalAttentionProjection, shortID *runtimeids.SessionShortID) *taskpb.AttentionNotification {
	target := workflowTaskTarget(projection.ProjectID, projection.WorkflowID, projection.Source, projection.TaskShortID, projection.TaskTitle, projection.SessionID,
		clientui.AttentionNotificationTaskDetailFocus{Kind: clientui.AttentionNotificationFocusApproval, ApprovalID: projection.ApprovalID.String()})
	return &taskpb.AttentionNotification{
		Id:         approvalNotificationID(projection.ApprovalID),
		OccurredAt: timestamppb.New(time.UnixMilli(projection.OccurredAtUnixMs)),
		Revision:   1,
		State: &taskpb.AttentionNotification_WorkflowApproval{WorkflowApproval: &taskpb.WorkflowApprovalState{
			SourceNodeName: projection.SourceNodeName, TargetNodeNames: projection.TargetNodeNames,
		}},
		Target: attentionnotify.WorkflowTaskTarget(target, shortID),
	}
}

func interruptedCurrentNodeNotification(projection workflowstore.InterruptedCurrentNodeAttentionProjection, shortID *runtimeids.SessionShortID) (*taskpb.AttentionNotification, error) {
	state := &taskpb.InterruptedCurrentNodeState{Reason: textutil.OptionalExactString(strings.TrimSpace(projection.InterruptionReason))}
	if raw := strings.TrimSpace(projection.InterruptionDetailJSON); raw != "" {
		detail, err := workflowview.InterruptionDetails(raw)
		if err != nil {
			return nil, fmt.Errorf("project interrupted Current Node details: %w", err)
		}
		state.Details = detail
	}
	target := workflowTaskTarget(projection.ProjectID, projection.WorkflowID, projection.CurrentNode, projection.TaskShortID, projection.TaskTitle, projection.SessionID,
		clientui.AttentionNotificationTaskDetailFocus{Kind: clientui.AttentionNotificationFocusInterruptedCurrentNode})
	return &taskpb.AttentionNotification{
		Id:         interruptedCurrentNodeNotificationID(projection.CurrentNode),
		OccurredAt: timestamppb.New(time.UnixMilli(projection.OccurredAtUnixMs)),
		Revision:   1,
		State:      &taskpb.AttentionNotification_InterruptedCurrentNode{InterruptedCurrentNode: state},
		Target:     attentionnotify.WorkflowTaskTarget(target, shortID),
	}, nil
}

func workflowTaskTarget(projectID string, workflowID runtimeids.WorkflowID, reference workflow.CurrentNodeReference, shortID, title string, sessionID *string, focus clientui.AttentionNotificationTaskDetailFocus) clientui.AttentionNotificationTarget {
	nodeID := string(reference.NodeID)
	target := clientui.AttentionNotificationTarget{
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

func approvalNotificationID(approvalID workflow.ApprovalID) *taskpb.AttentionNotificationID {
	return &taskpb.AttentionNotificationID{Kind: taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_WORKFLOW_APPROVAL, Value: &taskpb.AttentionNotificationID_Uuid{Uuid: approvalID.String()}}
}

func interruptedCurrentNodeNotificationID(reference workflow.CurrentNodeReference) *taskpb.AttentionNotificationID {
	branchKey, branchScoped := reference.TransitionBranchKey()
	id := reference.TaskID.String() + ":" + string(reference.NodeID)
	if branchScoped {
		id += ":" + string(branchKey)
	}
	return &taskpb.AttentionNotificationID{Kind: taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_INTERRUPTED_CURRENT_NODE, Value: &taskpb.AttentionNotificationID_Uuid{Uuid: id}}
}
