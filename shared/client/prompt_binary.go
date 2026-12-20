package client

import (
	"context"

	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
)

func (c *Remote) ListPendingAsksBySession(ctx context.Context, request *promptpb.ListPendingRequest) (*promptpb.ListQuestionsSuccess, error) {
	return callDetailedBinary(c, ctx,
		bootstrapMethod(promptpb.File_kent_api_prompt_prompt_proto, "QuestionService", "ListPending"),
		request, &promptpb.ListQuestionsResult{}, runtimeControlGeneratedError)
}

func (c *Remote) ListPendingApprovalsBySession(ctx context.Context, request *promptpb.ListPendingRequest) (*promptpb.ListApprovalsSuccess, error) {
	return callDetailedBinary(c, ctx,
		bootstrapMethod(promptpb.File_kent_api_prompt_prompt_proto, "ApprovalService", "ListPending"),
		request, &promptpb.ListApprovalsResult{}, runtimeControlGeneratedError)
}

func (c *Remote) AnswerPromptBatch(ctx context.Context, request *promptpb.AnswerBatchRequest) (*promptpb.AnswerBatchSuccess, error) {
	response, err := callDetailedBinary(c, ctx,
		bootstrapMethod(promptpb.File_kent_api_prompt_prompt_proto, "AnswerService", "AnswerBatch"),
		request, &promptpb.AnswerBatchResult{}, runtimeControlGeneratedError)
	if err != nil {
		return nil, err
	}
	if err := protoapi.ValidatePromptAnswerBatchResponse(request, response); err != nil {
		return nil, err
	}
	return response, nil
}
