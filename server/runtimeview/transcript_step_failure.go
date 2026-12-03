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
	switch {
	case errors.As(err, &unavailable):
		failure.Reason = &transcriptpb.StepFailure_ConnectionsUnavailable{ConnectionsUnavailable: &emptypb.Empty{}}
	case errors.Is(err, llmerrors.ErrModelStreamStalled):
		failure.Reason = &transcriptpb.StepFailure_ModelStreamStalled{ModelStreamStalled: &emptypb.Empty{}}
	case errors.As(err, &selection):
		failure.Reason = &transcriptpb.StepFailure_ProviderSelection{
			ProviderSelection: &transcriptpb.StepProviderSelectionFailure{Model: textutil.OptionalExactString(selection.Model)},
		}
	case dispatchAuth && authentication.ConnectionID != nil:
		failure.Reason = dispatchAuthenticationFailure(authentication.ConnectionID)
	case errors.As(err, &provider):
		detail := &transcriptpb.StepProviderFailure{Reason: transcriptpb.StepProviderFailure_REASON_REJECTED}
		switch {
		case provider.Code == llmerrors.UnifiedErrorCodeProtocolVersion:
			detail.Reason = transcriptpb.StepProviderFailure_REASON_PROTOCOL_VERSION
		case llmerrors.IsAuthenticationError(err):
			detail.Reason = transcriptpb.StepProviderFailure_REASON_AUTHENTICATION
			if provider.ConnectionID != nil {
				detail.ConnectionId = textutil.OptionalExactString(string(*provider.ConnectionID))
			}
			if detail.ConnectionId == nil {
				detail.ProviderId = textutil.OptionalExactString(provider.ProviderID)
			}
		}
		if detail.Reason != transcriptpb.StepProviderFailure_REASON_PROTOCOL_VERSION &&
			detail.ConnectionId == nil &&
			provider.StatusCode != nil && *provider.StatusCode >= 100 && *provider.StatusCode <= 599 {
			detail.HttpStatus = textutil.Value(int32(*provider.StatusCode))
		}
		failure.Reason = &transcriptpb.StepFailure_ProviderFailure{ProviderFailure: detail}
	case errors.Is(err, auth.ErrAuthNotConfigured):
		failure.Reason = &transcriptpb.StepFailure_AuthenticationRequired{AuthenticationRequired: &emptypb.Empty{}}
	case dispatchAuth:
		failure.Reason = dispatchAuthenticationFailure(authentication.ConnectionID)
	default:
		failure.Reason = &transcriptpb.StepFailure_InternalFailure{InternalFailure: &emptypb.Empty{}}
	}
	return failure
}

func dispatchAuthenticationFailure(connectionID *config.ConnectionID) *transcriptpb.StepFailure_ProviderFailure {
	detail := &transcriptpb.StepProviderFailure{Reason: transcriptpb.StepProviderFailure_REASON_AUTHENTICATION}
	if connectionID != nil {
		detail.ConnectionId = textutil.OptionalExactString(string(*connectionID))
	}
	return &transcriptpb.StepFailure_ProviderFailure{ProviderFailure: detail}
}
