package serverapi

import (
	"errors"
	"fmt"

	resourcepb "core/shared/protoapi/gen/kent/api/resource"
)

type ResourceError struct {
	Details *resourcepb.Failure
}

func (e *ResourceError) Error() string {
	return fmt.Sprintf("resource operation failed: %s", e.Details.GetKind())
}

func ResourceDeadlockDetails(err error) *resourcepb.Failure {
	var resourceErr *ResourceError
	if errors.As(err, &resourceErr) && resourceErr.Details.GetKind() == resourcepb.FailureKind_FAILURE_KIND_POSSIBLE_DEADLOCK {
		return resourceErr.Details
	}
	return nil
}
