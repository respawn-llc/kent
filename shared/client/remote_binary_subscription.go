package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"core/shared/llmerrors"
	"core/shared/protoapi"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/protocol"
	"core/shared/rpcwire"
	"core/shared/serverapi"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func subscribeWorktreeSetupBinary(
	c *Remote,
	ctx context.Context,
	method protoreflect.MethodDescriptor,
	request *worktreepb.SetupSubscribeRequest,
) (*remoteSubscription[*worktreepb.SetupEvent], error) {
	return subscribeGeneratedBinary[worktreepb.SetupEvent](c, ctx, method, request, &worktreepb.SetupStartResult{},
		nil, byDetail[*worktreepb.SetupStartError](worktreeError),
		func(completion *worktreepb.SetupCompletion) error {
			if completion.Code == nil {
				return io.EOF
			}
			return streamFailureError(completion.GetCode(), completion.GetDiagnostic())
		})
}

type messagePointer[T any] interface {
	*T
	proto.Message
}

func subscribeGeneratedBinary[
	E any, Event messagePointer[E], C any, Completion messagePointer[C],
	Success any, Failure proto.Message, Result generatedUnaryResult[Success, Failure],
](
	c *Remote, ctx context.Context, method protoreflect.MethodDescriptor, request proto.Message,
	startResult Result, sessionTarget func() (subscriptionTarget, error), decodeFailure failureDecoder[Failure], completionError func(Completion) error,
) (*remoteSubscription[Event], error) {
	operations, err := protoapi.ResolveSubscriptionOperations(method)
	if err != nil {
		return nil, err
	}
	if err := requireNotificationType(operations.Event, Event(new(E))); err != nil {
		return nil, err
	}
	if err := requireNotificationType(operations.Completion, Completion(new(C))); err != nil {
		return nil, err
	}
	frame, err := binaryCallFrame(operations.Subscribe.Name, operations.Subscribe, request, startResult)
	if err != nil {
		return nil, err
	}
	target := subscriptionTarget{remote: c}
	if sessionTarget != nil {
		target, err = sessionTarget()
		if err != nil {
			return nil, err
		}
	}
	conn, err := startSubscription(ctx, target, operations.Subscribe, frame, startResult, decodeFailure)
	if err != nil {
		if target.candidate != nil {
			err = errors.Join(err, target.candidate.remote.Close())
		}
		return nil, err
	}
	if err := c.installDraftHandoff(target.candidate); err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	return &remoteSubscription[Event]{
		conn: conn,
		next: func(ctx context.Context, conn rpcwire.Conn) (Event, error) {
			return nextBinarySubscriptionEvent[E, Event, C, Completion](ctx, conn, operations, completionError)
		},
	}, nil
}

func startSubscription[Success any, Failure proto.Message, Result generatedUnaryResult[Success, Failure]](
	ctx context.Context, target subscriptionTarget, op protoapi.Operation, frame rpcwire.Frame, result Result, decodeFailure failureDecoder[Failure],
) (rpcwire.Conn, error) {
	conn, cleanup, err := target.remote.openRPCConnWithAdditionalAttachment(ctx, target.attachment)
	if err != nil {
		return nil, err
	}
	if err := callPreparedBinaryRPC(ctx, conn, op.Name, frame, op, result, false); err != nil {
		cleanup()
		return nil, errors.Join(serverapi.ErrStreamFailed, err)
	}
	if _, err := decodeResult(op.Descriptor, result, decodeFailure); err != nil {
		cleanup()
		return nil, err
	}
	return conn, nil
}

func requireNotificationType(op protoapi.Operation, event proto.Message) error {
	return requireBinaryMessageType(op.Name, "notification", event, op.Descriptor.Input())
}

