package transport

import (
	"context"
	"core/internal/testharness/httpclient"
	"core/internal/testharness/requestfixture"
	"core/internal/testharness/testsetup"
	serverbootstrap "core/server/bootstrap"
	"core/server/core"
	"core/server/metadata"
	"core/server/sessionstore"
	shelltool "core/server/tools/shell"
	"core/server/worktreeservice"
	remoteclient "core/shared/client"
	"core/shared/config"
	"core/shared/protoapi"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	contextpb "core/shared/protoapi/gen/kent/api/chat_context"
	connectionpb "core/shared/protoapi/gen/kent/api/connection"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sessionpb "core/shared/protoapi/gen/kent/api/session"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/protocol"
	"core/shared/rpcwire"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestGatewaySessionAttachEstablishesProjectForUnboundServer(t *testing.T) {
	appCore, server := newUnboundGatewayTestServer(t)
	binding := testsetup.ProjectForWorkspace(t, appCore.MetadataStore(),

		appCore.Config().WorkspaceRoot)

	store, err := session.Create(
		filepath.Join(appCore.Config().PersistenceRoot, "projects", binding.ProjectID, "sessions"),
		filepath.Base(appCore.Config().WorkspaceRoot),
		appCore.Config().WorkspaceRoot,
		sessioncontract.SessionCategoryMain,
		appCore.MetadataStore().AuthoritativeSessionStoreOptions()...,
	)
	if err != nil {
		t.Fatalf("session.Create: %v", err)
	}
	if err := store.EnsureDurable(); err != nil {
		t.Fatalf("EnsureDurable: %v", err)
	}

	remote, err := remoteclient.DialRemoteForSession(
		context.Background(),
		remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)),
		store.Meta().SessionID,
	)
	if err != nil {
		t.Fatalf("DialRemoteForSession: %v", err)
	}
	defer func() { _ = remote.Close() }()
	status, err := remote.GetWorktreeStatus(
		context.Background(),
		&worktreepb.StatusRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}},
	)
	if err != nil {
		t.Fatalf("GetWorktreeStatus: %v", err)
	}
	if status.Target.GetWorkspaceId() != binding.WorkspaceID {
		t.Fatalf("target workspace id = %q, want %q", status.Target.GetWorkspaceId(), binding.WorkspaceID)
	}
}

func TestWorktreeTransitionFailureProjectsPendingWorkCapacity(t *testing.T) {
	for _, request := range []proto.Message{
		&worktreepb.EnterRequest{},
		&worktreepb.LeaveRequest{},
	} {
		detail := worktreeTransitionFailure(request, &serverapi.PendingWorkCapacityError{})
		if _, ok := detail.(*worktreepb.PendingWorkCapacityDetails); !ok {
			t.Fatalf("capacity detail = %T, want PendingWorkCapacityDetails", detail)
		}
	}
}

func newGatewayTestServer(t *testing.T) (*core.Core, *httptest.Server) {
	t.Helper()
	appCore, server, _ := newGatewayTestServerWithAuth(t, true)
	return appCore, server
}

func newGatewayTestServerWithAuth(t *testing.T, ready bool) (*core.Core, *httptest.Server, *shelltool.Manager) {
	t.Helper()
	appCore, background := newGatewayTestCore(t, true, ready)
	return appCore, newGatewayHTTPTestServer(t, appCore), background
}

func newUnboundGatewayTestServer(t *testing.T) (*core.Core, *httptest.Server) {
	t.Helper()
	appCore, _ := newGatewayTestCoreWithStore(t, false, true, testsetup.OpenMemoryRecordStore, true, false)
	if appCore.ProjectID() != "" {
		t.Fatalf("unbound core project id = %q, want empty", appCore.ProjectID())
	}
	return appCore, newGatewayHTTPTestServer(t, appCore)
}

func newGatewayTestCore(t *testing.T, bindWorkspace bool, ready bool) (*core.Core, *shelltool.Manager) {
	t.Helper()
	return newGatewayTestCoreWithStore(t, bindWorkspace, ready, testsetup.OpenMemoryRecordStore, false, false)
}

