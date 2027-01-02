package serverapi

import (
	"errors"
	"fmt"

	resourcepb "core/shared/protoapi/gen/kent/api/resource"
)

type ResourceError struct {
	Details *resourcepb.Failure
}

type NoFinalAnswerError struct {
	Cleanup *resourcepb.Cleanup
}

func (*NoFinalAnswerError) Error() string { return ErrRuntimeNoFinalAnswer.Error() }
func (*NoFinalAnswerError) Unwrap() error { return ErrRuntimeNoFinalAnswer }

func NoFinalCleanup(err error) *resourcepb.Cleanup {
	var failure *NoFinalAnswerError
	if errors.As(err, &failure) {
		return failure.Cleanup
	}
	return nil
}

func (e *ResourceError) Error() string {
	return fmt.Sprintf("resource operation failed: %s", e.Details.GetKind())
}

func ResourceFailureDetails(err error) *resourcepb.Failure {
	var resourceErr *ResourceError
	if errors.As(err, &resourceErr) {
		return resourceErr.Details
	}
	return nil
}
