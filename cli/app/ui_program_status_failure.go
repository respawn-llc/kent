package app

import (
	"fmt"

	"core/shared/authmodel"
	"core/shared/config"
	"core/shared/llmerrors"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
)

func (m *uiModel) stepFailurePreview(failure *transcriptpb.StepFailure) string {
	if failure.GetDisposition() == transcriptpb.StepFailure_DISPOSITION_RUNTIME_ABORTED {
		return notificationMarkdownPreview("Session Runtime stopped: a result could not be recorded or applied.", m.markdownLinks)
	}
	var message string
	switch reason := failure.GetReason().(type) {
	case *transcriptpb.StepFailure_ModelStreamStalled:
		message = llmerrors.UserFacingError(llmerrors.ErrModelStreamStalled)
	case *transcriptpb.StepFailure_AuthenticationRequired:
		message = llmerrors.UserFacingError(auth.ErrAuthNotConfigured)
	case *transcriptpb.StepFailure_ProviderSelection:
		message = llmerrors.UserFacingError(&llmerrors.ProviderSelectionError{Model: reason.ProviderSelection.GetModel()})
	case *transcriptpb.StepFailure_ProviderFailure:
		message = providerStepFailureMessage(reason.ProviderFailure)
	}
	if message == "" {
		return ""
	}
	return notificationMarkdownPreview(message, m.markdownLinks)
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
		return "The provider rejected this client version. Update Kent before trying again."
	default:
		if failure.HttpStatus != nil {
			return fmt.Sprintf("The provider rejected the model request (HTTP %d).", *failure.HttpStatus)
		}
		return "The provider rejected the model request."
	}
}
