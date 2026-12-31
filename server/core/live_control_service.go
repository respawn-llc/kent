package core

import (
	"context"

	"core/server/operation"
	"core/server/runprompt"
	"core/server/runtimecontrol"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
)

type liveControlService struct {
	*runtimecontrol.Service
	core *Core
}

func (s liveControlService) LiveSteer(ctx context.Context, req *runtimepb.LiveSteerRequest) (*runtimepb.LiveSteerSuccess, error) {
	return operation.Run(ctx, s.core.operations, func(scope operation.OperationScope) (*runtimepb.LiveSteerSuccess, error) {
		return runprompt.LiveSteer(scope.Context(), s.core.headlessBootstrap(), req)
	})
}
