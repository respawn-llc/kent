package protoapi

import (
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	"errors"
)

func InternalFailureToProto(err error) *sharedpb.InternalFailureDetails {
	cause := err.Error()
	return &sharedpb.InternalFailureDetails{Cause: &cause, SessionTarget: SessionTargetErrorContext(err)}
}

func InternalFailureFromProto(details *sharedpb.InternalFailureDetails) error {
	cause := errors.New("server operation failed")
	if details.Cause != nil {
		cause = errors.New(*details.Cause)
	}
	if details.SessionTarget != nil {
		return SessionTargetContextErrorFromProto(details.SessionTarget, cause)
	}
	return cause
}