func newFileGatewayTestCore(t *testing.T, bindWorkspace bool, ready bool) (*core.Core, *shelltool.Manager) {
	t.Helper()
	return newGatewayTestCoreWithStore(t, bindWorkspace, ready, testsetup.OpenStore, false, true)
}

func newGatewayTestCoreWithStore(t *testing.T, bindWorkspace bool, ready bool, open func(testing.TB, string) *metadata.Store, emulateGit, fileSettings bool) (*core.Core, *shelltool.Manager) {
	t.Helper()
	return newGatewayTestCoreWithGitInspectorFactory(
		t,
		bindWorkspace,
		ready,
		open,
		fileSettings,
		func(workspace string) *worktree.GitInspector {
			if !emulateGit {
				return nil
			}
			git := testsetup.NewGitEmulator()
			git.RegisterRepository(t, workspace)
			return worktree.NewGitInspector(git)
		},
	)
}

func newGatewayTestCoreWithGitInspectorFactory(
	t *testing.T,
	bindWorkspace bool,
	ready bool,
	open func(testing.TB, string) *metadata.Store,
	fileSettings bool,
	gitInspectorFactory func(string) *worktree.GitInspector,
) (*core.Core, *shelltool.Manager) {
	t.Helper()
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("HOME", home)
	configureGatewayTestServerPort(t)
	resolved, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspace})
	if err != nil {
		t.Fatalf("ResolveConfig: %v", err)
	}
	metadataStore := open(t, resolved.Config.PersistenceRoot)
	gitInspector := gitInspectorFactory(workspace)
	if bindWorkspace {
		testsetup.ProjectForWorkspace(t, metadataStore, workspace)

	}
	resolved.Config.Settings = testsetup.ProviderSettings(resolved.Config.Settings)
	if !ready {
		id, err := resolved.Config.Settings.Connection.ConcreteID()
		if err != nil {
			t.Fatal(err)
		}
		resolved.Config.Settings.Connections[*id] = config.ProviderConnection{
			Protocol: config.ConnectionChatGPT,
		}
	}
	var loaders config.Loaders
	if fileSettings {
		resolved.Config.Settings = testsetup.WriteProviderSettings(t, resolved.Config.PersistenceRoot, resolved.Config.Settings)
	} else {
		resolved.Config = testsetup.ProgrammaticConfigAt(resolved.Config.PersistenceRoot, workspace, resolved.Config.Settings, testsetup.OmitReviewerContextWindow)
		loaders = testsetup.StaticConfigLoaders(resolved.Config)
	}
	authSupport := newGatewayTestAuthSupport(t, resolved.Config.PersistenceRoot, ready, loaders)
	background, err := serverbootstrap.BuildShellManager(resolved.Config)
	if err != nil {
		t.Fatalf("BuildShellManager: %v", err)
	}
	t.Cleanup(func() { _ = background.Close() })
	appCore, err := core.NewWithContextOptions(t.Context(), resolved.Config, authSupport, background, core.Options{
		MetadataStore: metadataStore,
		GitInspector:  gitInspector,
		OpenRunLog:    testsetup.OpenMemoryRunLog,
	})
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	return appCore, background
}

func newGatewayHTTPTestServer(t *testing.T, appCore *core.Core) *httptest.Server {
	t.Helper()
	gateway, err := NewGateway(appCore, gatewayTestIdentity())
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	return httptest.NewServer(gateway.Handler())
}

func gatewayTestIdentity() protocol.ServerIdentity {
	return protocol.ServerIdentity{
		ProtocolVersion: protocol.Version,
		ServerID:        "server-1",
		PID:             os.Getpid(),
	}
}

