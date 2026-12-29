package serverapi

import (
	"context"

	onboardingpb "core/shared/protoapi/gen/kent/api/onboarding"
	serverpb "core/shared/protoapi/gen/kent/api/server"
)

type finalizeCode string

const (
	ErrOnboardingFinalizeInvalidRequest      finalizeCode = "invalid_request"
	ErrOnboardingFinalizeConfigAlreadyExists finalizeCode = "config_already_exists"
	ErrOnboardingFinalizeImportUnavailable   finalizeCode = "import_unavailable"
	ErrOnboardingFinalizeImportFailed        finalizeCode = "import_failed"
	ErrOnboardingFinalizeConfigWriteFailed   finalizeCode = "config_write_failed"
	ErrOnboardingFinalizeRollbackFailed      finalizeCode = "rollback_failed"
	ErrOnboardingFinalizeCanceled            finalizeCode = "canceled"
)

func (code finalizeCode) Error() string { return "onboarding finalize failed: " + string(code) }

type OnboardingFinalizeError struct {
	Failure *onboardingpb.FinalizeError
	Cause   error
}

func (e *OnboardingFinalizeError) Error() string { return finalizeCode(e.Failure.GetCode()).Error() }

func (e *OnboardingFinalizeError) Unwrap() error {
	if e.Cause == nil && e.Failure.GetCanceled() != nil {
		return context.Canceled
	}
	return e.Cause
}

func (e *OnboardingFinalizeError) Is(target error) bool {
	code, ok := target.(finalizeCode)
	return ok && e.Failure.GetCode() == string(code)
}

func OnboardingConfigAlreadyExists(path string) error {
	return &OnboardingFinalizeError{Failure: &onboardingpb.FinalizeError{
		Code: string(ErrOnboardingFinalizeConfigAlreadyExists),
		Detail: &onboardingpb.FinalizeError_ConfigAlreadyExists{
			ConfigAlreadyExists: &onboardingpb.ConfigAlreadyExistsDetails{SettingsPath: path},
		},
	}}
}

type readinessReason serverpb.ServerNotReadyReason

const (
	ErrServerNotReadyOnboardingRequired = readinessReason(serverpb.ServerNotReadyReason_SERVER_NOT_READY_REASON_ONBOARDING_REQUIRED)
	ErrServerNotReadyActivationFailed   = readinessReason(serverpb.ServerNotReadyReason_SERVER_NOT_READY_REASON_ACTIVATION_FAILED)
)

func (reason readinessReason) Code() string {
	switch reason {
	case ErrServerNotReadyOnboardingRequired:
		return "onboarding_required"
	case ErrServerNotReadyActivationFailed:
		return "activation_failed"
	default:
		return "unknown"
	}
}

func (reason readinessReason) Error() string { return "server not ready: " + reason.Code() }

type ServerNotReadyError struct {
	Details *serverpb.ServerNotReadyDetails
	Cause   error
}

func (e *ServerNotReadyError) Error() string { return readinessReason(e.Details.GetReason()).Error() }
func (e *ServerNotReadyError) Code() string  { return readinessReason(e.Details.GetReason()).Code() }
func (e *ServerNotReadyError) Unwrap() error { return e.Cause }

func (e *ServerNotReadyError) Is(target error) bool {
	reason, ok := target.(readinessReason)
	return ok && readinessReason(e.Details.GetReason()) == reason
}

func OnboardingRequired() *ServerNotReadyError {
	return &ServerNotReadyError{Details: &serverpb.ServerNotReadyDetails{
		Reason: serverpb.ServerNotReadyReason_SERVER_NOT_READY_REASON_ONBOARDING_REQUIRED,
	}}
}
