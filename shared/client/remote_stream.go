package client

import (
	"context"
	"errors"
	"io"
	"sync"

	rpccontract "core/shared/apicontract"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/rpcwire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

type remoteSubscription[Event any] struct {
	conn rpcwire.Conn
	next func(context.Context, rpcwire.Conn) (Event, error)
	once sync.Once
}

func streamStartError[F proto.Message](_ F, code string, _ proto.Message) error {
	return generatedOperationFailure(code)
}

func (c *Remote) SubscribeAttentionNotifications(ctx context.Context, req *emptypb.Empty) (rpccontract.AttentionNotificationSubscription, error) {
	method := taskpb.File_kent_api_workflow_task_attention_proto.Services().ByName("AttentionNotificationService").Methods().ByName("Subscribe")
	return subscribeGeneratedBinary[taskpb.AttentionNotificationEvent](c, ctx, method, req, &taskpb.AttentionNotificationStartResult{},
		nil, streamStartError, binaryStreamCompletionError)
}

func (c *Remote) SubscribeWorkflowProject(ctx context.Context, req *pb.ProjectSubscribeRequest) (rpccontract.WorkflowEventSubscription, error) {
	result := &pb.ProjectSubscriptionStartResult{}
	return subscribeGeneratedBinary[pb.ProjectEvent](c, ctx, workflowMethod("ProjectSubscriptionService", "Subscribe"), req,
		result, nil, typedFailure(workflowEntityGeneratedError[*pb.ProjectSubscriptionStartError]), binaryStreamCompletionError)
}

func (c *Remote) SubscribeWorkflow(ctx context.Context, req *pb.WorkflowSubscribeRequest) (rpccontract.WorkflowEventSubscription, error) {
	result := &pb.WorkflowSubscriptionStartResult{}
	return subscribeGeneratedBinary[pb.ProjectEvent](c, ctx, workflowMethod("WorkflowSubscriptionService", "Subscribe"), req,
		result, nil, typedFailure(workflowEntityGeneratedError[*pb.WorkflowSubscriptionStartError]), binaryStreamCompletionError)
}

func (s *remoteSubscription[Event]) Next(ctx context.Context) (Event, error) {
	event, err := s.next(ctx, s.conn)
	if errors.Is(err, io.EOF) {
		_ = s.Close()
	}
	return event, err
}

func (s *remoteSubscription[Event]) Close() error {
	if s == nil {
		return nil
	}
	s.once.Do(func() {
		if s.conn != nil {
			_ = s.conn.Close()
		}
	})
	return nil
}