func serveGatewayRemoteTestHandshake(ctx context.Context, conn rpcwire.Conn, frame rpcwire.Frame) error {
	envelope, err := protoapi.DecodeEnvelope(frame.Payload)
	if err != nil {
		return err
	}
	call := envelope.GetCall()
	if call == nil || call.Correlation == nil {
		return errors.New("correlated Handshake call is required")
	}
	method := connectionpb.File_kent_api_connection_connection_proto.Services().
		ByName("ConnectionService").Methods().ByName("Handshake")
	operation, err := protoapi.OperationFromDescriptor(method)
	if err != nil {
		return err
	}
	if call.Operation != operation.Name {
		return fmt.Errorf("unexpected binary operation %q", call.Operation)
	}
	result := &connectionpb.HandshakeResult{
		Outcome: &connectionpb.HandshakeResult_Success{
			Success: &connectionpb.HandshakeSuccess{Identity: &connectionpb.ServerIdentity{
				ProtocolVersion: protocol.Version,
				ServerId:        "server-1",
				Pid:             1,
			}},
		},
	}
	if err := protoapi.Validate(result); err != nil {
		return err
	}
	payload, err := protoapi.Marshal(result)
	if err != nil {
		return err
	}
	encoded, err := protoapi.EncodeEnvelope(&sharedpb.Envelope{
		Frame: &sharedpb.Envelope_Result{Result: &sharedpb.Result{
			Operation: operation.Name, Correlation: call.Correlation, Payload: payload,
		}},
	})
	if err != nil {
		return err
	}
	return conn.Send(ctx, rpcwire.Frame{Kind: rpcwire.FrameBinary, Payload: encoded})
}

func createGatewayAuthoritativeSession(t *testing.T, appCore *core.Core) *session.Store {
	t.Helper()
	metadataStore := appCore.MetadataStore()
	if metadataStore == nil {
		t.Fatal("core metadata store is required")
	}
	store, err := session.Create(
		filepath.Join(filepath.Join(appCore.Config().PersistenceRoot, "projects"), appCore.ProjectID(), "sessions"),
		filepath.Base(appCore.Config().WorkspaceRoot),
		appCore.Config().WorkspaceRoot, sessioncontract.SessionCategoryMain, metadataStore.AuthoritativeSessionStoreOptions()...,
	)
	if err != nil {
		t.Fatalf("session.Create: %v", err)
	}
	if err := store.EnsureDurable(); err != nil {
		t.Fatalf("EnsureDurable: %v", err)
	}
	return store
}

