package workflowattention

import (
	"context"
	"core/internal/testharness/idfixture"

	"slices"
	"testing"
	"time"

	"core/server/attentionnotify"
	"core/server/workflow"
	"core/server/workflowstore"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"google.golang.org/protobuf/proto"
)

func TestFinalizerPublishesCurrentNodeApprovalNotification(t *testing.T) {
	approvalID, err := workflow.ParseApprovalID("11111111-1111-4111-8111-111111111111")
	if err != nil {
		t.Fatalf("ParseApprovalID: %v", err)
	}
	source, err := workflow.NewCurrentNodeReference(idfixture.TaskID("task-1"), "node-1", nil)
	if err != nil {
		t.Fatalf("NewCurrentNodeReference: %v", err)
	}
	projection := workflowstore.ApprovalAttentionProjection{
		ApprovalID:       approvalID,
		Source:           source,
		ProjectID:        "project-1",
		WorkflowID:       runtimeids.NewWorkflowID(),
		SourceNodeName:   "Plan",
		TargetNodeNames:  []string{"Write code", "Add tests"},
		SessionID:        new(runtimeids.NewSessionID().String()),
		OccurredAtUnixMs: 1,
	}
	broker := attentionnotify.NewBroker()
	subscription, err := broker.Subscribe()
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	finalizer := NewFinalizer(notificationProjectionProvider{approval: projection}, broker, notificationSessionIdentity)

	finalizer.PublishPendingApproval(context.Background(), approvalID)

	nextContext, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	pendingEvent, err := subscription.Next(nextContext)
	if err != nil {
		t.Fatalf("Next pending approval: %v", err)
	}
	got := pendingEvent.GetPending()
	if got.GetId().GetKind() != taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_WORKFLOW_APPROVAL || got.GetWorkflowApproval() == nil {
		t.Fatalf("pending notification = %+v, want workflow approval", got)
	}
	if state := got.GetWorkflowApproval(); state.SourceNodeName != projection.SourceNodeName ||
		!slices.Equal(state.TargetNodeNames, projection.TargetNodeNames) {
		t.Fatalf("pending workflow approval Node names = %+v", state)
	}
	target := got.GetTarget().GetWorkflowTask()
	if got.GetId().GetUuid() != approvalID.String() || target.GetTaskId() != source.TaskID.String() {
		t.Fatalf("approval notification = %+v, want current-node task and approval identity", got)
	}
	if target.GetCurrentNodeId() != string(source.NodeID) ||
		target.GetFocus().GetApproval().GetApprovalId() != approvalID.String() ||
		target.GetSessionId() != *projection.SessionID || target.GetSessionShortId() != 42 {
		t.Fatalf("approval notification target = %+v, want approval focus on current node", target)
	}

	finalizer.FinalizeTaskResolution(workflowstore.TaskAttentionResolution{Approvals: []workflowstore.ApprovalAttentionProjection{projection}})

	resolvedEvent, err := subscription.Next(nextContext)
	if err != nil {
		t.Fatalf("Next resolved approval: %v", err)
	}
	if resolved := resolvedEvent.GetResolved(); !proto.Equal(resolved.GetId(), got.GetId()) || resolved.SessionId != nil {
		t.Fatalf("resolved event = %+v, want resolved workflow approval", resolvedEvent)
	}
}

func TestFinalizerOrdersPendingBeforeConcurrentResolution(t *testing.T) {
	approvalID, err := workflow.ParseApprovalID("22222222-2222-4222-8222-222222222222")
	if err != nil {
		t.Fatalf("ParseApprovalID: %v", err)
	}
	source, err := workflow.NewCurrentNodeReference(idfixture.TaskID("task-1"), "node-1", nil)
	if err != nil {
		t.Fatalf("NewCurrentNodeReference: %v", err)
	}
	projection := workflowstore.ApprovalAttentionProjection{
		ApprovalID:       approvalID,
		Source:           source,
		ProjectID:        "project-1",
		WorkflowID:       runtimeids.NewWorkflowID(),
		OccurredAtUnixMs: 1,
	}
	publisher := &blockingPendingPublisher{
		pendingEntered:  make(chan struct{}),
		releasePending:  make(chan struct{}),
		resolvedEntered: make(chan struct{}),
		events:          make(chan *taskpb.AttentionNotificationEvent, 2),
	}
	finalizer := NewFinalizer(notificationProjectionProvider{approval: projection}, publisher, notificationSessionIdentity)
	pendingDone := make(chan struct{})
	go func() {
		finalizer.PublishPendingApproval(context.Background(), approvalID)
		close(pendingDone)
	}()
	<-publisher.pendingEntered

	resolvedDone := make(chan struct{})
	go func() {
		finalizer.FinalizeTaskResolution(workflowstore.TaskAttentionResolution{Approvals: []workflowstore.ApprovalAttentionProjection{projection}})
		close(resolvedDone)
	}()
	select {
	case <-publisher.resolvedEntered:
		t.Fatal("resolved notification overtook an in-flight pending notification")
	case <-time.After(25 * time.Millisecond):
	}
	close(publisher.releasePending)
	<-pendingDone
	<-resolvedDone

	if first, second := <-publisher.events, <-publisher.events; first.GetPending() == nil || second.GetResolved() == nil {
		t.Fatalf("notification order = %v, %v; want pending then resolved", first, second)
	}
}

