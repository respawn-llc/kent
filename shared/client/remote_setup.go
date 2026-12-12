package client

import (
	"context"
	"errors"
	"fmt"

	"core/shared/protoapi"
	"core/shared/protocol"
	"core/shared/rpcwire"
	"core/shared/serverapi"
	"core/shared/sessioncontract"

	connectionpb "core/shared/protoapi/gen/kent/api/connection"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	serverpb "core/shared/protoapi/gen/kent/api/server"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"

	"google.golang.org/protobuf/reflect/protoreflect"
)

type remoteConnectionState struct {
	identity   protocol.ServerIdentity
	attachment *connectionpb.AttachmentSuccess
}

type remoteConnectionSetup struct {
	rootID   *string
	previous *connectionpb.AttachmentSuccess
	attach   *remoteAttachmentIntent
}

func (s remoteConnectionSetup) run(ctx context.Context, conn rpcwire.Conn) (remoteConnectionState, error) {
	identity, err := handshakeBinaryRPC(ctx, conn)
	if err != nil {
		return remoteConnectionState{}, err
	}
	if err := validateIdentityRoot(s.rootID, identity); err != nil {
		return remoteConnectionState{}, err
	}
	attachment, err := attachRemoteBinaryRPC(ctx, conn, reattachmentIntent(s.previous))
	if err != nil {
		return remoteConnectionState{}, err
	}
	if s.previous.GetProject() != nil {
		expected, _ := remoteAttachmentProjectBinding(s.previous)
		actual, present := remoteAttachmentProjectBinding(attachment)
		if !present || actual != expected {
			return remoteConnectionState{}, errors.New("remote reconnect attachment changed")
		}
	}
	if s.attach != nil {
		attachment, err = attachRemoteBinaryRPC(ctx, conn, s.attach)
		if err != nil {
			return remoteConnectionState{}, err
		}
	}
	return remoteConnectionState{identity: identity, attachment: attachment}, nil
}

func handshakeBinaryRPC(ctx context.Context, conn rpcwire.Conn) (protocol.ServerIdentity, error) {
	method, err := connectionMethod("Handshake")
	if err != nil {
		return protocol.ServerIdentity{}, err
	}
	result := &connectionpb.HandshakeResult{}
	if err := callBinaryRPC(
		ctx,
		conn,
		"handshake",
		method,
		&connectionpb.HandshakeRequest{ProtocolVersion: protocol.Version},
		result,
	); err != nil {
		return protocol.ServerIdentity{}, err
	}
	if failure := result.GetError(); failure != nil {
		return protocol.ServerIdentity{}, fmt.Errorf("handshake: %w", handshakeGeneratedError(failure))
	}
	identity := result.GetSuccess().GetIdentity()
	return protocol.ServerIdentity{
		ProtocolVersion:   identity.GetProtocolVersion(),
		ServerID:          identity.GetServerId(),
		PID:               int(identity.GetPid()),
		PersistenceRootID: identity.GetPersistenceRootId(),
	}, nil
}

type ProtocolVersionMismatchError struct {
	clientVersion   string
	requiredVersion string
}

func (e *ProtocolVersionMismatchError) Error() string {
	return fmt.Sprintf(
		"server requires protocol version %q but this client uses %q; update the Kent client and server to the same build",
		e.requiredVersion,
		e.clientVersion,
	)
}

func handshakeGeneratedError(failure *connectionpb.HandshakeError) error {
	switch failure.Code {
	case "protocol_version_mismatch":
		details := failure.GetProtocolVersionMismatch()
		return &ProtocolVersionMismatchError{
			clientVersion:   protocol.Version,
			requiredVersion: details.RequiredProtocolVersion,
		}
	case "internal_failure":
		return protoapi.InternalFailureFromProto(failure.GetInternalFailure())
	default:
		return generatedOperationFailure(failure.Code)
	}
}