func TestGatewayReturnsCompleteDormantMainViewWithActiveGoal(t *testing.T) {
	appCore, server := newGatewayTestServer(t)
	defer func() { _ = appCore.Close() }()
	defer server.Close()
	store := createGatewayAuthoritativeSession(t, appCore)
	if _, _, err := store.SetGoal("ship the dormant projection", session.GoalActorUser); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	sessionID, err := runtimeids.ParseSessionID(store.Meta().SessionID)
	if err != nil {
		t.Fatalf("ParseSessionID: %v", err)
	}
	remote, err := remoteclient.DialRemoteForProject(
		t.Context(),
		remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)),
		appCore.ProjectID(),
	)
	if err != nil {
		t.Fatalf("DialRemoteForProject: %v", err)
	}
	defer func() { _ = remote.Close() }()

	contextResponse, err := remote.GetChatContext(t.Context(), &contextpb.GetRequest{
		Target: &contextpb.Target{Target: &contextpb.Target_Session{Session: &contextpb.SessionTarget{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: sessionID.String()}}}}},
	})
	if err != nil {
		t.Fatalf("GetChatContext: %v", err)
	}
	conn := dialGateway(t, server)
	defer conn.Close()
	handshakeGateway(t, conn)
	requireGatewayProjectAttachment(t, conn, "main-view-project", &connectionpb.AttachProjectRequest{ProjectId: appCore.ProjectID()})
	generated := &sessionpb.MainViewResult{}
	callGatewayDescriptor(t, conn, "main-view",
		sessionpb.File_kent_api_session_session_proto.Services().ByName("ReadService").Methods().ByName("GetMainView"),
		&sessionpb.MainViewRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: sessionID.String()}}}, generated)
	if generated.GetSuccess().GetMainView().GetActivity().GetReviewer() != runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE ||
		generated.GetSuccess().GetMainView().GetStatus().GetGoal().GetGoal().GetObjective() != "ship the dormant projection" {
		t.Fatalf("generated dormant Main View lost current facts: %v", generated)
	}
	response, err := remote.GetSessionMainView(t.Context(), &sessionpb.MainViewRequest{
		SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: sessionID.String()}},
	})
	if err != nil {
		t.Fatalf("GetSessionMainView: %v", err)
	}
	if err := protoapi.Validate(response); err != nil {
		t.Fatalf("dormant Main View contract: %v", err)
	}
	status := response.MainView.Status
	if status.ReviewerFrequency == "" || status.ThinkingLevel == "" || status.CompactionMode == "" {
		t.Fatalf("dormant status strings = %+v", status)
	}
	if int(status.ContextUsage.WindowTokens) != int(contextResponse.Context.ContextWindowTokens) ||
		int(status.ContextUsage.UsedTokens) != int(contextResponse.Context.UsedTokens) ||
		int(status.CompactionCount) != int(contextResponse.Context.CompletedCompactionCount) {
		t.Fatalf("Main View Context = %+v, Context response = %+v", status.ContextUsage, contextResponse.Context)
	}
	if status.Goal == nil || status.Goal.Goal == nil ||
		status.Goal.Goal.Status != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE ||
		status.Goal.Goal.Objective != "ship the dormant projection" {
		t.Fatalf("dormant active Goal = %+v", status.Goal)
	}
	if response.MainView.Activity.State != runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE {
		t.Fatalf("dormant activity = %+v, want unavailable", response.MainView.Activity)
	}
	wantTarget, err := appCore.MetadataStore().ResolveSessionExecutionTarget(t.Context(), sessionID.String())
	if err != nil {
		t.Fatalf("ResolveSessionExecutionTarget: %v", err)
	}
	if !proto.Equal(response.MainView.Session.ExecutionTarget, wantTarget) {
		t.Fatalf("execution target = %+v, want %+v", response.MainView.Session.ExecutionTarget, wantTarget)
	}
}

func TestGatewayGoalObservationHydratesDormantSessionAndPublishesMutation(t *testing.T) {
	appCore, server := newGatewayTestServer(t)
	defer func() { _ = appCore.Close() }()
	defer server.Close()
	store := createGatewayAuthoritativeSession(t, appCore)
	remote, err := remoteclient.DialRemoteForProject(
		t.Context(),
		remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)),
		appCore.ProjectID(),
	)
	if err != nil {
		t.Fatalf("DialRemoteForProject: %v", err)
	}
	defer func() { _ = remote.Close() }()
	subscription, err := remote.SubscribeGoalObservation(t.Context(), &runtimepb.GoalObserveRequest{
		SessionId: requestfixture.Selector(t, store.Identity().String()),
	})
	if err != nil {
		t.Fatalf("SubscribeGoalObservation: %v", err)
	}
	defer func() { _ = subscription.Close() }()
	hydration, err := subscription.Next(t.Context())
	if err != nil {
		t.Fatalf("read hydration: %v", err)
	}
	if hydration.Kind != runtimepb.GoalObservationKind_GOAL_OBSERVATION_KIND_HYDRATION || hydration.Status.Goal != nil {
		t.Fatalf("hydration = %+v", hydration)
	}
	goal, _, err := store.SetGoal("observe through Gateway", session.GoalActorUser)
	if err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	update, err := subscription.Next(t.Context())
	if err != nil {
		t.Fatalf("read update: %v", err)
	}
	if update.Sequence != 2 ||
		update.Kind != runtimepb.GoalObservationKind_GOAL_OBSERVATION_KIND_UPDATE ||
		update.Status.Goal == nil ||
		update.Status.Goal.Id != goal.ID {
		t.Fatalf("update = %+v, want Goal %q", update, goal.ID)
	}
}

