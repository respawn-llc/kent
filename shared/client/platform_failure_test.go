package client

import (
	"context"
	"errors"
	"testing"

	"core/shared/protoapi"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	onboardingpb "core/shared/protoapi/gen/kent/api/onboarding"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	serverpb "core/shared/protoapi/gen/kent/api/server"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"
	workflowpb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/serverapi"
	"google.golang.org/protobuf/proto"
)

func TestTaskLabelReadKeepsRequestValidationGeneric(t *testing.T) {
	result := &taskpb.LabelsGetResult{Outcome: &taskpb.LabelsGetResult_Error{Error: &taskpb.LabelsGetError{
		Code: "invalid_request", Detail: &taskpb.LabelsGetError_InvalidRequest{InvalidRequest: &workflowpb.RequestValidationDetails{
			Code: workflowpb.RequestValidationCode_REQUEST_VALIDATION_CODE_INVALID_VALUE, Field: "task_id",
		}},
	}}}
	if err := protoapi.Validate(result); err != nil {
		t.Fatal(err)
	}
	method := taskpb.File_kent_api_workflow_task_read_proto.Services().ByName("TaskLabelReadService").Methods().ByName("Get")
	_, err := decodeResult(method, result, byDetail[*taskpb.LabelsGetError](workflowLabelError))
	var label *WorkflowLabelError
	if err == nil || errors.As(err, &label) {
		t.Fatalf("expected generic request rejection, got %T", err)
	}
}

func TestUnknownFailureRetainsWireDetails(t *testing.T) {
	failure := &projectpb.ProjectListError{Code: "future_failure"}
	failure.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
	result := &projectpb.ProjectListResult{Outcome: &projectpb.ProjectListResult_Error{Error: failure}}
	_, err := decodeGeneratedResult(projectCatalogMethod("List"), result, operationCodeError)
	var unknown interface{ WireFailure() proto.Message }
	if !errors.As(err, &unknown) || !proto.Equal(unknown.WireFailure(), failure) {
		t.Fatalf("lost unknown failure: %v", err)
	}
}

func TestGeneratedOperationAuthenticationFailures(t *testing.T) {
	tests := []struct {
		name   string
		decode func() error
	}{
		{"project create", func() error {
			_, err := decodeResult(projectCatalogMethod("Create"),
				&projectpb.CreateProjectResult{Outcome: &projectpb.CreateProjectResult_Error{
					Error: &projectpb.CreateProjectError{Code: "auth_required",
						Detail: &projectpb.CreateProjectError_AuthRequired{AuthRequired: &authpb.AuthRequiredDetails{}}},
				}}, byDetail[*projectpb.CreateProjectError](projectGeneratedError))
			return err
		}},
		{"chat settings", func() error {
			_, err := decodeGeneratedResult(
				bootstrapMethod(chatsettingspb.File_kent_api_chat_settings_chat_settings_proto, "ChatSettingsService", "Read"),
				&chatsettingspb.ReadResult{Outcome: &chatsettingspb.ReadResult_Error{
					Error: &chatsettingspb.ReadError{Code: "auth_required",
						Detail: &chatsettingspb.ReadError_AuthRequired{AuthRequired: &authpb.AuthRequiredDetails{}}},
				}}, protoapi.ChatSettingsErrorFromProto)
			return err
		}},
		{"session plan", func() error {
			_, err := decodeGeneratedResult(sessionLaunchMethod("Plan"),
				&sessionlaunchpb.SessionPlanResult{Outcome: &sessionlaunchpb.SessionPlanResult_Error{
					Error: &sessionlaunchpb.SessionPlanError{Code: "auth_required",
						Detail: &sessionlaunchpb.SessionPlanError_AuthRequired{AuthRequired: &authpb.AuthRequiredDetails{}}},
				}}, protoapi.SessionPlanErrorFromProto)
			return err
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := test.decode(); !errors.Is(err, serverapi.ErrServerAuthRequired) {
				t.Fatalf("authentication failure lost: %v", err)
			}
		})
	}
}

func TestGeneratedOnboardingReadinessFailure(t *testing.T) {
	details := &serverpb.ServerNotReadyDetails{
		Reason: serverpb.ServerNotReadyReason_SERVER_NOT_READY_REASON_ONBOARDING_REQUIRED,
	}
	_, err := decodeGeneratedResult(
		bootstrapMethod(onboardingpb.File_kent_api_onboarding_onboarding_proto, "OnboardingService", "Finalize"),
		&onboardingpb.FinalizeResult{Outcome: &onboardingpb.FinalizeResult_Error{
			Error: &onboardingpb.FinalizeError{Code: "server_not_ready",
				Detail: &onboardingpb.FinalizeError_ServerNotReady{ServerNotReady: details}},
		}}, onboardingFinalizeFailure)
	var notReady *serverapi.ServerNotReadyError
	if !errors.As(err, &notReady) {
		t.Fatalf("readiness failure lost: %v", err)
	}
	if !errors.Is(err, serverapi.ErrServerNotReadyOnboardingRequired) || !proto.Equal(notReady.Details, details) {
		t.Fatalf("readiness reason lost: %v", err)
	}
}

func TestFinalizeCancellationAndFailedRollback(t *testing.T) {
	decode := func(failure *onboardingpb.FinalizeError) error {
		_, err := decodeGeneratedResult(
			bootstrapMethod(onboardingpb.File_kent_api_onboarding_onboarding_proto, "OnboardingService", "Finalize"),
			&onboardingpb.FinalizeResult{Outcome: &onboardingpb.FinalizeResult_Error{Error: failure}},
			onboardingFinalizeFailure)
		return err
	}
	canceled := &onboardingpb.CanceledDetails{Phase: onboardingpb.CancelPhase_CANCEL_PHASE_IMPORTING}
	err := decode(&onboardingpb.FinalizeError{
		Code: "canceled", Detail: &onboardingpb.FinalizeError_Canceled{Canceled: canceled},
	})
	if !errors.Is(err, context.Canceled) || !errors.Is(err, serverapi.ErrOnboardingFinalizeCanceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
	details := &onboardingpb.RollbackFailedDetails{
		Primary: &onboardingpb.RollbackPrimaryFailure{
			Failure: &onboardingpb.RollbackPrimaryFailure_Canceled{Canceled: canceled},
		},
		Rollback: &onboardingpb.RollbackFailureFact{Operation: "remove_symlink", Cause: "permission denied"},
	}
	err = decode(&onboardingpb.FinalizeError{
		Code: "rollback_failed", Detail: &onboardingpb.FinalizeError_RollbackFailed{RollbackFailed: details},
	})
	var failure *serverapi.OnboardingFinalizeError
	if !errors.Is(err, serverapi.ErrOnboardingFinalizeRollbackFailed) || !errors.As(err, &failure) ||
		!proto.Equal(failure.Failure.GetRollbackFailed(), details) {
		t.Fatalf("lost rollback or primary failure: %v", err)
	}
}