func attachRemoteBinaryRPC(
	ctx context.Context,
	conn rpcwire.Conn,
	intent *remoteAttachmentIntent,
) (*connectionpb.AttachmentSuccess, error) {
	if intent == nil {
		return nil, nil
	}
	if request := intent.session; request != nil {
		method, err := connectionMethod("AttachSession")
		if err != nil {
			return nil, err
		}
		result := &connectionpb.AttachSessionResult{}
		if err := callBinaryRPC(
			ctx,
			conn,
			"attach-session",
			method,
			request,
			result,
		); err != nil {
			return nil, err
		}
		if failure := result.GetError(); failure != nil {
			return nil, fmt.Errorf("attach session: %w", attachSessionGeneratedError(failure))
		}
		return result.GetSuccess(), intent.validateResponse(result.GetSuccess())
	}
	if intent.project == nil {
		return nil, errors.New("remote attachment intent is invalid")
	}
	method, err := connectionMethod("AttachProject")
	if err != nil {
		return nil, err
	}
	result := &connectionpb.AttachProjectResult{}
	if err := callBinaryRPC(ctx, conn, "attach-project", method, intent.project, result); err != nil {
		return nil, err
	}
	if failure := result.GetError(); failure != nil {
		return nil, fmt.Errorf("attach project: %w", attachProjectGeneratedError(failure))
	}
	return result.GetSuccess(), intent.validateResponse(result.GetSuccess())
}

func attachProjectGeneratedError(failure *connectionpb.AttachProjectError) error {
	return connectionAttachmentGeneratedError(
		failure.Code,
		failure.GetProjectNotFound(),
		failure.GetWorkspaceNotRegistered(),
		failure.GetProjectUnavailable(),
		failure.GetServerNotReady(),
		failure.GetInternalFailure(),
	)
}

func attachSessionGeneratedError(failure *connectionpb.AttachSessionError) error {
	switch failure.Code {
	case "session_not_found":
		details := failure.GetSessionNotFound()
		return &sessioncontract.SessionNotFoundError{SessionID: details.SessionId}
	case "project_not_found":
		details := failure.GetProjectNotFound()
		return fmt.Errorf("%w: session %q", serverapi.ErrProjectNotFound, details.SessionId)
	case "workspace_not_registered":
		details := failure.GetWorkspaceNotRegistered()
		return fmt.Errorf("%w: session %q", serverapi.ErrWorkspaceNotRegistered, details.SessionId)
	case "project_unavailable":
		return protoapi.ProjectUnavailableFromProto(failure.GetProjectUnavailable())
	case "server_not_ready":
		return protoapi.ServerNotReadyFromProto(failure.GetServerNotReady())
	case "internal_failure":
		return protoapi.InternalFailureFromProto(failure.GetInternalFailure())
	default:
		return generatedOperationFailure(failure.Code)
	}
}

func connectionAttachmentGeneratedError(
	code string,
	notFound *projectpb.ProjectNotFoundDetails,
	notRegistered *projectpb.WorkspaceNotRegisteredDetails,
	unavailable *projectpb.ProjectUnavailableDetails,
	notReady *serverpb.ServerNotReadyDetails,
	internal *sharedpb.InternalFailureDetails,
) error {
	switch code {
	case "project_not_found":
		return projectNotFoundError(notFound)
	case "workspace_not_registered":
		return protoapi.WorkspaceNotRegisteredFromProto(notRegistered)
	case "project_unavailable":
		return protoapi.ProjectUnavailableFromProto(unavailable)
	case "server_not_ready":
		return protoapi.ServerNotReadyFromProto(notReady)
	case "internal_failure":
		return protoapi.InternalFailureFromProto(internal)
	default:
		return generatedOperationFailure(code)
	}
}

func connectionMethod(name protoreflect.Name) (protoreflect.MethodDescriptor, error) {
	service := connectionpb.File_kent_api_connection_connection_proto.Services().ByName("ConnectionService")
	if service == nil {
		return nil, fmt.Errorf("generated ConnectionService descriptor is required")
	}
	method := service.Methods().ByName(name)
	if method == nil {
		return nil, fmt.Errorf("generated ConnectionService.%s descriptor is required", name)
	}
	return method, nil
}
