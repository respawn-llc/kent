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

func ResourceFailureDetails(err error) *resourcepb.Failure {
	var resourceErr *ResourceError
	if errors.As(err, &resourceErr) {
		return resourceErr.Details
	}
	return nil
}
