package app

import (
	"core/cli/tui/transcriptrender"
	"core/shared/authmodel"
	"core/shared/config"
	"core/shared/llmerrors"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/textutil"
)

const runtimeAbortPreview = "Session Runtime stopped: a result could not be recorded or applied."

func stepFailurePreview(failure *transcriptpb.StepFailure) *string {
	if failure.GetDisposition() == transcriptpb.StepFailure_DISPOSITION_RUNTIME_ABORTED {
		return textutil.Value(runtimeAbortPreview)
	}
	var message string
	switch reason := failure.GetReason().(type) {
	case *transcriptpb.StepFailure_ModelStreamStalled:
		message = llmerrors.UserFacingError(llmerrors.ErrModelStreamStalled)
	case *transcriptpb.StepFailure_SignIn:
		if reason.SignIn.ConnectionId != nil {
			message = llmerrors.NamedConnectionLoginAction(config.ConnectionID(boundProgramStatusMessage(*reason.SignIn.ConnectionId)))
		} else {
			message = llmerrors.UserFacingError(auth.ErrAuthNotConfigured)
		}
	case *transcriptpb.StepFailure_ApiKeyRefusal:
		message = transcriptrender.ProviderRefusalText(reason.ApiKeyRefusal)
	case *transcriptpb.StepFailure_ConnectionsUnavailable:
		message = llmerrors.ConnectionsUnavailableRecoveryAction
	case *transcriptpb.StepFailure_ProviderSelection:
		message = llmerrors.ProviderSelectionRecoveryAction
	case *transcriptpb.StepFailure_UpdateKent:
		message = llmerrors.ProviderVersionRecoveryAction
	default:
		return nil
	}
	return textutil.Value(boundProgramStatusMessage(terminalNotificationSingleLine(message)))
}
