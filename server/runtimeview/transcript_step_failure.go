package runtimeview

import (
	"errors"

	"core/server/agentruntime"
	"core/shared/authmodel"
	"core/shared/llmerrors"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/textutil"

	"google.golang.org/protobuf/types/known/emptypb"
)

func transcriptStepFailure(state *runtime.RunState) *transcriptpb.StepFailure {
	failure := &transcriptpb.StepFailure{
		RuntimeAbortResultGroupCommitted: state.RuntimeAbortResultGroupCommitted,
	}
	err := state.Failure
	var selection *llmerrors.ProviderSelectionError
	var provider *llmerrors.ProviderAPIError
	var authentication *llmerrors.AuthError
	switch {
	case errors.Is(err, llmerrors.ErrModelStreamStalled):
		failure.Reason = &transcriptpb.StepFailure_ModelStreamStalled{ModelStreamStalled: &emptypb.Empty{}}
	case errors.Is(err, auth.ErrAuthNotConfigured):
		failure.Reason = &transcriptpb.StepFailure_AuthenticationRequired{AuthenticationRequired: &emptypb.Empty{}}
	case errors.As(err, &selection):
		failure.Reason = &transcriptpb.StepFailure_ProviderSelection{
			ProviderSelection: &transcriptpb.StepProviderSelectionFailure{Model: textutil.OptionalExactString(selection.Model)},
		}
	case errors.As(err, &provider):
		detail := &transcriptpb.StepProviderFailure{
			Reason:     transcriptpb.StepProviderFailure_REASON_REJECTED,
			ProviderId: textutil.OptionalExactString(provider.ProviderID),
			RequestId:  textutil.Pointer(provider.ProviderRequestID),
		}
		if provider.ConnectionID != nil {
			detail.ConnectionId = textutil.OptionalExactString(string(*provider.ConnectionID))
		}
		if provider.StatusCode != nil && *provider.StatusCode >= 100 && *provider.StatusCode <= 599 {
			detail.HttpStatus = textutil.Value(int32(*provider.StatusCode))
		}
		switch {
		case provider.Code == llmerrors.UnifiedErrorCodeProtocolVersion:
			detail.Reason = transcriptpb.StepProviderFailure_REASON_PROTOCOL_VERSION
		case llmerrors.IsAuthenticationError(err):
			detail.Reason = transcriptpb.StepProviderFailure_REASON_AUTHENTICATION
		}
		failure.Reason = &transcriptpb.StepFailure_ProviderFailure{ProviderFailure: detail}
	case errors.As(err, &authentication):
		detail := &transcriptpb.StepProviderFailure{Reason: transcriptpb.StepProviderFailure_REASON_AUTHENTICATION}
		if authentication.ConnectionID != nil {
			detail.ConnectionId = textutil.OptionalExactString(string(*authentication.ConnectionID))
		}
		failure.Reason = &transcriptpb.StepFailure_ProviderFailure{ProviderFailure: detail}
	default:
		failure.Reason = &transcriptpb.StepFailure_InternalFailure{InternalFailure: &emptypb.Empty{}}
	}
	return failure
}