func dialGateway(t *testing.T, server *httptest.Server) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + server.URL[len("http"):]
	conn, err := websocket.Dial(wsURL, "", server.URL)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	return conn
}

func handshakeGateway(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	result := handshakeGatewayVersion(t, conn, protocol.Version)
	if result.GetSuccess() == nil {
		t.Fatalf("handshake failed: %+v", result.GetError())
	}
}

func handshakeGatewayVersion(
	t *testing.T,
	conn *websocket.Conn,
	version string,
) *connectionpb.HandshakeResult {
	t.Helper()
	method := connectionpb.File_kent_api_connection_connection_proto.Services().
		ByName("ConnectionService").
		Methods().
		ByName("Handshake")
	result := &connectionpb.HandshakeResult{}
	callGatewayDescriptor(
		t,
		conn,
		"1",
		method,
		&connectionpb.HandshakeRequest{ProtocolVersion: version},
		result,
	)
	return result
}

func attachGatewayProject(
	t *testing.T,
	conn *websocket.Conn,
	correlation string,
	request *connectionpb.AttachProjectRequest,
) *connectionpb.AttachProjectResult {
	t.Helper()
	method := connectionpb.File_kent_api_connection_connection_proto.Services().
		ByName("ConnectionService").
		Methods().
		ByName("AttachProject")
	result := &connectionpb.AttachProjectResult{}
	callGatewayDescriptor(t, conn, correlation, method, request, result)
	return result
}

func attachGatewaySession(
	t *testing.T,
	conn *websocket.Conn,
	correlation string,
	sessionID string,
) *connectionpb.AttachSessionResult {
	t.Helper()
	method := connectionpb.File_kent_api_connection_connection_proto.Services().
		ByName("ConnectionService").
		Methods().
		ByName("AttachSession")
	result := &connectionpb.AttachSessionResult{}
	callGatewayDescriptor(
		t,
		conn,
		correlation,
		method,
		&connectionpb.AttachSessionRequest{SessionId: protoapi.SessionSelectorToProto(requestfixture.SessionID(t, sessionID))},
		result,
	)
	return result
}

func requireGatewayProjectAttachment(
	t *testing.T,
	conn *websocket.Conn,
	correlation string,
	request *connectionpb.AttachProjectRequest,
) {
	t.Helper()
	if result := attachGatewayProject(t, conn, correlation, request); result.GetSuccess() == nil {
		t.Fatalf("%s failed: %+v", correlation, result.GetError())
	}
}

func requireGatewaySessionAttachment(
	t *testing.T,
	conn *websocket.Conn,
	correlation string,
	sessionID string,
) {
	t.Helper()
	if result := attachGatewaySession(t, conn, correlation, sessionID); result.GetSuccess() == nil {
		t.Fatalf("%s failed: %+v", correlation, result.GetError())
	}
}

func callGatewayDescriptor(
	t *testing.T,
	conn *websocket.Conn,
	correlation string,
	method protoreflect.MethodDescriptor,
	request proto.Message,
	result proto.Message,
) {
	t.Helper()
	operation := sendGatewayDescriptor(t, conn, correlation, method, request)
	response := receiveGatewayDescriptorResult(t, conn)
	if response.Operation != operation.Name || response.GetCorrelation() != correlation {
		t.Fatalf("%s result identity = %+v", operation.Name, response)
	}
	if err := protoapi.Unmarshal(response.Payload, result); err != nil {
		t.Fatalf("unmarshal %s result: %v", operation.Name, err)
	}
	if err := protoapi.Validate(result); err != nil {
		t.Fatalf("validate %s result: %v", operation.Name, err)
	}
}