func TestFinalizerPublishesAndResolvesInterruptedCurrentNode(t *testing.T) {
	branch := workflow.TransitionBranchKey("branch-a")
	currentNode, err := workflow.NewCurrentNodeReference(idfixture.TaskID("task-1"), "node-1", &branch)
	if err != nil {
		t.Fatalf("NewCurrentNodeReference: %v", err)
	}
	projection := workflowstore.InterruptedCurrentNodeAttentionProjection{
		CurrentNode:            currentNode,
		ProjectID:              "project-1",
		WorkflowID:             runtimeids.NewWorkflowID(),
		TaskShortID:            "WOR-1",
		TaskTitle:              "Interrupted task",
		SessionID:              new(runtimeids.NewSessionID().String()),
		InterruptionReason:     "server_restart",
		InterruptionDetailJSON: `{"fields":{"error":"process stopped"}}`,
		OccurredAtUnixMs:       1,
	}
	publisher := &notificationPublisher{}
	finalizer := NewFinalizer(notificationProjectionProvider{interrupted: projection}, publisher, notificationSessionIdentity)

	finalizer.PublishPendingInterruptedCurrentNode(context.Background(), currentNode)

	if len(publisher.pending) != 1 {
		t.Fatalf("pending notification count = %d, want 1", len(publisher.pending))
	}
	pending := publisher.pending[0]
	target := pending.GetTarget().GetWorkflowTask()
	if pending.GetId().GetKind() != taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_INTERRUPTED_CURRENT_NODE ||
		pending.GetId().GetUuid() != currentNode.TaskID.String()+":node-1:branch-a" ||
		pending.GetInterruptedCurrentNode().GetReason() != projection.InterruptionReason ||
		len(pending.GetInterruptedCurrentNode().GetDetails().GetFields()) != 1 ||
		target.GetTaskId() != currentNode.TaskID.String() ||
		target.GetCurrentNodeId() != string(currentNode.NodeID) ||
		target.GetCurrentNodeBranchKey() != string(branch) ||
		target.GetFocus().GetInterruptedCurrentNode() == nil ||
		target.GetSessionId() != *projection.SessionID || target.GetSessionShortId() != 42 {
		t.Fatalf("interrupted notification = %+v, want Current Node focus and identity", pending)
	}

	finalizer.FinalizeTaskResolution(workflowstore.TaskAttentionResolution{InterruptedCurrentNodes: []workflowstore.InterruptedCurrentNodeAttentionProjection{projection}})

	if len(publisher.pending) != 1 {
		t.Fatalf("pending notifications = %d, want one", len(publisher.pending))
	}
	if len(publisher.resolved) != 1 {
		t.Fatalf("resolved notifications = %+v, want one", publisher.resolved)
	}
	resolved := publisher.resolved[0]
	if !proto.Equal(resolved.id, pending.GetId()) || resolved.sessionID != nil || resolved.occurredAt.IsZero() {
		t.Fatalf("resolved notification = %+v, want interrupted Current Node identity", resolved)
	}
}

func notificationSessionIdentity(_ context.Context, id runtimeids.SessionID) (runtimeids.SessionIdentity, error) {
	return runtimeids.SessionIdentity{ID: id, ShortID: new(runtimeids.SessionShortIDFromProto(42))}, nil
}

type notificationProjectionProvider struct {
	approval    workflowstore.ApprovalAttentionProjection
	interrupted workflowstore.InterruptedCurrentNodeAttentionProjection
}

func (p notificationProjectionProvider) PendingApprovalAttentionProjection(context.Context, workflow.ApprovalID) (workflowstore.ApprovalAttentionProjection, bool, error) {
	return p.approval, p.approval.ApprovalID != "", nil
}

func (p notificationProjectionProvider) PendingInterruptedCurrentNodeAttentionProjection(context.Context, workflow.CurrentNodeReference) (workflowstore.InterruptedCurrentNodeAttentionProjection, bool, error) {
	return p.interrupted, !p.interrupted.CurrentNode.TaskID.IsZero(), nil
}

type notificationPublisher struct {
	pending  []*taskpb.AttentionNotification
	resolved []resolvedNotification
}

type resolvedNotification struct {
	id         *taskpb.AttentionNotificationID
	sessionID  *string
	occurredAt time.Time
}

func (p *notificationPublisher) PublishPending(notification *taskpb.AttentionNotification) error {
	p.pending = append(p.pending, notification)
	return nil
}

func (p *notificationPublisher) PublishResolved(sessionID *string, id *taskpb.AttentionNotificationID, occurredAt time.Time) error {
	p.resolved = append(p.resolved, resolvedNotification{id: id, sessionID: sessionID, occurredAt: occurredAt})
	return nil
}

type blockingPendingPublisher struct {
	pendingEntered  chan struct{}
	releasePending  chan struct{}
	resolvedEntered chan struct{}
	events          chan *taskpb.AttentionNotificationEvent
}

func (p *blockingPendingPublisher) PublishPending(notification *taskpb.AttentionNotification) error {
	close(p.pendingEntered)
	<-p.releasePending
	p.events <- &taskpb.AttentionNotificationEvent{Payload: &taskpb.AttentionNotificationEvent_Pending{Pending: notification}}
	return nil
}

func (p *blockingPendingPublisher) PublishResolved(_ *string, id *taskpb.AttentionNotificationID, _ time.Time) error {
	close(p.resolvedEntered)
	p.events <- &taskpb.AttentionNotificationEvent{Payload: &taskpb.AttentionNotificationEvent_Resolved{Resolved: &taskpb.ResolvedAttentionNotification{Id: id}}}
	return nil
}
