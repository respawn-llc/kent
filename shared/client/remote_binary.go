package client

import (
	"context"
	"errors"
	"fmt"
	"time"

	"core/shared/protoapi"
	"core/shared/rpcwire"
	"core/shared/serverapi"

	authpb "core/shared/protoapi/gen/kent/api/auth"
	connectionpb "core/shared/protoapi/gen/kent/api/connection"
	serverpb "core/shared/protoapi/gen/kent/api/server"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const controlWriteTimeout = 5 * time.Second

type remoteBinaryResponse struct {
	result  *sharedpb.Result
	failure *sharedpb.TransportFailure
}

type remoteTransportFailureError struct {
	code sharedpb.TransportFailureCode
}

type unknownOperationError struct {
	code    string
	failure proto.Message
}

func (e *unknownOperationError) Error() string              { return generatedOperationFailure(e.code).Error() }
func (e *unknownOperationError) WireFailure() proto.Message { return e.failure }

type generatedUnaryResult[Success any, Failure proto.Message] interface {
	proto.Message
	GetSuccess() Success
	GetError() Failure
}

func (e remoteTransportFailureError) Error() string {
	return fmt.Sprintf("binary transport failure: %s", e.code)
}

func operationCodeError[F interface{ GetCode() string }](failure F) error {
	return generatedOperationFailure(failure.GetCode())
}

type detailDecoder func(string, proto.Message) error

type failureDecoder[F proto.Message] func(F, string, proto.Message) error

func typedFailure[F proto.Message](decode func(F) error) failureDecoder[F] {
	return func(f F, _ string, _ proto.Message) error { return decode(f) }
}

func byDetail[F proto.Message](decode detailDecoder) failureDecoder[F] {
	return func(_ F, code string, detail proto.Message) error { return decode(code, detail) }
}

func callGeneratedBinary[
	Success any,
	Failure proto.Message,
	Result generatedUnaryResult[Success, Failure],
](
	c *Remote,
	ctx context.Context,
	method protoreflect.MethodDescriptor,
	request proto.Message,
	result Result,
	decodeFailure func(Failure) error,
	classifyValidation ...func(error) error,
) (Success, error) {
	return callUnary(c, ctx, method, request, result, typedFailure(decodeFailure), classifyValidation...)
}

func callDetailedBinary[Success any, Failure proto.Message, Result generatedUnaryResult[Success, Failure]](
	c *Remote, ctx context.Context, method protoreflect.MethodDescriptor, request proto.Message, result Result,
	decodeFailure detailDecoder, classifyValidation ...func(error) error,
) (Success, error) {
	return callUnary(c, ctx, method, request, result, byDetail[Failure](decodeFailure), classifyValidation...)
}

func callUnary[Success any, Failure proto.Message, Result generatedUnaryResult[Success, Failure]](
	c *Remote, ctx context.Context, method protoreflect.MethodDescriptor, request proto.Message, result Result,
	decodeFailure failureDecoder[Failure], classifyValidation ...func(error) error,
) (Success, error) {
	var zeroSuccess Success
	if err := c.callBinary(ctx, method, request, result, classifyValidation...); err != nil {
		return zeroSuccess, err
	}
	return decodeResult(method, result, decodeFailure)
}

func decodeGeneratedResult[
	Success any,
	Failure proto.Message,
	Result generatedUnaryResult[Success, Failure],
](
	method protoreflect.MethodDescriptor,
	result Result,
	decodeFailure func(Failure) error,
) (Success, error) {
	return decodeResult(method, result, typedFailure(decodeFailure))
}

func decodeResult[Success any, Failure proto.Message, Result generatedUnaryResult[Success, Failure]](
	method protoreflect.MethodDescriptor, result Result, decodeFailure failureDecoder[Failure],
) (Success, error) {
	var zeroSuccess Success
	classified, err := protoapi.ClassifyResult(result)
	if err != nil {
		return zeroSuccess, fmt.Errorf("classify %s result: %w", method.FullName(), err)
	}
	if classified.Outcome == protoapi.OperationSuccess {
		return result.GetSuccess(), nil
	}
	if classified.Outcome == protoapi.OperationGenericFailure {
		return zeroSuccess, &unknownOperationError{code: classified.Failure.Code, failure: result.GetError()}
	}
	code, detail := classified.Failure.Code, classified.Failure.Detail.Interface()
	switch platform := detail.(type) {
	case *authpb.AuthRequiredDetails:
		if code == "auth_required" {
			return zeroSuccess, serverapi.ErrServerAuthRequired
		}
	case *serverpb.ServerNotReadyDetails:
		if code == "server_not_ready" {
			return zeroSuccess, &serverapi.ServerNotReadyError{Details: platform}
		}
	case *sharedpb.InternalFailureDetails:
		if code == "internal_failure" {
			return zeroSuccess, protoapi.InternalFailureFromProto(platform)
		}
	}
	return zeroSuccess, decodeFailure(result.GetError(), code, detail)
}

func (c *Remote) callBinary(
	ctx context.Context,
	method protoreflect.MethodDescriptor,
	request proto.Message,
	result proto.Message,
	classifyValidation ...func(error) error,
) error {
	operation, err := protoapi.OperationFromDescriptor(method)
	if err != nil {
		return err
	}
	switch operation.Options.UnaryConnection {
	case sharedpb.UnaryConnection_UNARY_CONNECTION_MULTIPLEXED:
		control, err := c.ensureControl(ctx)
		if err != nil {
			return err
		}
		return control.callBinary(ctx, operation, request, result, classifyValidation...)
	case sharedpb.UnaryConnection_UNARY_CONNECTION_DEDICATED:
		conn, cleanup, err := c.openRPCConn(ctx)
		if err != nil {
			return err
		}
		defer cleanup()
		return callBinaryRPC(ctx, conn, operation.Name, operation, request, result, classifyValidation...)
	default:
		return fmt.Errorf("operation %s has no unary connection policy", operation.Name)
	}
}

func (c *remoteControlConn) callBinary(ctx context.Context, operation protoapi.Operation, request proto.Message,
	result proto.Message,
	classifyValidation ...func(error) error,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	id := fmt.Sprintf("rpc-%d", c.requestID.Add(1))
	frame, err := binaryCallFrame(id, operation, request, result, classifyValidation...)
	if err != nil {
		return err
	}
	responseCh := make(chan remoteControlResponse, 1)
	if err := c.registerPending(id, responseCh); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		c.removePending(id)
		return err
	}
	// An interrupted WebSocket write closes the socket. Bound the frame write
	// independently; caller cancellation belongs to this call's response wait.
	writeCtx, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), controlWriteTimeout)
	err = c.conn.Send(writeCtx, frame)
	cancelWrite()
	if err != nil {
		c.removePending(id)
		return errors.Join(err, ctx.Err())
	}
	select {
	case response := <-responseCh:
		if response.err != nil {
			return errors.Join(response.err, ctx.Err())
		}
		if response.binary == nil {
			return fmt.Errorf("operation %s received no result", operation.Name)
		}
		return decodeBinaryResponse(operation, id, response.binary, result)
	case <-ctx.Done():
		c.removePending(id)
		return ctx.Err()
	}
}