func nextBinarySubscriptionEvent[E any, Event messagePointer[E], C any, Completion messagePointer[C]](
	ctx context.Context,
	conn rpcwire.Conn,
	operations protoapi.SubscriptionOperations,
	completionError func(Completion) error,
) (Event, error) {
	var zero Event
	frame, err := receiveFrame(ctx, conn)
	if err != nil {
		return zero, serverapi.NormalizeStreamError(err)
	}
	if frame.Kind != rpcwire.FrameBinary {
		return zero, errors.Join(serverapi.ErrStreamFailed,
			fmt.Errorf("operation %s received a nonbinary frame", operations.Subscribe.Name))
	}
	envelope, err := protoapi.DecodeEnvelope(frame.Payload)
	if err != nil {
		return zero, errors.Join(serverapi.ErrStreamFailed, err)
	}
	notification := envelope.GetNotificationEvent()
	if notification == nil || notification.Payload == nil {
		return zero, errors.Join(serverapi.ErrStreamFailed,
			fmt.Errorf("operation %s received an unexpected envelope", operations.Subscribe.Name))
	}
	switch notification.Operation {
	case operations.Event.Name:
		event := Event(new(E))
		if err := protoapi.Decode(notification.Payload, event); err != nil {
			return zero, errors.Join(serverapi.ErrStreamFailed, err)
		}
		return event, nil
	case operations.Completion.Name:
		completion := Completion(new(C))
		if err := protoapi.Decode(notification.Payload, completion); err != nil {
			return zero, errors.Join(serverapi.ErrStreamFailed, err)
		}
		_ = conn.Close()
		return zero, completionError(completion)
	default:
		return zero, errors.Join(serverapi.ErrStreamFailed, fmt.Errorf(
			"operation %s received unexpected notification %s", operations.Subscribe.Name, notification.Operation))
	}
}

func binaryStreamCompletionError(completion *sharedpb.StreamCompletion) error {
	if completion.Code == nil {
		return io.EOF
	}
	err := streamFailureError(completion.GetCode(), completion.GetMessage())
	if completion.TranscriptCloseReason != nil {
		var reason serverapi.TranscriptCloseReason
		switch completion.GetTranscriptCloseReason() {
		case sharedpb.TranscriptCloseReason_TRANSCRIPT_CLOSE_REASON_SUBSCRIBER_OVERFLOW:
			reason = serverapi.TranscriptCloseReasonSubscriberOverflow
		case sharedpb.TranscriptCloseReason_TRANSCRIPT_CLOSE_REASON_CONTRACT_VIOLATION:
			reason = serverapi.TranscriptCloseReasonContractViolation
		default:
			return errors.Join(serverapi.ErrStreamFailed, errors.New("invalid transcript close reason"))
		}
		return serverapi.NewTranscriptStreamError(reason, err)
	}
	return err
}

func streamFailureError(code sharedpb.StreamFailureCode, diagnostic string) error {
	message := strings.TrimSpace(diagnostic)
	if code == sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_REQUEST_CANCELED {
		return requestCanceledError{message: message}
	}
	if message == "" {
		message = "stream failed"
	}
	var cause error
	switch code {
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_AUTH_REQUIRED:
		cause = serverapi.ErrServerAuthRequired
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_MODEL_STREAM_STALLED:
		cause = llmerrors.ErrModelStreamStalled
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_STREAM_GAP:
		cause = serverapi.ErrStreamGap
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_WORKSPACE_NOT_REGISTERED:
		cause = serverapi.ErrWorkspaceNotRegistered
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_PROJECT_NOT_FOUND:
		cause = serverapi.ErrProjectNotFound
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_PROJECT_UNAVAILABLE:
		cause = serverapi.ErrProjectUnavailable
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_RUNTIME_UNAVAILABLE:
		cause = serverapi.ErrRuntimeUnavailable
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_RUNTIME_NO_ACTIVE_RUN:
		cause = serverapi.ErrRuntimeNoActiveRun
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_RUNTIME_NO_FINAL_ANSWER:
		cause = serverapi.ErrRuntimeNoFinalAnswer
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_STREAM_UNAVAILABLE:
		cause = serverapi.ErrStreamUnavailable
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_STREAM_FAILED:
		cause = serverapi.ErrStreamFailed
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_PROMPT_NOT_FOUND:
		cause = serverapi.ErrPromptNotFound
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_PROMPT_RESOLVED:
		cause = serverapi.ErrPromptAlreadyResolved
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_PROMPT_UNSUPPORTED:
		cause = serverapi.ErrPromptUnsupported
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_TASK_NOT_FOUND:
		cause = serverapi.ErrWorkflowTaskNotFound
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_TASK_COMPLETE_NOT_FOUND:
		cause = serverapi.ErrWorkflowTaskCompleteTargetNotFound
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_TASK_COMPLETE_AMBIGUOUS:
		cause = serverapi.ErrWorkflowTaskCompleteSelectorAmbiguous
	case sharedpb.StreamFailureCode_STREAM_FAILURE_CODE_INTERNAL_FAILURE:
		return errors.New(message)
	default:
		return fmt.Errorf("invalid stream failure code %d: %s", code, message)
	}
	return protocol.NewSentinelErrorWithRendering(cause, message, protocol.SentinelErrorJoined)
}