func receiveGatewayDescriptorResult(t *testing.T, conn *websocket.Conn) *sharedpb.Result {
	t.Helper()
	var responseFrame []byte
	if err := websocket.Message.Receive(conn, &responseFrame); err != nil {
		t.Fatalf("receive generated result: %v", err)
	}
	envelope, err := protoapi.DecodeEnvelope(responseFrame)
	if err != nil {
		t.Fatalf("decode result envelope: %v", err)
	}
	if failure := envelope.GetTransportFailure(); failure != nil {
		t.Fatalf("transport failure: %+v", failure)
	}
	response := envelope.GetResult()
	if response == nil {
		t.Fatal("generated result is required")
	}
	return response
}

func sendGatewayDescriptor(t *testing.T, conn *websocket.Conn, correlation string, method protoreflect.MethodDescriptor, request proto.Message) protoapi.Operation {
	t.Helper()
	operation, err := protoapi.OperationFromDescriptor(method)
	if err != nil {
		t.Fatalf("operation descriptor: %v", err)
	}
	if err := protoapi.Validate(request); err != nil {
		t.Fatalf("validate %s request: %v", operation.Name, err)
	}
	payload, err := protoapi.Marshal(request)
	if err != nil {
		t.Fatalf("marshal %s request: %v", operation.Name, err)
	}
	encoded, err := protoapi.EncodeEnvelope(&sharedpb.Envelope{
		Frame: &sharedpb.Envelope_Call{Call: &sharedpb.Call{
			Operation:   operation.Name,
			Correlation: &correlation,
			Payload:     payload,
		}},
	})
	if err != nil {
		t.Fatalf("encode %s call: %v", operation.Name, err)
	}
	if err := websocket.Message.Send(conn, encoded); err != nil {
		t.Fatalf("send %s: %v", operation.Name, err)
	}
	return operation
}

func callGatewayDescriptorPayload(
	t *testing.T,
	conn *websocket.Conn,
	correlation string,
	method protoreflect.MethodDescriptor,
	payload []byte,
) *sharedpb.Envelope {
	t.Helper()
	operation, err := protoapi.OperationFromDescriptor(method)
	if err != nil {
		t.Fatalf("operation descriptor: %v", err)
	}
	encoded, err := protoapi.EncodeEnvelope(&sharedpb.Envelope{
		Frame: &sharedpb.Envelope_Call{Call: &sharedpb.Call{
			Operation:   operation.Name,
			Correlation: &correlation,
			Payload:     payload,
		}},
	})
	if err != nil {
		t.Fatalf("encode %s call: %v", operation.Name, err)
	}
	if err := websocket.Message.Send(conn, encoded); err != nil {
		t.Fatalf("send %s: %v", operation.Name, err)
	}
	var responseFrame []byte
	if err := websocket.Message.Receive(conn, &responseFrame); err != nil {
		t.Fatalf("receive %s: %v", operation.Name, err)
	}
	envelope, err := protoapi.DecodeEnvelope(responseFrame)
	if err != nil {
		t.Fatalf("decode %s response envelope: %v", operation.Name, err)
	}
	return envelope
}

func gatewayOperationName(t *testing.T, method protoreflect.MethodDescriptor) string {
	t.Helper()
	operation, err := protoapi.OperationFromDescriptor(method)
	if err != nil {
		t.Fatalf("operation descriptor: %v", err)
	}
	return operation.Name
}

func receiveGatewayDescriptorNotification(t *testing.T, conn *websocket.Conn, method protoreflect.MethodDescriptor, message proto.Message) {
	t.Helper()
	var frame []byte
	if err := websocket.Message.Receive(conn, &frame); err != nil {
		t.Fatal(err)
	}
	envelope, err := protoapi.DecodeEnvelope(frame)
	if err != nil {
		t.Fatal(err)
	}
	event := envelope.GetNotificationEvent()
	if event == nil || event.Operation != gatewayOperationName(t, method) {
		t.Fatalf("unexpected notification: %v", envelope)
	}
	if err := protoapi.Decode(event.Payload, message); err != nil {
		t.Fatal(err)
	}
}

