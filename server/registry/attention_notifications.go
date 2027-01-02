package registry

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"core/server/agentruntime"
	"core/server/attentionnotify"
	"core/server/runtimeview"
	askquestion "core/server/tools"
	"core/shared/apicontract"
	"core/shared/protoapi"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/textutil"

	"google.golang.org/protobuf/types/known/timestamppb"
)

func (r *RuntimeRegistry) publishTurnEndAttention(entry *authorityRuntimeEntry, result *runtime.LiveRunResult) error {
	if r.attentionBroker == nil || !entry.engine.TurnEndAttentionEligible(result) {
		return nil
	}
	id := entry.ref.SessionID()
	binding, err := r.attentionNavigation(context.Background(), id.String())
	if err != nil {
		return fmt.Errorf("resolve turn-end Session navigation: %w", err)
	}
	identity := entry.engine.SessionIdentity()
	content := ""
	if result.AssistantMessage.Content != nil {
		content = *result.AssistantMessage.Content
	}
	return r.attentionBroker.PublishSessionTurnEnd(&attentionpb.SessionTurnEnd{
		ProjectId: binding.ProjectId, SessionId: id.String(),
		ShortId: protoapi.SessionShortIDToProto(identity.ShortID), SessionName: entry.engine.SessionName(),
		AssistantContent: content, CompletedAt: timestamppb.New(result.FinishedAt),
	})
}

func (r *RuntimeRegistry) WithAttentionNotifications(broker *attentionnotify.Broker, navigation func(context.Context, string) (*sessionlaunchpb.SessionNavigationBinding, error)) *RuntimeRegistry {
	if r == nil {
		return r
	}
	r.attentionBroker = broker
	r.attentionNavigation = navigation
	return r
}

func (r *RuntimeRegistry) WithInboxTaskCount(count func(context.Context) (uint32, error)) *RuntimeRegistry {
	r.inboxTaskCount = count
	return r
}

func (r *RuntimeRegistry) SubscribeAttentionNotifications(_ context.Context, req *taskpb.AttentionNotificationSubscribeRequest) (apicontract.AttentionNotificationSubscription, error) {
	if r == nil || r.attentionBroker == nil {
		return nil, fmt.Errorf("attention notification stream is unavailable: %w", serverapi.ErrStreamUnavailable)
	}
	if req.GetIncludeInboxTaskCount() && r.inboxTaskCount == nil {
		return nil, fmt.Errorf("Inbox count is unavailable: %w", serverapi.ErrStreamUnavailable)
	}
	// Register first. A change during the initial read must still wake the
	// subscriber, without replaying alerts from before registration.
	if !req.GetIncludeInboxTaskCount() {
		return r.attentionBroker.Subscribe()
	}
	sub, err := r.attentionBroker.SubscribeWithInbox()
	if err != nil {
		return nil, err
	}
	return &inboxSubscription{Subscription: sub, registry: r, refresh: true}, nil
}

func (r *RuntimeRegistry) publishAttentionPending(identity runtimeids.SessionIdentity, snapshot runtimeview.PendingPromptSnapshot) *taskpb.AttentionNotification {
	sessionID := identity.ID.String()
	req := snapshot.Request
	notification, err := r.attentionNotificationFromPrompt(identity, snapshot)
	if err != nil {
		logAttentionNotificationOperationFailure("project pending prompt", sessionID, string(req.ToolCallID), err)
		return nil
	}
	if err := r.attentionBroker.PublishPending(notification); err != nil {
		logAttentionNotificationOperationFailure("publish pending prompt", sessionID, string(req.ToolCallID), err)
	}
	return notification
}

// Publication of batch attention uses the same candidates as the pending
// Question projection. The caller holds entry.publicationMu.
func (r *RuntimeRegistry) publishPromptAttention(entry *authorityRuntimeEntry, snapshot runtimeview.PendingPromptSnapshot, firstBatchQuestion bool) {
	if r.attentionBroker == nil {
		return
	}
	identity := entry.engine.SessionIdentity()
	sessionID := identity.ID.String()
	req := snapshot.Request
	batch := entry.batch
	var target *taskpb.AttentionNotificationTarget
	var count int
	if isTaskQuestionBatch(req) {
		if batch.attentionPublished {
			r.attentionBroker.InvalidateInbox()
			return
		}
		target = attentionnotify.WorkflowTaskTarget(*req.AttentionTarget, identity.ShortID)
		count = 1 + len(batch.unmaterialized)
	} else {
		member := r.publishAttentionPending(identity, snapshot)
		if !firstBatchQuestion || member == nil {
			return
		}
		target = member.Target
		count = batch.roster.Len()
	}
	displayCount, err := protoapi.Int32(count, "display count")
	if err != nil {
		logAttentionNotificationOperationFailure("project question batch", sessionID, string(req.ToolCallID), err)
		return
	}
	notification := &taskpb.AttentionNotification{
		Id:         batch.attentionID(),
		OccurredAt: timestamppb.New(snapshot.CreatedAt),
		Revision:   1,
		State: &taskpb.AttentionNotification_Question{Question: &attentionpb.QuestionState{
			Preview:      strings.TrimSpace(req.Question),
			DisplayCount: displayCount,
		}},
		Target: target,
	}
	if err := r.attentionBroker.PublishPending(notification); err != nil {
		logAttentionNotificationOperationFailure("publish question batch", sessionID, string(req.ToolCallID), err)
		return
	}
	batch.attentionPublished = true
}

