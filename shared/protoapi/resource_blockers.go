package protoapi

import (
	"errors"

	resourcepb "core/shared/protoapi/gen/kent/api/resource"
	"core/shared/serverapi"
)

func ResourceBlockersToProto(err error) *resourcepb.CompletionBlockers {
	var blockers *serverapi.ResourceBlockers
	if !errors.As(err, &blockers) {
		return nil
	}
	return &resourcepb.CompletionBlockers{Held: blockers.Held, Pending: blockers.Pending}
}

func ResourceBlockersFromProto(detail *resourcepb.CompletionBlockers) *serverapi.ResourceBlockers {
	return &serverapi.ResourceBlockers{Held: detail.Held, Pending: detail.Pending}
}