func gatewayAuthMethod(t *testing.T, name protoreflect.Name) protoreflect.MethodDescriptor {
	t.Helper()
	method := authpb.File_kent_api_auth_auth_proto.Services().ByName("AuthService").Methods().ByName(name)
	if method == nil {
		t.Fatalf("AuthService.%s descriptor is required", name)
	}
	return method
}

func callGatewayAuthBootstrapStatus(
	t *testing.T,
	conn *websocket.Conn,
	correlation string,
) *authpb.BootstrapStatus {
	t.Helper()
	var result authpb.GetBootstrapStatusResult
	callGatewayDescriptor(t, conn, correlation, gatewayAuthMethod(t, "GetBootstrapStatus"), &emptypb.Empty{}, &result)
	if result.GetSuccess() == nil {
		t.Fatalf("GetBootstrapStatus failed: %+v", result.GetError())
	}
	return result.GetSuccess()
}

func callGatewayAuthCompleteBootstrap(
	t *testing.T,
	conn *websocket.Conn,
	correlation string,
	request *authpb.CompleteBootstrapRequest,
) *authpb.BootstrapCompletion {
	t.Helper()
	var result authpb.CompleteBootstrapResult
	callGatewayDescriptor(t, conn, correlation, gatewayAuthMethod(t, "CompleteBootstrap"), request, &result)
	if result.GetSuccess() == nil {
		t.Fatalf("CompleteBootstrap failed: %+v", result.GetError())
	}
	return result.GetSuccess()
}

func callGatewayAuthStatus(
	t *testing.T,
	conn *websocket.Conn,
	correlation string,
	request *authpb.GetStatusRequest,
) *authpb.Status {
	t.Helper()
	var result authpb.GetStatusResult
	callGatewayDescriptor(t, conn, correlation, gatewayAuthMethod(t, "GetStatus"), request, &result)
	if result.GetSuccess() == nil {
		t.Fatalf("GetStatus failed: %+v", result.GetError())
	}
	return result.GetSuccess()
}

