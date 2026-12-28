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
	"core/shared/clientui"
	"core/shared/protoapi"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"google.golang.org/protobuf/types/known/emptypb"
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

func (r *RuntimeRegistry) SubscribeAttentionNotifications(_ context.Context, req *emptypb.Empty) (apicontract.AttentionNotificationSubscription, error) {
	if r == nil || r.attentionBroker == nil {
		return nil, fmt.Errorf("attention notification stream is unavailable: %w", serverapi.ErrStreamUnavailable)
	}
	sub, err := r.attentionBroker.SubscribeDesktop()
	if err != nil {
		return nil, err
	}
	return &attentionSubscription{native: sub, registry: r}, nil
}

func (r *RuntimeRegistry) SubscribeSessionAttentionNotifications(_ context.Context, req *attentionpb.SubscribeRequest) (serverapi.SessionAttentionNotificationSubscription, error) {
	if r == nil || r.attentionBroker == nil {
		return nil, fmt.Errorf("attention notification stream is unavailable: %w", serverapi.ErrStreamUnavailable)
	}
	sub, err := r.attentionBroker.SubscribeSession(req.SessionId)
	if err != nil {
		return nil, err
	}
	return &sessionAttentionSubscription{native: sub, registry: r}, nil
}

func (r *RuntimeRegistry) attentionSessionShortID(ctx context.Context, raw string) (*int64, error) {
	id := runtimeids.SessionIDFromProto(raw)
	identity, err := r.metadata.SessionIdentity(ctx, id)
	if err != nil {
		return nil, err
	}
	return protoapi.SessionShortIDToProto(identity.ShortID), nil
}

func (r *RuntimeRegistry) publishAttentionPending(entry *authorityRuntimeEntry, sessionID string, snapshot runtimeview.PendingPromptSnapshot, firstBatchQuestion bool) {
	if r == nil || r.attentionBroker == nil {
		return
	}
	req := snapshot.Request
	notification, err := r.attentionNotificationFromPrompt(sessionID, snapshot)
	if err != nil {
		logAttentionNotificationOperationFailure("resolve prompt navigation", sessionID, string(req.ToolCallID), err)
		return
	}
	destination := attentionnotify.SessionAndDesktop
	if snapshot.QuestionBatchNotificationID != nil {
		destination = attentionnotify.SessionOnly
	}
	if err := r.attentionBroker.PublishPendingTo(notification, destination); err != nil {
		logAttentionNotificationOperationFailure("publish pending prompt", sessionID, string(req.ToolCallID), err)
	}
	if firstBatchQuestion {
		batch := entry.batch
		notification.ID = batch.attentionID()
		question := *notification.Question
		question.DisplayCount = len(batch.toolCallIDs)
		notification.Question = &question
		if err := r.attentionBroker.PublishPendingTo(notification, attentionnotify.DesktopOnly); err != nil {
			logAttentionNotificationOperationFailure("publish Session Question batch", sessionID, string(req.ToolCallID), err)
		} else {
			batch.attentionPublished = true
		}
	}
}