func callBinaryRPC(
	ctx context.Context,
	conn rpcwire.Conn,
	requestID string,
	operation protoapi.Operation,
	request proto.Message,
	result proto.Message,
	classifyValidation ...func(error) error,
) error {
	frame, err := binaryCallFrame(requestID, operation, request, result, classifyValidation...)
	if err != nil {
		return err
	}
	_, establishing := request.(*connectionpb.HandshakeRequest)
	return callPreparedBinaryRPC(ctx, conn, requestID, frame, operation, result, establishing)
}

func callPreparedBinaryRPC(
	ctx context.Context, conn rpcwire.Conn, requestID string, frame rpcwire.Frame,
	operation protoapi.Operation, result proto.Message, establishing bool,
) error {
	if err := conn.Send(ctx, frame); err != nil {
		return errors.Join(err, ctx.Err())
	}
	for {
		received, err := receiveFrame(ctx, conn)
		if err != nil {
			return err
		}
		if received.Kind != rpcwire.FrameBinary {
			// Handshake rejection ends setup; established calls reject only the frame.
			if establishing {
				return fmt.Errorf("handshake received a nonbinary frame")
			}
			continue
		}
		response, correlation, err := decodeBinaryEnvelope(received.Payload)
		if err != nil {
			return err
		}
		if correlation != requestID {
			continue
		}
		return decodeBinaryResponse(operation, requestID, response, result)
	}
}

