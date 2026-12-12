package promptcontrol

import (
	"context"
	"errors"

	"core/server/metadata"
	"core/server/runtimeview"
	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	"core/shared/runtimeids"
)

type ViewService struct {
	prompts  runtimeview.PendingPromptSource
	metadata *metadata.Store
}

func NewViewService(prompts runtimeview.PendingPromptSource, store *metadata.Store) *ViewService {
	return &ViewService{prompts: prompts, metadata: store}
}

func (s *ViewService) pending(ctx context.Context, req *promptpb.ListPendingRequest) ([]runtimeview.PendingPromptSnapshot, runtimeids.SessionIdentity, error) {
	if s == nil || s.prompts == nil {
		return nil, runtimeids.SessionIdentity{}, errors.New("pending prompt source is required")
	}
	id, err := promptTarget(ctx, s.metadata, req.SessionId, req.CallerSessionId)
	if err != nil {
		return nil, runtimeids.SessionIdentity{}, err
	}
	items := s.prompts.ListPendingPrompts(id.String())
	identity, err := s.metadata.SessionIdentity(ctx, id)
	return items, identity, err
}

func (s *ViewService) ListPendingAsksBySession(ctx context.Context, req *promptpb.ListPendingRequest) (*promptpb.ListQuestionsSuccess, error) {
	items, identity, err := s.pending(ctx, req)
	if err != nil {
		return nil, err
	}
	result := &promptpb.ListQuestionsSuccess{}
	for _, item := range items {
		if item.Request.Approval {
			continue
		}
		prompt, err := item.Observation(identity)
		if err != nil {
			return nil, err
		}
		question, err := protoapi.QuestionFromPendingAsk(*prompt.Ask)
		if err != nil {
			return nil, err
		}
		result.Questions = append(result.Questions, question)
	}
	return result, nil
}

func (s *ViewService) ListPendingApprovalsBySession(ctx context.Context, req *promptpb.ListPendingRequest) (*promptpb.ListApprovalsSuccess, error) {
	items, identity, err := s.pending(ctx, req)
	if err != nil {
		return nil, err
	}
	result := &promptpb.ListApprovalsSuccess{}
	for _, item := range items {
		if !item.Request.Approval {
			continue
		}
		prompt, err := item.Observation(identity)
		if err != nil {
			return nil, err
		}
		approval, err := protoapi.ApprovalFromPendingApproval(*prompt.Approval)
		if err != nil {
			return nil, err
		}
		result.Approvals = append(result.Approvals, approval)
	}
	return result, nil
}
