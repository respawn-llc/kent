package app

import (
	"fmt"

	"core/cli/tui/transcriptrender"
	"core/shared/authmodel"
	"core/shared/config"
	"core/shared/llmerrors"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
)

const runtimeAbortPreview = "Session Runtime stopped: a result could not be recorded or applied."

func stepFailurePreview(failure *transcriptpb.StepFailure, links transcriptrender.MarkdownLinkPresentation) string {
	if failure.GetDisposition() == transcriptpb.StepFailure_DISPOSITION_RUNTIME_ABORTED {
		return runtimeAbortPreview
	}
	var message string
	switch reason := failure.GetReason().(type) {
	case *transcriptpb.StepFailure_ModelStreamStalled:
		message = llmerrors.UserFacingError(llmerrors.ErrModelStreamStalled)
	case *transcriptpb.StepFailure_AuthenticationRequired:
		message = llmerrors.UserFacingError(auth.ErrAuthNotConfigured)
	case *transcriptpb.StepFailure_ConnectionsUnavailable:
		message = llmerrors.ConnectionsUnavailableRecoveryAction
	case *transcriptpb.StepFailure_ProviderSelection:
		message = llmerrors.ProviderSelectionRecoveryAction
		if model := reason.ProviderSelection.GetModel(); model != "" {
			message += fmt.Sprintf("; model %q", model)
		}
	case *transcriptpb.StepFailure_ProviderFailure:
		message = providerStepFailureMessage(reason.ProviderFailure)
	}
	if message == "" {
		return ""
	}
	return boundProgramStatusMessage(notificationMarkdownPreview(message, links))
}

func providerStepFailureMessage(failure *transcriptpb.StepProviderFailure) string {
	switch failure.Reason {
	case transcriptpb.StepProviderFailure_REASON_AUTHENTICATION:
		if failure.ConnectionId != nil {
			return llmerrors.NamedConnectionLoginAction(config.ConnectionID(*failure.ConnectionId))
		}
		provider := &llmerrors.ProviderAPIError{
			ProviderID: failure.GetProviderId(),
			Code:       llmerrors.UnifiedErrorCodeAuthentication,
		}
		if failure.HttpStatus != nil {
			status := int(*failure.HttpStatus)
			provider.StatusCode = &status
		}
		return llmerrors.UserFacingError(provider)
	case transcriptpb.StepProviderFailure_REASON_PROTOCOL_VERSION:
		return llmerrors.ProviderVersionRecoveryAction
	default:
		if failure.HttpStatus != nil {
			return fmt.Sprintf("The provider rejected the model request (HTTP %d).", *failure.HttpStatus)
		}
		return "The provider rejected the model request."
	}
}
