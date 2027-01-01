package runtimeview

import (
	"time"

	"core/server/tools"
	"core/shared/clientui"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

type PendingPromptSource interface {
	ListPendingPrompts(sessionID string) []PendingPromptSnapshot
}

type PendingPromptSnapshot struct {
	Request                     tools.AskQuestionRequest
	CreatedAt                   time.Time
	ScopeID                     runtimeids.ExecutionScopeID
	Batch                       *clientui.QuestionBatch
	QuestionBatchNotificationID *string
}

func (p PendingPromptSnapshot) Observation(identity runtimeids.SessionIdentity) (serverapi.ObservationQuestion, error) {
	req := p.Request
	step, err := runtimeids.StepIDFromProto(req.StepID)
	if err != nil {
		return serverapi.ObservationQuestion{}, err
	}
	if req.Approval {
		var options []clientui.ApprovalOption
		for _, option := range req.ApprovalOptions {
			options = append(options, clientui.ApprovalOption{Decision: clientui.ApprovalDecision(option.Decision)})
		}
		return serverapi.ObservationQuestion{Approval: &clientui.PendingApproval{
			SessionID: identity.ID, ShortID: identity.ShortID, StepID: step, ToolCallID: req.ToolCallID,
			Question: req.Question, Options: options, AccessTargets: req.AccessTargets,
			CreatedAt: p.CreatedAt, Batch: p.Batch,
		}}, nil
	}
	ask := &clientui.PendingAsk{
		SessionID: identity.ID, ShortID: identity.ShortID, StepID: step, ToolCallID: req.ToolCallID,
		Question: req.Question, Suggestions: req.Suggestions, CreatedAt: p.CreatedAt, Batch: p.Batch,
	}
	if req.RecommendedOptionIndex != 0 {
		ask.RecommendedOptionIndex = &req.RecommendedOptionIndex
	}
	return serverapi.ObservationQuestion{Ask: ask}, nil
}