func (r *RuntimeRegistry) finishQuestionBatchIfIdle(entry *authorityRuntimeEntry) {
	batch := entry.batch
	if batch == nil || len(batch.unmaterialized) != 0 {
		return
	}
	stepHasPendingPrompts := false
	for _, prompt := range entry.prompts() {
		if prompt.Request.StepID != batch.stepID {
			continue
		}
		if prompt.Request.QuestionBatch != nil {
			return
		}
		stepHasPendingPrompts = true
	}
	r.resolveQuestionBatchAttention(entry)
	if !stepHasPendingPrompts {
		entry.batch = nil
	}
}

func (r *RuntimeRegistry) resolveQuestionBatchAttention(entry *authorityRuntimeEntry) {
	batch := entry.batch
	if batch == nil || !batch.attentionPublished {
		return
	}
	batch.attentionPublished = false
	sessionID := entry.ref.SessionID().String()
	var promptSession *string
	if batch.notificationID == nil {
		promptSession = &sessionID
	}
	if err := r.attentionBroker.PublishResolved(promptSession, batch.attentionID(), time.Now().UTC()); err != nil {
		logAttentionNotificationOperationFailure("resolve question batch", sessionID, batch.stepID, err)
	}
}

func (b *pendingQuestionBatch) attentionID() *taskpb.AttentionNotificationID {
	if b.notificationID != nil {
		return &taskpb.AttentionNotificationID{
			Kind:  taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_SESSION_QUESTION_BATCH,
			Value: &taskpb.AttentionNotificationID_BatchUuid{BatchUuid: *b.notificationID},
		}
	}
	return &taskpb.AttentionNotificationID{Kind: taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION, Value: &taskpb.AttentionNotificationID_Uuid{Uuid: b.stepID}}
}

func isTaskQuestionBatch(req askquestion.AskQuestionRequest) bool {
	return req.QuestionBatch != nil && req.AttentionTarget != nil
}

func (r *RuntimeRegistry) publishAttentionResolved(sessionID string, snapshot runtimeview.PendingPromptSnapshot) {
	if r == nil || r.attentionBroker == nil {
		return
	}
	req := snapshot.Request
	if isTaskQuestionBatch(req) {
		r.attentionBroker.InvalidateInbox()
		return
	}
	id := promptNotificationID(snapshot)
	if err := r.attentionBroker.PublishResolved(&sessionID, id, time.Now().UTC()); err != nil {
		logAttentionNotificationOperationFailure("publish resolved prompt", sessionID, string(req.ToolCallID), err)
	}
}

func logAttentionNotificationOperationFailure(operation string, sessionID string, askID string, err error) {
	if err == nil {
		return
	}
	slog.Warn("attention notification operation failed", "operation", operation, "session_id", sessionID, "ask_id", askID, "error", err)
}

func (r *RuntimeRegistry) attentionNotificationFromPrompt(identity runtimeids.SessionIdentity, snapshot runtimeview.PendingPromptSnapshot) (*taskpb.AttentionNotification, error) {
	req := snapshot.Request
	taskApproval := req.IsTaskScopedApprovalQuestion()
	var target *taskpb.AttentionNotificationTarget
	if taskApproval {
		target = attentionnotify.WorkflowTaskTarget(*req.AttentionTarget, identity.ShortID)
	} else {
		sessionID := identity.ID.String()
		binding, err := r.attentionNavigation(context.Background(), sessionID)
		if err != nil {
			return nil, err
		}
		target = &taskpb.AttentionNotificationTarget{
			Target: &taskpb.AttentionNotificationTarget_SessionPrompt{SessionPrompt: &taskpb.SessionPromptAttentionTarget{
				ProjectId: binding.ProjectId, SessionId: sessionID, ShortId: protoapi.SessionShortIDToProto(identity.ShortID),
			}},
		}
	}
	notification := &taskpb.AttentionNotification{
		Id:         promptNotificationID(snapshot),
		OccurredAt: timestamppb.New(snapshot.CreatedAt),
		Revision:   1,
		Target:     target,
	}
	if req.IsInternalApproval() {
		notification.State = &taskpb.AttentionNotification_Approval{Approval: &attentionpb.ApprovalState{
			AccessTargets: protoapi.FileAccessTargetsToProto(req.AccessTargets),
			Message:       textutil.OptionalExactString(strings.TrimSpace(req.Question)),
		}}
	} else {
		question := &attentionpb.QuestionState{
			Preview:      strings.TrimSpace(req.Question),
			DisplayCount: 1,
		}
		if taskApproval && len(req.AccessTargets) > 0 {
			count, err := protoapi.Int32(len(req.AccessTargets), "access file count")
			if err != nil {
				return nil, err
			}
			question.AccessFileCount = &count
		}
		notification.State = &taskpb.AttentionNotification_Question{Question: question}
	}
	return notification, nil
}

func promptNotificationID(snapshot runtimeview.PendingPromptSnapshot) *taskpb.AttentionNotificationID {
	req := snapshot.Request
	kind := taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION
	if req.IsInternalApproval() {
		kind = taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_APPROVAL
	}
	return &taskpb.AttentionNotificationID{
		Kind:                        kind,
		Value:                       &taskpb.AttentionNotificationID_Uuid{Uuid: strings.TrimSpace(string(req.ToolCallID))},
		QuestionBatchNotificationId: snapshot.QuestionBatchNotificationID,
	}
}