func TestGatewayWorkflowBroadcastDeliversProjectAndProjectlessEvents(t *testing.T) {
	appCore, server := newGatewayTestServer(t)
	defer func() { _ = appCore.Close() }()
	defer server.Close()
	secondProject := testsetup.ProjectForWorkspace(t, appCore.MetadataStore(), t.TempDir())

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	remote, err := remoteclient.DialRemote(ctx, remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remote.Close() }()
	sub, err := remote.SubscribeWorkflowProject(ctx, &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()

	workflows := appCore.WorkflowClient()
	for _, projectID := range []string{appCore.ProjectID(), secondProject.ProjectID} {
		created, err := workflows.CreateWorkflowProjectLabel(ctx, &pb.ProjectLabelCreateRequest{ProjectId: projectID, Name: "Priority"})
		if err != nil {
			t.Fatal(err)
		}
		event, err := sub.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if event.GetProjectId() != projectID || event.GetPrimaryEntityId() != created.Label.Id ||
			event.GetResource() != pb.ProjectEventResource_WORKFLOW_PROJECT_EVENT_RESOURCE_LABEL ||
			event.GetAction() != pb.ProjectEventAction_WORKFLOW_PROJECT_EVENT_ACTION_CREATED {
			t.Fatalf("event for Project %q = %v", projectID, event)
		}
	}

	workflow, err := workflows.CreateWorkflow(ctx, &pb.CreateRequest{Name: "Unlinked Workflow"})
	if err != nil {
		t.Fatal(err)
	}
	workflowID := workflow.Workflow.Id
	if _, err := workflows.UpdateWorkflow(ctx, &pb.UpdateRequest{WorkflowId: workflowID, Name: "Renamed Workflow"}); err != nil {
		t.Fatal(err)
	}
	event, err := sub.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if event.ProjectId != nil || event.GetWorkflowId() != workflowID || event.GetPrimaryEntityId() != workflowID ||
		event.GetResource() != pb.ProjectEventResource_WORKFLOW_PROJECT_EVENT_RESOURCE_WORKFLOW ||
		event.GetAction() != pb.ProjectEventAction_WORKFLOW_PROJECT_EVENT_ACTION_UPDATED {
		t.Fatalf("event for unlinked Workflow %q = %v", workflowID, event)
	}
}

func TestGatewayWorkflowProjectLabelsRoundTrip(t *testing.T) {
	appCore, server := newGatewayTestServer(t)
	defer func() { _ = appCore.Close() }()
	defer server.Close()

	conn := dialGateway(t, server)
	defer func() { _ = conn.Close() }()
	handshakeGateway(t, conn)
	requireGatewayProjectAttachment(t, conn, "attach-project-labels", &connectionpb.AttachProjectRequest{ProjectId: appCore.ProjectID()})

	service := pb.File_kent_api_workflow_definition_workflow_definition_proto.Services().ByName("ProjectLabelService")
	callInvalid := func(correlation string, method protoreflect.Name, request, result proto.Message) {
		t.Helper()
		payload, err := proto.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		envelope := callGatewayDescriptorPayload(t, conn, correlation, service.Methods().ByName(method), payload)
		if envelope.GetResult() == nil {
			t.Fatalf("expected declared label validation error, got %v", envelope)
		}
		if err := protoapi.Decode(envelope.GetResult().Payload, result); err != nil {
			t.Fatal(err)
		}
	}
	var createResult pb.ProjectLabelCreateResult
	callGatewayDescriptor(t, conn, "create-project-label", service.Methods().ByName("Create"), &pb.ProjectLabelCreateRequest{
		ProjectId: appCore.ProjectID(),
		Name:      "Priority",
	}, &createResult)
	created := createResult.GetSuccess()
	if created == nil || created.Label.Id == "" || created.Label.Name != "Priority" {
		t.Fatalf("created label = %+v", created.Label)
	}

	var listResult pb.ProjectLabelCatalogResult
	callGatewayDescriptor(t, conn, "list-project-labels", service.Methods().ByName("List"), &pb.ProjectLabelCatalogRequest{
		ProjectId: appCore.ProjectID(),
	}, &listResult)
	listed := listResult.GetSuccess()
	if listed == nil || listed.Catalog.ProjectId != appCore.ProjectID() ||
		len(listed.Catalog.Labels) != 1 ||
		!proto.Equal(listed.Catalog.Labels[0], created.Label) {
		t.Fatalf("listed catalog = %+v, want created label", listed.Catalog)
	}

	var duplicate pb.ProjectLabelCreateResult
	callGatewayDescriptor(t, conn, "duplicate-project-label", service.Methods().ByName("Create"), &pb.ProjectLabelCreateRequest{
		ProjectId: appCore.ProjectID(),
		Name:      "priority",
	}, &duplicate)
	if duplicate.GetError().GetCode() != "name_conflict" || duplicate.GetError().GetNameConflict().GetProjectId() != appCore.ProjectID() {
		t.Fatalf("duplicate label error = %+v", &duplicate)
	}

	var invalidRename pb.ProjectLabelRenameResult
	callInvalid("invalid-project-label-rename", "Rename", &pb.ProjectLabelRenameRequest{
		ProjectId: appCore.ProjectID(),
		LabelId:   created.Label.Id,
		Name:      " ",
	}, &invalidRename)
	if invalidRename.GetError().GetInvalidName().GetField() != "name" {
		t.Fatalf("invalid name error = %v", &invalidRename)
	}

	var invalidDelete pb.ProjectLabelDeleteResult
	callInvalid("invalid-project-label-delete", "Delete", &pb.ProjectLabelDeleteRequest{
		ProjectId: appCore.ProjectID(),
		LabelId:   "not-a-label-id",
	}, &invalidDelete)
	if invalidDelete.GetError().GetInvalidMutation().GetField() != "label_id" {
		t.Fatalf("invalid deletion error = %v", &invalidDelete)
	}
}