func binaryCallFrame(correlation string, operation protoapi.Operation, request, result proto.Message, classifyValidation ...func(error) error) (rpcwire.Frame, error) {
	method := operation.Descriptor
	if operation.Options.Direction != sharedpb.Direction_DIRECTION_CLIENT_TO_SERVER {
		return rpcwire.Frame{}, fmt.Errorf("operation %s is not client-to-server", operation.Name)
	}
	if err := requireBinaryMessageType(operation.Name, "request", request, method.Input()); err != nil {
		return rpcwire.Frame{}, err
	}
	if err := requireBinaryMessageType(operation.Name, "result", result, method.Output()); err != nil {
		return rpcwire.Frame{}, err
	}
	if len(classifyValidation) > 1 {
		return rpcwire.Frame{}, fmt.Errorf("operation %s has multiple request validation classifiers", operation.Name)
	}
	if err := protoapi.Validate(request); err != nil {
		if len(classifyValidation) == 1 {
			if classifyValidation[0] == nil {
				return rpcwire.Frame{}, fmt.Errorf("operation %s request validation classifier is nil", operation.Name)
			}
			return rpcwire.Frame{}, classifyValidation[0](err)
		}
		return rpcwire.Frame{}, fmt.Errorf("encode %s request: %w", operation.Name, err)
	}
	payload, err := protoapi.Marshal(request)
	if err != nil {
		return rpcwire.Frame{}, fmt.Errorf("encode %s request: %w", operation.Name, err)
	}
	encoded, err := protoapi.EncodeEnvelope(&sharedpb.Envelope{
		Frame: &sharedpb.Envelope_Call{Call: &sharedpb.Call{
			Operation:   operation.Name,
			Correlation: &correlation,
			Payload:     payload,
		}},
	})
	if err != nil {
		return rpcwire.Frame{}, fmt.Errorf("encode %s call: %w", operation.Name, err)
	}
	return rpcwire.Frame{Kind: rpcwire.FrameBinary, Payload: encoded}, nil
}

func requireBinaryMessageType(
	operation string,
	role string,
	message proto.Message,
	expected protoreflect.MessageDescriptor,
) error {
	if message == nil || !message.ProtoReflect().IsValid() {
		return fmt.Errorf("%s %s is required", operation, role)
	}
	actual := message.ProtoReflect().Descriptor()
	if actual.FullName() != expected.FullName() {
		return fmt.Errorf(
			"%s %s type %s does not match %s",
			operation,
			role,
			actual.FullName(),
			expected.FullName(),
		)
	}
	return nil
}

func decodeBinaryEnvelope(encoded []byte) (*remoteBinaryResponse, string, error) {
	envelope, err := protoapi.DecodeEnvelope(encoded)
	if err != nil {
		return nil, protoapi.DecodeEnvelopeCorrelation(encoded), err
	}
	switch frame := envelope.GetFrame().(type) {
	case *sharedpb.Envelope_Result:
		if frame.Result.Correlation == nil {
			return nil, "", fmt.Errorf("binary result correlation is required")
		}
		return &remoteBinaryResponse{result: frame.Result}, frame.Result.GetCorrelation(), nil
	case *sharedpb.Envelope_TransportFailure:
		if frame.TransportFailure.Correlation == nil {
			return nil, "", fmt.Errorf("binary transport failure correlation is required")
		}
		return &remoteBinaryResponse{failure: frame.TransportFailure}, frame.TransportFailure.GetCorrelation(), nil
	default:
		return nil, protoapi.DecodeEnvelopeCorrelation(encoded), fmt.Errorf("binary response envelope has unexpected frame type")
	}
}

func decodeBinaryResponse(
	operation protoapi.Operation,
	correlation string,
	response *remoteBinaryResponse,
	result proto.Message,
) error {
	if response == nil {
		return fmt.Errorf("operation %s response is required", operation.Name)
	}
	if response.failure != nil {
		return remoteTransportFailureError{code: response.failure.Code}
	}
	if response.result == nil {
		return fmt.Errorf("operation %s result is required", operation.Name)
	}
	if response.result.GetCorrelation() != correlation {
		return fmt.Errorf("operation %s result correlation does not match request", operation.Name)
	}
	if response.result.Operation != operation.Name {
		return fmt.Errorf(
			"operation %s received result for %s",
			operation.Name,
			response.result.Operation,
		)
	}
	payloadField := response.result.ProtoReflect().Descriptor().Fields().ByName("payload")
	if !response.result.ProtoReflect().Has(payloadField) {
		return fmt.Errorf("operation %s result payload is required", operation.Name)
	}
	if err := protoapi.Decode(response.result.Payload, result); err != nil {
		return invalidResponseError(operation.Name, err)
	}
	if err := protoapi.ValidateResultErrorDetail(result); err != nil {
		return fmt.Errorf("classify %s result: %w", operation.Name, err)
	}
	return nil
}
