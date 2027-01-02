package runtimeview

import (
	"errors"

	"core/server/agentruntime"
	"core/shared/authmodel"
	"core/shared/config"
	"core/shared/llmerrors"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/textutil"

	"google.golang.org/protobuf/types/known/emptypb"
)

func transcriptStepFailure(state *runtime.RunState) *transcriptpb.StepFailure {
	failure := &transcriptpb.StepFailure{}
	if state.RuntimeAborted {
		failure.Disposition = transcriptpb.StepFailure_DISPOSITION_RUNTIME_ABORTED.Enum()
	}
	err := state.Failure
	var selection *llmerrors.ProviderSelectionError
	var provider *llmerrors.ProviderAPIError
	var authentication *llmerrors.AuthError
	var unavailable *llmerrors.ConnectionsUnavailableError
	dispatchAuth := errors.As(err, &authentication)
	refusal := llmerrors.ProviderRefusalFromError(err)
	switch {
	case errors.As(err, &unavailable):
		failure.Reason = &transcriptpb.StepFailure_ConnectionsUnavailable{ConnectionsUnavailable: &emptypb.Empty{}}
	case errors.Is(err, llmerrors.ErrModelStreamStalled):
		failure.Reason = &transcriptpb.StepFailure_ModelStreamStalled{ModelStreamStalled: &emptypb.Empty{}}
	case errors.As(err, &selection):
		failure.Reason = &transcriptpb.StepFailure_ProviderSelection{ProviderSelection: &emptypb.Empty{}}
	case refusal != nil && (refusal.Reason == llmerrors.OpenCodeAPIKeyMissing || refusal.Reason == llmerrors.OpenCodeAPIKeyRejected):
		failure.Reason = &transcriptpb.StepFailure_ApiKeyRefusal{ApiKeyRefusal: providerRefusalToProto(refusal)}
	case dispatchAuth && authentication.ConnectionID != nil:
		failure.Reason = dispatchAuthenticationFailure(authentication.ConnectionID)
	case errors.As(err, &provider) && provider.Code == llmerrors.UnifiedErrorCodeProtocolVersion:
		failure.Reason = &transcriptpb.StepFailure_UpdateKent{UpdateKent: &emptypb.Empty{}}
	case provider != nil && llmerrors.IsAuthenticationError(provider):
		failure.Reason = dispatchAuthenticationFailure(provider.ConnectionID)
	case dispatchAuth || errors.Is(err, auth.ErrAuthNotConfigured):
		failure.Reason = dispatchAuthenticationFailure(nil)
	}
	return failure
}

func dispatchAuthenticationFailure(connectionID *config.ConnectionID) *transcriptpb.StepFailure_SignIn {
	detail := &transcriptpb.StepSignIn{}
	if connectionID != nil {
		detail.ConnectionId = textutil.OptionalExactString(string(*connectionID))
	}
	return &transcriptpb.StepFailure_SignIn{SignIn: detail}
}
