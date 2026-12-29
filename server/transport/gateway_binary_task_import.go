package transport

import (
	"context"
	taskimportpb "core/shared/protoapi/gen/kent/api/task_import"
	"core/shared/serverapi"
	"errors"
	"google.golang.org/protobuf/proto"
)

func registerTaskImportGatewayBinaryBinding(bindings map[string]gatewayBinaryBinding) error {
	method := taskimportpb.File_kent_api_task_import_task_import_proto.Services().ByName("TaskImportService").Methods().ByName("Import")
	return registerGatewayProgress(bindings, method,
		func(_ *taskimportpb.Request, err error) proto.Message {
			var failure *serverapi.TaskImportError
			if errors.As(err, &failure) {
				return failure.Detail
			}
			return binaryAuthReadinessFailure(err)
		},
		func(g *Gateway, ctx context.Context, _ *connectionState, request *taskimportpb.Request, emit func(context.Context, proto.Message) error) (proto.Message, error) {
			var deliveryErr error
			sink := serverapi.TaskImportProgressFunc(func(event *taskimportpb.ProgressEvent) {
				if deliveryErr == nil {
					deliveryErr = emit(ctx, event)
				}
			})
			result, err := g.deps.TaskImportClient().ImportTasks(ctx, request, sink)
			return result, errors.Join(err, deliveryErr)
		})
}