// Publication of batch attention uses the same candidates as the pending
// Question projection. The caller holds entry.publicationMu.
func (r *RuntimeRegistry) publishPromptAttention(entry *authorityRuntimeEntry, snapshot runtimeview.PendingPromptSnapshot, firstBatchQuestion bool) {
	sessionID := entry.ref.SessionID().String()
	req := snapshot.Request
	if !isTaskQuestionBatch(req) {
		r.publishAttentionPending(entry, sessionID, snapshot, firstBatchQuestion)
		return
	}
	batch := entry.batch
	if r.attentionBroker == nil || batch.attentionPublished {
		return
	}
	notification := clientui.AttentionNotification{
		ID:         batch.attentionID(),
		OccurredAt: snapshot.CreatedAt,
		Revision:   1,
		Question: &clientui.AttentionNotificationQuestionState{
			Preview:      strings.TrimSpace(req.Question),
			DisplayCount: 1 + len(batch.unmaterialized),
		},
		Target: *req.AttentionTarget,
	}
	if err := r.attentionBroker.PublishPending(notification); err != nil {
		logAttentionNotificationOperationFailure("publish task question batch", sessionID, string(req.ToolCallID), err)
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
	id := batch.attentionID()
	destination := attentionnotify.SessionAndDesktop
	if batch.notificationID != nil {
		destination = attentionnotify.DesktopOnly
	}
	if err := r.attentionBroker.PublishResolvedTo(&sessionID, id, time.Now().UTC(), destination); err != nil {
		logAttentionNotificationOperationFailure("resolve Question batch", sessionID, id.UUID, err)
	}
}

func (b *pendingQuestionBatch) attentionID() clientui.AttentionNotificationID {
	if b.notificationID != nil {
		return clientui.AttentionNotificationID{Kind: clientui.AttentionNotificationKindSessionQuestionBatch, UUID: *b.notificationID}
	}
	return clientui.AttentionNotificationID{Kind: clientui.AttentionNotificationKindQuestion, UUID: b.stepID}
}

func isTaskQuestionBatch(req askquestion.AskQuestionRequest) bool {
	return req.QuestionBatch != nil && req.AttentionTarget != nil && req.AttentionTarget.Kind == clientui.AttentionNotificationTargetWorkflowTask
}

func (r *RuntimeRegistry) publishAttentionResolved(sessionID string, snapshot runtimeview.PendingPromptSnapshot) {
	if r == nil || r.attentionBroker == nil {
		return
	}
	req := snapshot.Request
	if isTaskQuestionBatch(req) {
		return
	}
	if req.IsTaskScopedApprovalQuestion() {
		return
	}
	id := clientui.AttentionNotificationID{
		Kind: promptNotificationKind(req),
		UUID: strings.TrimSpace(string(req.ToolCallID)),
	}
	destination := attentionnotify.SessionAndDesktop
	if snapshot.QuestionBatchNotificationID != nil {
		destination = attentionnotify.SessionOnly
	}
	if err := r.attentionBroker.PublishResolvedTo(&sessionID, id, time.Now().UTC(), destination); err != nil {
		logAttentionNotificationOperationFailure("publish resolved prompt", sessionID, string(req.ToolCallID), err)
	}
}

func (r *RuntimeRegistry) MarkTaskApprovalQuestionCleared(target clientui.AttentionNotificationTarget, askID string) {
	if r == nil || r.attentionBroker == nil {
		return
	}
	id := clientui.AttentionNotificationID{
		Kind: clientui.AttentionNotificationKindQuestion,
		UUID: strings.TrimSpace(askID),
	}
	if err := r.attentionBroker.PublishResolved(&target.SessionID, id, time.Now().UTC()); err != nil {
		logAttentionNotificationOperationFailure("publish task approval question resolved", target.SessionID, askID, err)
	}
}

func logAttentionNotificationOperationFailure(operation string, sessionID string, askID string, err error) {
	if err == nil {
		return
	}
	slog.Warn("attention notification operation failed", "operation", operation, "session_id", sessionID, "ask_id", askID, "error", err)
}

func (r *RuntimeRegistry) attentionNotificationFromPrompt(sessionID string, snapshot runtimeview.PendingPromptSnapshot) (clientui.AttentionNotification, error) {
	target := clientui.AttentionNotificationTarget{
		Kind:      clientui.AttentionNotificationTargetSessionPrompt,
		SessionID: sessionID,
	}
	if snapshot.Request.IsTaskScopedApprovalQuestion() && snapshot.Request.AttentionTarget != nil {
		target = *snapshot.Request.AttentionTarget
	} else {
		binding, err := r.attentionNavigation(context.Background(), sessionID)
		if err != nil {
			return clientui.AttentionNotification{}, err
		}
		target.ProjectID = binding.ProjectId
	}
	notification := clientui.AttentionNotification{
		ID: clientui.AttentionNotificationID{
			Kind: promptNotificationKind(snapshot.Request),
			UUID: strings.TrimSpace(string(snapshot.Request.ToolCallID)),
		},
		OccurredAt: snapshot.CreatedAt,
		Revision:   1,
		Target:     target,
	}
	if notification.ID.Kind == clientui.AttentionNotificationKindApproval {
		notification.Approval = &clientui.AttentionNotificationApprovalState{
			AccessTargets: append([]clientui.FileAccessTarget(nil), snapshot.Request.AccessTargets...),
		}
		if message := strings.TrimSpace(snapshot.Request.Question); message != "" {
			notification.Approval.Message = &message
		}
	} else {
		notification.Question = &clientui.AttentionNotificationQuestionState{
			Preview:      strings.TrimSpace(snapshot.Request.Question),
			DisplayCount: 1,
		}
		if snapshot.Request.IsTaskScopedApprovalQuestion() && len(snapshot.Request.AccessTargets) > 0 {
			notification.Question.AccessFileCount = new(len(snapshot.Request.AccessTargets))
		}
	}
	return notification, nil
}

func promptNotificationKind(req askquestion.AskQuestionRequest) clientui.AttentionNotificationKind {
	if req.Approval && !req.IsTaskScopedApprovalQuestion() {
		return clientui.AttentionNotificationKindApproval
	}
	return clientui.AttentionNotificationKindQuestion
}
