package client

import (
	"context"

	"core/shared/protoapi"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"

	"google.golang.org/protobuf/types/known/emptypb"
)

func (c *Remote) Promote(ctx context.Context, request *sessionlaunchpb.SessionPromoteRequest) (*emptypb.Empty, error) {
	return callGeneratedBinary(c, ctx, sessionLifecycleMethod("Promote"), request,
		&sessionlaunchpb.SessionPromoteResult{}, operationCodeError)
}

func (c *Remote) ResolveTransition(ctx context.Context, request *sessionlaunchpb.SessionResolveTransitionRequest) (*sessionlaunchpb.SessionDirective, error) {
	return callGeneratedBinary(c, ctx, sessionLifecycleMethod("ResolveTransition"), request,
		&sessionlaunchpb.SessionResolveTransitionResult{}, operationCodeError)
}

func (c *Remote) RetargetSessionWorkspace(ctx context.Context, request *sessionlaunchpb.SessionRetargetWorkspaceRequest) (*sessionlaunchpb.SessionRetargetWorkspaceSuccess, error) {
	return callGeneratedBinary(c, ctx, sessionLifecycleMethod("RetargetWorkspace"), request,
		&sessionlaunchpb.SessionRetargetWorkspaceResult{}, protoapi.SessionRetargetErrorFromProto)
}

func (c *Remote) GetInitialInput(ctx context.Context, request *sessionlaunchpb.SessionInitialInputRequest) (*sessionlaunchpb.SessionInitialInputSuccess, error) {
	return callGeneratedBinary(c, ctx, sessionLifecycleMethod("GetInitialInput"), request,
		&sessionlaunchpb.SessionInitialInputResult{}, operationCodeError)
}

func (c *Remote) PersistInputDraft(ctx context.Context, request *sessionlaunchpb.SessionPersistInputDraftRequest) (*emptypb.Empty, error) {
	remote, err := c.draftRemote(request.GetSessionId())
	if err != nil {
		return nil, err
	}
	return callGeneratedBinary(remote, ctx, sessionLifecycleMethod("PersistInputDraft"), request, &sessionlaunchpb.SessionPersistInputDraftResult{}, operationCodeError)
}
