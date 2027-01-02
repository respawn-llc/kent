package startup

import (
	"context"
	"core/internal/testharness/idfixture"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"core/internal/testharness/httpclient"
	"core/internal/testharness/testsetup"
	"core/internal/testharness/workflowfixture"
	"core/prompts"
	"core/server/authmanager"
	serverbootstrap "core/server/bootstrap"
	corepkg "core/server/core"
	"core/server/metadata"
	"core/server/onboardingservice"
	"core/server/sessionstore"
	"core/server/transport"
	"core/server/workflow"
	"core/server/workflowstore"
	"core/shared/client"
	"core/shared/config"
	protoapi "core/shared/protoapi"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	capabilitypb "core/shared/protoapi/gen/kent/api/capability"
	onboardingpb "core/shared/protoapi/gen/kent/api/onboarding"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	serverpb "core/shared/protoapi/gen/kent/api/server"
	sessionpb "core/shared/protoapi/gen/kent/api/session"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/protocol"
	"core/shared/proxyhttp"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/workflowcontract"

	proto "google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

func releaseServeTestPortForConfig(cfg config.App) {
	testsetup.ReleaseLoopbackPort(cfg.Settings.ServerHost, cfg.Settings.ServerPort)
}

func loadServeTestConfig(t *testing.T, request Request) config.App {
	t.Helper()
	if request.WorkspaceRoot == "" {
		cfg, err := config.LoadGlobal(request.LoadOptions)
		if err != nil {
			t.Fatalf("config.LoadGlobal: %v", err)
		}
		return cfg
	}
	cfg, err := config.Load(request.WorkspaceRoot, request.WorkspaceRoot, request.LoadOptions)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

func registerServeWorkspace(t *testing.T, workspace string) {
	t.Helper()
	configureServeTestServerPort(t)
	cfg := loadServeTestConfig(t, Request{WorkspaceRoot: workspace})
	settingsPath := cfg.Source.File(config.FileGlobal).Path
	if _, statErr := os.Stat(settingsPath); errors.Is(statErr, os.ErrNotExist) {
		if _, err := config.WriteSettingsFileForOnboardingWithOptionsAt(settingsPath, config.DefaultOnboardingSettings(), config.OnboardingWriteOptions{}); err != nil {
			t.Fatalf("write test settings: %v", err)
		}
	} else if statErr != nil {
		t.Fatalf("stat test settings: %v", statErr)
	}
}

func newServeWorkspace(t *testing.T) string {
	t.Helper()
	workspace := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	registerServeWorkspace(t, workspace)
	return workspace
}

func startServeTestServer(t *testing.T, request Request) *ServeServer {
	t.Helper()
	return newMemoryServeTestServer(t, request, nil)
}

func newMemoryServeTestServer(t *testing.T, request Request, store *metadata.Store) *ServeServer {
	t.Helper()
	req := serverbootstrap.Request(request)
	root, origin, err := config.ResolvePersistenceRootWithOrigin(req.LoadOptions.ConfigRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	lease, err := corepkg.AcquireRootLock(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })
	if err := serverbootstrap.ConvertProviderConfiguration(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	environment, err := serverbootstrap.LoadEnvironment(root)
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := config.ResolveServerProxy(root, environment.FileLookup)
	if err != nil {
		t.Fatal(err)
	}
	if err := proxyhttp.Configure(proxy); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadLeasedConfig(&req, root, origin)
	if err != nil {
		t.Fatal(err)
	}
	signInCtx, cancelSignIn := context.WithCancel(t.Context())
	t.Cleanup(cancelSignIn)
	authSupport, err := serverbootstrap.BuildAuthSupport(signInCtx, root, auth.NewFileStore(config.GlobalAuthConfigPath(cfg)), environment.Lookup, config.Loaders{})
	if err != nil {
		t.Fatal(err)
	}
	var server *ServeServer
	if cfg.Source.SettingsFileExists() {
		if store == nil {
			store = testsetup.OpenStore(t, cfg.PersistenceRoot)
		}
		testsetup.ProjectForWorkspace(t, store, cfg.WorkspaceRoot)

		appCore, err := startCore(t.Context(), cfg, authSupport, corepkg.Options{
			MetadataStore: store, RootLease: lease, WorkspaceConfigLoadOptions: req.LoadOptions,
		})
		if err != nil {
			t.Fatal(err)
		}
		server = &ServeServer{Core: appCore}
	} else {
		finalizer, err := onboarding.NewFinalizer(onboarding.Options{
			Baseline: cfg.Settings, BaselineSources: cfg.Source.Sources,
			PersistenceRoot: root, WorkspaceRoot: cfg.WorkspaceRoot,
			SettingsPath: cfg.Source.File(config.FileGlobal).Path, Connections: authSupport.Connections(),
		})
		if err != nil {
			t.Fatal(err)
		}
		deps := newStartupGatewayDependencies(t.Context(), cfg, req, authSupport, lease, finalizer)
		server = &ServeServer{deps: deps}
	}
	server.cancelSignIn = cancelSignIn
	t.Cleanup(func() { _ = server.Close() })
	return server
}

func TestConfiguredServerRetainsExclusiveRootOwnership(t *testing.T) {
	workspace := newServeWorkspace(t)
	request := Request{WorkspaceRoot: workspace, WorkspaceRootExplicit: true}
	first := startServeTestServer(t, request)

	cfg := loadServeTestConfig(t, request)
	assertGeneratedSkillsPublished(t, cfg.PersistenceRoot)
	competing, err := corepkg.AcquireRootLock(cfg.PersistenceRoot)
	if competing != nil {
		_ = competing.Close()
	}
	if !errors.Is(err, corepkg.ErrPersistenceRootBusy) {
		t.Fatalf("competing root ownership error = %v, want ErrPersistenceRootBusy", err)
	}
	if first.Core == nil {
		t.Fatal("first server lost its core after rejected second owner")
	}
}

func assertGeneratedSkillsPublished(t *testing.T, root string) {
	t.Helper()
	layout, err := prompts.GeneratedLayoutFor(root)
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(layout.GeneratedSkillsRoot); err != nil {
		t.Fatalf("expected startup to seed generated skills: %v", err)
	} else if len(entries) == 0 {
		t.Fatal("expected startup to seed at least one generated skill")
	}
}

func TestStartupConvertsOldSubscriptionAndRequiresSignIn(t *testing.T) {
	for _, access := range []string{"", "provider_override = \"openai\"\n"} {
		t.Run(access, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			configureServeTestServerPort(t)
			writeServeSettings(t, home, "model = \"gpt-6-sol\"\n"+access)
			root := filepath.Join(home, config.ConfigDirName)
			authPath := config.GlobalAuthConfigPath(config.App{PersistenceRoot: root})
			if err := os.WriteFile(authPath, []byte(`{"scope":"global","method":{"type":"oauth","oauth":{"access_token":"discarded-fixture"}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			server := startServeTestServer(t, Request{})
			cfg := loadServeTestConfig(t, Request{})
			connection, err := cfg.Settings.SelectedConnection()
			if err != nil || connection.Protocol != config.ConnectionChatGPT {
				t.Fatalf("converted subscription = %+v, %v", connection, err)
			}
			state, err := auth.NewFileStore(authPath).Load(context.Background())
			if err != nil || len(state.Connections) != 0 {
				t.Fatalf("old token survived cutover: %+v, %v", state, err)
			}
			id, err := cfg.Settings.Connection.ConcreteID()
			if err != nil {
				t.Fatal(err)
			}
			status, err := server.AuthBootstrapClient().GetBootstrapStatus(context.Background(), &authpb.GetBootstrapStatusRequest{Target: protoapi.ExistingConnectionTarget(*id)})
			if err != nil || status.AuthReady || status.Method != authpb.AuthMethod_AUTH_METHOD_OAUTH {
				t.Fatalf("subscription must be available for sign-in: %+v, %v", status, err)
			}
		})
	}
}

func TestProviderConversionFailureRetainsSelection(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.toml")
	authPath := config.GlobalAuthConfigPath(config.App{PersistenceRoot: root})
	body := `provider_override = "openai"`
	credentials := `{"scope":"global","method":{"type":"api_key","api_key":{"key":"discarded-fixture"}}}`
	for name, contents := range map[string]string{path: body, authPath: credentials} {
		if err := os.WriteFile(name, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	err := serverbootstrap.ConvertProviderConfiguration(t.Context(), root)
	if err == nil {
		t.Fatal("API-backed installation converted without an explicit reference")
	}
	for name, contents := range map[string]string{path: body, authPath: credentials} {
		after, err := os.ReadFile(name)
		if err != nil || string(after) != contents {
			t.Fatalf("failed conversion changed %s: %v", name, err)
		}
	}
}

func TestStartupOffersSetupAfterSettingsRemoved(t *testing.T) {
	workspace := newServeWorkspace(t)
	request := Request{WorkspaceRoot: workspace, WorkspaceRootExplicit: true}
	cfg := loadServeTestConfig(t, request)
	if err := os.Remove(cfg.Source.File(config.FileGlobal).Path); err != nil {
		t.Fatalf("remove settings: %v", err)
	}
	server := startServeTestServer(t, request)
	if server.Core != nil || server.deps == nil {
		t.Fatal("settings removal must reopen setup")
	}
}

func startServingTestServer(t *testing.T, server *ServeServer, cfg config.App) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		releaseServeTestPortForConfig(cfg)
		errCh <- server.Serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		if serveErr := <-errCh; !errors.Is(serveErr, context.Canceled) {
			t.Errorf("Serve error = %v, want context canceled", serveErr)
		}
	})
}

func waitForServeResponse(t *testing.T, httpClient *http.Client, url string) *http.Response {
	t.Helper()
	var response *http.Response
	var err error
	if !testsetup.Until(time.Now().Add(5*time.Second), 10*time.Millisecond, func() bool {
		response, err = httpClient.Get(url)
		return err == nil
	}) {
		t.Fatalf("GET %s: %v", url, err)
	}
	return response
}

func requireServeResponse(t *testing.T, httpClient *http.Client, url string, status int) *http.Response {
	t.Helper()
	response := waitForServeResponse(t, httpClient, url)
	if response.StatusCode != status {
		_ = response.Body.Close()
		t.Fatalf("%s status = %d, want %d", url, response.StatusCode, status)
	}
	return response
}

func configureServeTestServerPort(t *testing.T) {
	t.Helper()
	reservation := testsetup.ReserveLoopbackPort(t)
	t.Setenv("KENT_SERVER_HOST", "127.0.0.1")
	t.Setenv("KENT_SERVER_PORT", strconv.Itoa(reservation.Port))
}

func TestServeWaitsForContextCancellation(t *testing.T) {
	server := &ServeServer{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := server.Serve(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Serve error = %v, want context canceled", err)
	}
}

func TestServeShutdownDisconnectsEstablishedClients(t *testing.T) {
	workspace := newServeWorkspace(t)
	server := startServeTestServer(t, Request{WorkspaceRoot: workspace, WorkspaceRootExplicit: true})
	cfg := loadServeTestConfig(t, Request{WorkspaceRoot: workspace})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan error, 1)
	go func() {
		releaseServeTestPortForConfig(cfg)
		served <- server.Serve(ctx)
	}()
	response := waitForServeResponse(t, http.DefaultClient, config.ServerHTTPBaseURL(cfg)+protocol.HealthPath)
	_ = response.Body.Close()
	remote, err := client.DialRemote(t.Context(), client.WebSocketTarget(config.ServerRPCURL(cfg)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remote.Close() }()
	if _, err := remote.GetReadiness(t.Context(), &emptypb.Empty{}); err != nil {
		t.Fatalf("read readiness before shutdown: %v", err)
	}

	cancel()
	if err := <-served; !errors.Is(err, context.Canceled) {
		t.Fatalf("Serve error = %v, want context cancellation", err)
	}
	requestCtx, requestCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer requestCancel()
	_, err = remote.GetReadiness(requestCtx, &emptypb.Empty{})
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Fatalf("request waited for its own cancellation instead of observing shutdown: %v", err)
	}
	var networkError net.Error
	if !errors.Is(err, io.EOF) && !errors.As(err, &networkError) {
		t.Fatalf("request after shutdown = %v, want a disconnected transport", err)
	}
}

func TestAdmittedCurrentNodeSurvivesCoreReopen(t *testing.T) {
	workspace := newServeWorkspace(t)
	request := Request{WorkspaceRoot: workspace, WorkspaceRootExplicit: true}
	cfg := loadServeTestConfig(t, request)
	open := testsetup.StoreOpener(t, cfg.PersistenceRoot)
	server := newMemoryServeTestServer(t, request, open())
	taskID, currentNode := createAdmittedCurrentNodeForRecovery(t, server)
	if err := server.Close(); err != nil {
		t.Fatalf("close initial server: %v", err)
	}

	restarted := newMemoryServeTestServer(t, request, open())
	detail, err := restarted.WorkflowClient().GetWorkflowTask(context.Background(), &taskpb.GetRequest{TaskId: proto.String(taskID.String())})
	if err != nil {
		t.Fatalf("GetWorkflowTask after restart: %v", err)
	}
	if !detail.Task.Actions.CanResume || detail.Task.Actions.CanInterrupt {
		t.Fatalf("task actions after restart = %+v, want resumable and not interruptible", detail.Task.Actions)
	}
	store, err := workflowstore.New(restarted.MetadataStore(), workflowstore.WithRoleResolver(testsetup.QuestionsEnabled("coder")))
	if err != nil {
		t.Fatalf("workflowstore.New after restart: %v", err)
	}
	currentNodes, err := store.ListCurrentNodes(context.Background(), taskID)
	if err != nil {
		t.Fatalf("ListCurrentNodes after restart: %v", err)
	}
	if len(currentNodes) != 1 ||
		!currentNodes[0].Reference.Equal(currentNode) ||
		currentNodes[0].Scheduling == nil ||
		currentNodes[0].Scheduling.State != workflow.CurrentNodeSchedulingAdmitted ||
		currentNodes[0].Scheduling.Interruption != nil {
		t.Fatalf("current nodes after restart = %+v, want untouched admitted current node %v", currentNodes, currentNode)
	}
}

func createAdmittedCurrentNodeForRecovery(t *testing.T, server *ServeServer) (runtimeids.TaskID, workflow.CurrentNodeReference) {
	t.Helper()
	ctx := context.Background()
	client := server.WorkflowClient()
	created, err := client.CreateAndLinkWorkflowToProject(ctx, &pb.CreateAndLinkProjectRequest{
		Name:          "Restart recovery",
		ProjectId:     server.ProjectID(),
		DefaultPolicy: pb.ProjectLinkDefaultMode_WORKFLOW_PROJECT_LINK_DEFAULT_MODE_ALWAYS.Enum(),
	})
	if err != nil {
		t.Fatalf("CreateAndLinkWorkflowToProject: %v", err)
	}
	definition, err := client.GetWorkflow(ctx, &pb.GetRequest{WorkflowId: created.Workflow.Id})
	if err != nil {
		t.Fatalf("GetWorkflow: %v", err)
	}
	var startID, terminalID string
	for _, node := range definition.Definition.Nodes {
		switch node.Kind {
		case pb.NodeKind_WORKFLOW_NODE_KIND_START:
			startID = node.Id
		case pb.NodeKind_WORKFLOW_NODE_KIND_TERMINAL:
			terminalID = node.Id
		}
	}
	if startID == "" || terminalID == "" {
		t.Fatalf("default workflow nodes = %+v", definition.Definition.Nodes)
	}
	agentID := runtimeids.NewGraphEntityID()
	startGroupID := runtimeids.NewGraphEntityID()
	doneGroupID := runtimeids.NewGraphEntityID()
	graph := protoapi.WorkflowGraphDraftFromDefinition(definition.Definition)
	graph.Nodes = append(graph.Nodes, &pb.GraphDraftNode{
		Id: agentID, Key: "agent", Kind: pb.NodeKind_WORKFLOW_NODE_KIND_AGENT, DisplayName: "Agent", SubagentRole: proto.String("coder"),
	})
	graph.TransitionGroups = append(graph.TransitionGroups, &pb.GraphDraftTransitionGroup{Id: startGroupID, SourceNodeId: startID, TransitionId: "start", DisplayName: "Start"}, &pb.GraphDraftTransitionGroup{Id: doneGroupID, SourceNodeId: agentID, TransitionId: "done", DisplayName: "Done"})
	graph.Edges = append(graph.Edges, &pb.GraphDraftEdge{Id: runtimeids.NewGraphEntityID(), TransitionGroupId: startGroupID, Key: "start", TargetNodeId: agentID, AssigneeSelection: pb.AssigneeSelection_WORKFLOW_ASSIGNEE_SELECTION_CONFIGURED, ThinkingSelection: pb.ThinkingSelection_WORKFLOW_THINKING_SELECTION_CONFIGURED, ContextMode: pb.ContextMode_WORKFLOW_CONTEXT_MODE_NEW_SESSION, PromptTemplate: "Perform the work.", ContextSource: &pb.GraphDraftContextSource{Kind: pb.ContextSourceKind_WORKFLOW_CONTEXT_SOURCE_KIND_IMMEDIATE_SOURCE}}, &pb.GraphDraftEdge{Id: runtimeids.NewGraphEntityID(), TransitionGroupId: doneGroupID, Key: "done", TargetNodeId: terminalID, AssigneeSelection: pb.AssigneeSelection_WORKFLOW_ASSIGNEE_SELECTION_CONFIGURED, ThinkingSelection: pb.ThinkingSelection_WORKFLOW_THINKING_SELECTION_CONFIGURED, ContextMode: pb.ContextMode_WORKFLOW_CONTEXT_MODE_NEW_SESSION, ContextSource: &pb.GraphDraftContextSource{Kind: pb.ContextSourceKind_WORKFLOW_CONTEXT_SOURCE_KIND_IMMEDIATE_SOURCE}})
	saved, err := client.SaveWorkflowGraph(ctx, &pb.GraphSaveRequest{
		WorkflowId: created.Workflow.Id, ExpectedVersion: definition.Definition.Workflow.Version, Graph: graph,
	})
	if err != nil || !saved.Saved {
		t.Fatalf("SaveWorkflowGraph recovery fixture = %+v, err = %v", saved, err)
	}
	workflowID, err := runtimeids.ParseWorkflowID(created.Workflow.Id)
	if err != nil {
		t.Fatal(err)
	}
	task, err := client.CreateWorkflowTask(ctx, &taskpb.CreateRequest{
		ProjectId:  server.ProjectID(),
		WorkflowId: proto.String(workflowID.String()),
		Title:      "Recover admitted current node",
	})
	if err != nil {
		t.Fatalf("CreateWorkflowTask: %v", err)
	}
	store, err := workflowstore.New(server.MetadataStore(), workflowstore.WithRoleResolver(testsetup.QuestionsEnabled("coder")))
	if err != nil {
		t.Fatalf("workflowstore.New: %v", err)
	}
	target, err := store.GetTaskExecutionTargetContext(ctx, idfixture.ParseTaskID(task.Summary.Id))
	if err != nil {
		t.Fatal(err)
	}
	plan, err := store.PlanTaskStart(ctx, idfixture.ParseTaskID(task.Summary.Id), &workflowstore.ExecutionTargetCandidate{
		Snapshot: workflowstore.ExecutionTargetSnapshot{Mode: workflowcontract.ExecutionTargetModeNone, Provenance: workflowstore.ExecutionTargetProvenanceResolved},
		Root:     workflowstore.ExecutionRoot{SourceWorkspaceID: target.SourceWorkspaceID, SourceWorkspaceRoot: target.SourceWorkspaceRoot},
	})
	if err != nil {
		t.Fatal(err)
	}
	started, err := store.CommitTaskStart(ctx, plan, workflowfixture.PrepareCurrentNodeSessions(t, ctx, server.MetadataStore(), plan.StartContexts()))
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	if len(started.Mutation.Created) != 1 {
		t.Fatalf("StartTask created current nodes = %+v, want one", started.Mutation.Created)
	}
	currentNode := started.Mutation.Created[0].Reference
	return idfixture.ParseTaskID(task.Summary.Id), currentNode
}

func TestServeRequiresContext(t *testing.T) {
	server := &ServeServer{}
	if err := server.Serve(nil); err == nil || !errors.Is(err, errContextRequired) {
		t.Fatalf("Serve error = %v, want missing context error", err)
	}
}

func TestServeExposesConfiguredHealthEndpoints(t *testing.T) {
	workspace := newServeWorkspace(t)
	server := startServeTestServer(t, Request{WorkspaceRoot: workspace, WorkspaceRootExplicit: true})
	cfg := loadServeTestConfig(t, Request{WorkspaceRoot: workspace})
	startServingTestServer(t, server, cfg)

	healthResp := requireServeResponse(t, http.DefaultClient, config.ServerHTTPBaseURL(cfg)+protocol.HealthPath, http.StatusOK)
	defer func() { _ = healthResp.Body.Close() }()
	readyResp := requireServeResponse(t, http.DefaultClient, config.ServerHTTPBaseURL(cfg)+protocol.ReadinessPath, http.StatusOK)
	defer func() { _ = readyResp.Body.Close() }()

}

func TestServerMuxStreamsViewedImageOriginal(t *testing.T) {
	workspace := newServeWorkspace(t)
	server := startServeTestServer(t, Request{WorkspaceRoot: workspace, WorkspaceRootExplicit: true})
	cfg := loadServeTestConfig(t, Request{WorkspaceRoot: workspace})
	metadataStore := server.MetadataStore()
	imageSession, err := session.Create(
		filepath.Join(cfg.PersistenceRoot, "projects", server.ProjectID(), "sessions"),
		filepath.Base(workspace),
		workspace,
		sessioncontract.SessionCategoryMain,
		metadataStore.AuthoritativeSessionStoreOptions()...,
	)
	if err != nil {
		t.Fatalf("create image Session: %v", err)
	}
	if err := imageSession.EnsureDurable(); err != nil {
		t.Fatalf("persist image Session: %v", err)
	}

	const imageSize = (10 << 20) + 1
	imagePath := filepath.Join(workspace, "large.png")
	imageFile, err := os.Create(imagePath)
	if err != nil {
		t.Fatalf("create large original: %v", err)
	}
	if err := imageFile.Truncate(imageSize); err != nil {
		_ = imageFile.Close()
		t.Fatalf("size large original: %v", err)
	}
	if err := imageFile.Close(); err != nil {
		t.Fatalf("close large original: %v", err)
	}

	gateway, err := transport.NewGateway(server.Core, newServerIdentity(cfg))
	if err != nil {
		t.Fatalf("create Gateway: %v", err)
	}
	imageServer := httptest.NewServer(buildServerMux(server.Core.ServerStatusClient(), newServerIdentity(cfg), gateway))
	t.Cleanup(imageServer.Close)

	unrelatedResponse, err := http.Get(imageServer.URL + "/unrelated")
	if err != nil {
		t.Fatalf("request unrelated listener path: %v", err)
	}
	_ = unrelatedResponse.Body.Close()
	if unrelatedResponse.StatusCode != http.StatusNotFound {
		t.Fatalf("unrelated listener path status = %d, want %d", unrelatedResponse.StatusCode, http.StatusNotFound)
	}

	remote, err := client.DialRemoteForProject(
		context.Background(),
		client.WebSocketTarget(httpclient.WebSocketURL(t, imageServer.URL+protocol.RPCPath)),
		server.ProjectID(),
	)
	if err != nil {
		t.Fatalf("connect to Gateway: %v", err)
	}
	defer func() { _ = remote.Close() }()

	source, err := remote.ResolveViewedImageOriginalSource(context.Background(), &sessionpb.ViewedImageOriginalSourceRequest{
		SessionId: imageSession.Meta().SessionID,
		Path:      "large.png",
	})
	if err != nil {
		t.Fatalf("resolve viewed image source: %v", err)
	}
	imageURL := imageServer.URL + source.Url

	response, err := http.Get(imageURL)
	if err != nil {
		t.Fatalf("request viewed image original: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		t.Fatalf("image response status = %d, want %d", response.StatusCode, http.StatusOK)
	}
	if response.ContentLength != imageSize {
		_ = response.Body.Close()
		t.Fatalf("image response length = %d, want %d", response.ContentLength, imageSize)
	}
	if response.Header.Get("Last-Modified") == "" {
		_ = response.Body.Close()
		t.Fatal("image response omitted Last-Modified")
	}
	if response.Header.Get("Cache-Control") != "private" {
		_ = response.Body.Close()
		t.Fatalf("image cache policy = %q, want private", response.Header.Get("Cache-Control"))
	}

	sink := &zeroOnlySink{}
	if copied, err := io.CopyN(sink, response.Body, 32<<10); err != nil || copied != 32<<10 {
		_ = response.Body.Close()
		t.Fatalf("consume initial image response segment: copied=%d error=%v", copied, err)
	}
	if _, err := io.Copy(sink, response.Body); err != nil {
		_ = response.Body.Close()
		t.Fatalf("consume streamed image response: %v", err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatalf("close image response: %v", err)
	}
	if sink.size != imageSize {
		t.Fatalf("streamed image size = %d, want %d", sink.size, imageSize)
	}

	rangeRequest, err := http.NewRequest(http.MethodGet, imageURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	rangeRequest.Header.Set("Range", "bytes=3-6")
	rangeResponse, err := http.DefaultClient.Do(rangeRequest)
	if err != nil {
		t.Fatalf("request image range: %v", err)
	}
	rangeBody, readErr := io.ReadAll(rangeResponse.Body)
	_ = rangeResponse.Body.Close()
	if readErr != nil {
		t.Fatalf("read image range: %v", readErr)
	}
	if rangeResponse.StatusCode != http.StatusPartialContent ||
		rangeResponse.Header.Get("Content-Range") != "bytes 3-6/10485761" ||
		len(rangeBody) != 4 {
		t.Fatalf("image range response = status %d, range %q, body size %d",
			rangeResponse.StatusCode, rangeResponse.Header.Get("Content-Range"), len(rangeBody))
	}

	conditionalRequest, err := http.NewRequest(http.MethodGet, imageURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	conditionalRequest.Header.Set("If-Modified-Since", response.Header.Get("Last-Modified"))
	conditionalResponse, err := http.DefaultClient.Do(conditionalRequest)
	if err != nil {
		t.Fatalf("request conditional image response: %v", err)
	}
	_ = conditionalResponse.Body.Close()
	if conditionalResponse.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional image status = %d, want %d", conditionalResponse.StatusCode, http.StatusNotModified)
	}
}

type zeroOnlySink struct {
	size int64
}

func (s *zeroOnlySink) Write(data []byte) (int, error) {
	for _, value := range data {
		if value != 0 {
			return 0, errors.New("streamed sparse image contains nonzero data")
		}
	}
	s.size += int64(len(data))
	return len(data), nil
}

func TestServeExposesDerivedLocalUnixSocketAndCleansStalePath(t *testing.T) {
	workspace := newServeWorkspace(t)
	server := startServeTestServer(t, Request{WorkspaceRoot: workspace, WorkspaceRootExplicit: true})
	cfg := loadServeTestConfig(t, Request{WorkspaceRoot: workspace})
	socketPath, ok, err := config.ServerLocalRPCSocketPath(cfg.PersistenceRoot)
	if err != nil {
		t.Fatalf("ServerLocalRPCSocketPath: %v", err)
	}
	if !ok {
		t.Skip("local unix sockets unsupported on this platform")
	}
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o755); err != nil {
		t.Fatalf("MkdirAll socket dir: %v", err)
	}
	staleListener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen stale unix socket: %v", err)
	}
	if err := staleListener.Close(); err != nil {
		t.Fatalf("close stale unix socket: %v", err)
	}

	startServingTestServer(t, server, cfg)

	deadline := time.Now().Add(5 * time.Second)
	var socketErr error
	if !testsetup.Until(deadline, 10*time.Millisecond, func() bool {
		_, socketErr = os.Stat(socketPath)
		return socketErr == nil
	}) {
		t.Fatalf("unix socket path did not appear: %v", socketErr)
	}
	var dialErr error
	if !testsetup.Until(deadline, 10*time.Millisecond, func() bool {
		var conn net.Conn
		conn, dialErr = net.DialTimeout("unix", socketPath, 100*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			return true
		}
		return false
	}) {
		t.Fatalf("unix socket path did not become dialable: %v", dialErr)
	}

	var localRemote *client.Remote
	if !testsetup.Until(deadline, 10*time.Millisecond, func() bool {
		localRemote, err = client.DialRemote(context.Background(), client.ConfiguredTarget(cfg.Connection()))
		return err == nil
	}) {
		t.Fatalf("DialRemote: %v", err)
	}
	if localRemote.Identity().ServerID == "" {
		t.Fatal("expected configured remote identity")
	}
	_ = localRemote.Close()

}

func TestServeDegradesToTCPWhenDerivedLocalSocketFails(t *testing.T) {
	workspace := newServeWorkspace(t)

	originalLocalSocketListener := localSocketListener
	localSocketListener = func(config.App) (net.Listener, bool, error) {
		return nil, false, errors.New("uds setup failed")
	}
	t.Cleanup(func() { localSocketListener = originalLocalSocketListener })

	server := startServeTestServer(t, Request{WorkspaceRoot: workspace, WorkspaceRootExplicit: true})
	cfg := loadServeTestConfig(t, Request{WorkspaceRoot: workspace})
	startServingTestServer(t, server, cfg)
	healthURL := config.ServerHTTPBaseURL(cfg) + protocol.HealthPath
	_ = requireServeResponse(t, http.DefaultClient, healthURL, http.StatusOK).Body.Close()

	tcpRemote, err := client.DialRemote(context.Background(), client.WebSocketTarget(config.ServerRPCURL(cfg)))
	if err != nil {
		t.Fatalf("DialRemote TCP: %v", err)
	}
	_ = tcpRemote.Close()
}

func TestServeStartsUnauthenticatedAndReportsBootstrapReadiness(t *testing.T) {
	workspace := newServeWorkspace(t)
	writeServeSettings(t, os.Getenv("HOME"), `
connection = "subscription"
[connections.subscription]
protocol = "chatgpt-codex"
`)
	server := startServeTestServer(t,
		Request{WorkspaceRoot: workspace, WorkspaceRootExplicit: true})

	cfg := loadServeTestConfig(t, Request{WorkspaceRoot: workspace})
	startServingTestServer(t, server, cfg)
	healthURL := config.ServerHTTPBaseURL(cfg) + protocol.HealthPath
	readyURL := config.ServerHTTPBaseURL(cfg) + protocol.ReadinessPath
	healthResp := requireServeResponse(t, http.DefaultClient, healthURL, http.StatusOK)
	defer func() { _ = healthResp.Body.Close() }()
	var healthBody map[string]any
	if err := json.NewDecoder(healthResp.Body).Decode(&healthBody); err != nil {
		t.Fatalf("decode health body: %v", err)
	}
	readyResp := requireServeResponse(t, http.DefaultClient, readyURL, http.StatusOK)
	defer func() { _ = readyResp.Body.Close() }()
	var readyBody map[string]any
	if err := json.NewDecoder(readyResp.Body).Decode(&readyBody); err != nil {
		t.Fatalf("decode ready body: %v", err)
	}
	if readyBody["ready"] != true {
		t.Fatalf("unexpected readiness payload: %+v", readyBody)
	}

}

func TestServeReadinessDoesNotRequireAuthForNonFirstPartyProvider(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("HOME", home)
	writeServeSettings(t, home, `
model = "gpt-6-sol"
connection = "local"
[connections.local]
protocol = "responses"
endpoint = "http://127.0.0.1:11434/v1"
`)
	configureServeTestServerPort(t)
	server := startServeTestServer(t,
		Request{WorkspaceRoot: workspace, WorkspaceRootExplicit: true})

	cfg := loadServeTestConfig(t, Request{WorkspaceRoot: workspace})
	startServingTestServer(t, server, cfg)

	readyURL := config.ServerHTTPBaseURL(cfg) + protocol.ReadinessPath
	client := &http.Client{Timeout: time.Second}
	resp := requireServeResponse(t, client, readyURL, http.StatusOK)
	defer func() { _ = resp.Body.Close() }()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode readiness body: %v", err)
	}
	if body["ready"] != true {
		t.Fatalf("readiness body = %+v, want ready without credentials", body)
	}
}

func TestMissingConfigServeStartsBootstrapSurfaceBeforeAuthReady(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("HOME", home)
	configureServeTestServerPort(t)

	server := startServeTestServer(t, Request{WorkspaceRoot: workspace, WorkspaceRootExplicit: true})
	if server.Core != nil || server.deps == nil {
		t.Fatal("expected missing-config serve startup surface without configured core")
	}
	cfg := loadServeTestConfig(t, Request{WorkspaceRoot: workspace})
	startServingTestServer(t, server, cfg)
	healthResp := waitForServeResponse(t, http.DefaultClient, config.ServerHTTPBaseURL(cfg)+protocol.HealthPath)
	_ = healthResp.Body.Close()
	remote, err := client.DialRemote(context.Background(), client.ConfiguredTarget(cfg.Connection()))
	if err != nil {
		t.Fatalf("DialRemote: %v", err)
	}
	defer func() { _ = remote.Close() }()
	if _, err := remote.GetFacts(context.Background(), &capabilitypb.GetFactsRequest{}); err == nil {
		t.Fatal("provider capability facts require a selected connection")
	}
	readinessResponse, err := server.deps.ServerStatusClient().GetReadiness(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetReadiness: %v", err)
	}
	readiness := readinessResponse.Readiness
	if readiness.Ready || len(readiness.Causes) == 0 {
		t.Fatalf("readiness = %+v, want not ready with onboarding cause", readiness)
	}
	cause := readiness.Causes[0]
	if cause.Code != serverapi.ErrServerNotReadyOnboardingRequired.Code() ||
		cause.Severity != serverpb.ReadinessSeverity_READINESS_SEVERITY_ERROR ||
		cause.Summary != nil ||
		cause.NextAction != nil {
		t.Fatalf("unexpected onboarding readiness cause: %+v", cause)
	}
	update, err := server.deps.ServerStatusClient().GetUpdateStatus(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetUpdateStatus before activation: %v", err)
	}
	if update.Status.GetCheckUnavailable() == nil {
		t.Fatalf("GetUpdateStatus before activation = %+v, want check unavailable", update.Status)
	}
	if _, statErr := os.Stat(filepath.Join(home, config.ConfigDirName, "config.toml")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("settings file should remain absent before finalize, stat err=%v", statErr)
	}
}

func TestStartupUsesConfigThatAppearsBeforeRootLock(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("HOME", home)
	configureServeTestServerPort(t)
	loadCfg := loadServeTestConfig(t, Request{WorkspaceRoot: workspace})
	if _, err := config.WriteSettingsFileForOnboardingWithOptionsAt(loadCfg.Source.File(config.FileGlobal).Path, config.DefaultOnboardingSettings(), config.OnboardingWriteOptions{}); err != nil {
		t.Fatalf("write settings: %v", err)
	}

	server := startServeTestServer(t, Request{WorkspaceRoot: workspace, WorkspaceRootExplicit: true})
	if server.Core == nil {
		t.Fatal("configuration present before startup must activate Core")
	}
}

func TestConfiguredRemoteGetsServerReadinessWhenAuthMissing(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("HOME", home)
	writeServeSettings(t, home, `
model = "gpt-6-sol"
connection = "subscription"

[connections.subscription]
protocol = "chatgpt-codex"

[subagents.coder]
model = "coder-model"

[subagents.blocked]
agent_callable = false
model = "blocked-model"
`)

	registerServeWorkspace(t, workspace)

	server := startServeTestServer(t,
		Request{WorkspaceRoot: workspace, WorkspaceRootExplicit: true})

	cfg := loadServeTestConfig(t, Request{WorkspaceRoot: workspace})
	startServingTestServer(t, server, cfg)
	healthURL := config.ServerHTTPBaseURL(cfg) + protocol.HealthPath
	healthResp := waitForServeResponse(t, http.DefaultClient, healthURL)
	_ = healthResp.Body.Close()

	remote, err := client.DialRemote(context.Background(), client.ConfiguredTarget(cfg.Connection()))
	if err != nil {
		t.Fatalf("DialRemote: %v", err)
	}
	defer func() { _ = remote.Close() }()

	readinessResponse, err := remote.GetReadiness(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetReadiness: %v", err)
	}
	readiness := readinessResponse.Readiness
	if !readiness.Ready {
		t.Fatalf("working server is not ready: %+v", readiness)
	}
	if readiness.ProtocolVersion != protocol.Version {
		t.Fatalf("readiness protocol = %q, want %q", readiness.ProtocolVersion, protocol.Version)
	}
	if len(readiness.Causes) != 0 {
		t.Fatalf("unexpected provider-based readiness causes: %+v", readiness.Causes)
	}
	assertReadinessRoles(t, readiness.SubagentRoles, []string{"default", "fast", "blocked", "coder"})
}

func startDeferredOnboarding(t *testing.T) *ServeServer {
	t.Helper()
	workspace := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	configureServeTestServerPort(t)

	server := startServeTestServer(t, Request{WorkspaceRoot: workspace, WorkspaceRootExplicit: true})
	if server.Core != nil || server.deps == nil {
		t.Fatal("expected missing-config serve startup surface")
	}
	if _, err := server.deps.ConnectionManagementClient().ConfigureConnection(t.Context(), &authpb.ConfigureConnectionRequest{Change: &authpb.ConfigureConnectionRequest_PendingSetup{
		PendingSetup: &authpb.ConnectionDefinition{Id: "local", Protocol: authpb.ConnectionProtocol_CONNECTION_PROTOCOL_RESPONSES, Endpoint: proto.String("http://localhost:1234/v1")},
	}}); err != nil {
		t.Fatal(err)
	}
	return server
}

func dialDeferredOnboarding(t *testing.T, server *ServeServer) *client.Remote {
	t.Helper()
	startServingTestServer(t, server, server.listenConfig())
	_ = requireServeResponse(t, http.DefaultClient, config.ServerHTTPBaseURL(server.listenConfig())+protocol.HealthPath, http.StatusOK).Body.Close()
	remote, err := client.DialRemote(t.Context(), client.ConfiguredTarget(server.listenConfig().Connection()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remote.Close() })
	return remote
}

func TestMissingConfigFinalizePublishesGeneratedSkillsAndActivatesCore(t *testing.T) {
	server := startDeferredOnboarding(t)
	remote := dialDeferredOnboarding(t, server)
	request := &projectpb.ProjectListRequest{Limit: 1}
	if _, err := remote.ListProjects(t.Context(), request); !errors.Is(err, serverapi.ErrServerNotReadyOnboardingRequired) {
		t.Fatalf("Project list before onboarding: %v", err)
	}
	layout, err := prompts.GeneratedLayoutFor(server.listenConfig().PersistenceRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(layout.GeneratedSkillsRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("generated skills before onboarding: %v, want not found", err)
	}
	if _, err := remote.Finalize(t.Context(), &onboardingpb.FinalizeRequest{}); err != nil {
		t.Fatal(err)
	}
	assertGeneratedSkillsPublished(t, server.listenConfig().PersistenceRoot)
	if _, err := remote.ListProjects(t.Context(), request); err != nil {
		t.Fatalf("Project list after onboarding on the same connection: %v", err)
	}
}

func TestMissingConfigFinalizeActivationFailureIsTypedAndRetryConflicts(t *testing.T) {
	server := startDeferredOnboarding(t)
	layout, err := prompts.GeneratedLayoutFor(server.listenConfig().PersistenceRoot)
	if err != nil {
		t.Fatal(err)
	}
	// An empty generated tree needs recovery. A file at the recovery
	// directory blocks that operation even when tests run as root.
	if err := os.Mkdir(layout.GeneratedRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layout.RecoveryRoot, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	remote := dialDeferredOnboarding(t, server)
	_, err = remote.Finalize(t.Context(), &onboardingpb.FinalizeRequest{})
	if !errors.Is(err, serverapi.ErrServerNotReadyActivationFailed) {
		t.Fatalf("finalize error = %v, want activation_failed", err)
	}
	var readyErr *serverapi.ServerNotReadyError
	if !errors.As(err, &readyErr) {
		t.Fatalf("finalize error = %T %v, want ServerNotReadyError", err, err)
	}
	var pathErr *os.PathError
	_, activation := server.deps.ActiveCore()
	if !errors.As(activation, &pathErr) || pathErr.Path != layout.RecoveryRoot {
		t.Fatalf("activation cause = %v, want generated recovery path error at %s", activation, layout.RecoveryRoot)
	}
	details := readyErr.Details
	if !details.OnboardingCompleted || details.SettingsPath == nil || *details.SettingsPath == "" || details.Diagnostic == nil || *details.Diagnostic == "" {
		t.Fatalf("activation details = %+v", details)
	}
	_, gated := remote.ListProjects(t.Context(), &projectpb.ProjectListRequest{Limit: 1})
	var later *serverapi.ServerNotReadyError
	if !errors.As(gated, &later) || later.Details.Reason != readyErr.Details.Reason {
		t.Fatalf("request after activation failure: %v", gated)
	}
	saved := later.Details
	if !saved.OnboardingCompleted || saved.SettingsPath == nil || *saved.SettingsPath != *details.SettingsPath {
		t.Fatalf("activation lost saved settings: %+v", saved)
	}
	if _, statErr := os.Stat(server.listenConfig().Source.File(config.FileGlobal).Path); statErr != nil {
		t.Fatalf("config should remain written after activation failure: %v", statErr)
	}
	competingLease, competingErr := corepkg.AcquireRootLock(server.listenConfig().PersistenceRoot)
	if competingLease != nil {
		_ = competingLease.Close()
	}
	if !errors.Is(competingErr, corepkg.ErrPersistenceRootBusy) {
		t.Fatalf("root ownership after activation failure = %v, want ErrPersistenceRootBusy", competingErr)
	}
	readinessResponse, statusErr := server.deps.ServerStatusClient().GetReadiness(context.Background(), &emptypb.Empty{})
	if statusErr != nil {
		t.Fatalf("GetReadiness after activation failure: %v", statusErr)
	}
	readiness := readinessResponse.Readiness
	if readiness.Ready || len(readiness.Causes) == 0 || readiness.Causes[0].DiagnosticId == nil || *readiness.Causes[0].DiagnosticId == "" {
		t.Fatalf("readiness response after activation failure = %+v", readiness)
	}
	_, retryErr := remote.Finalize(t.Context(), &onboardingpb.FinalizeRequest{})
	if !errors.Is(retryErr, serverapi.ErrOnboardingFinalizeConfigAlreadyExists) {
		t.Fatalf("retry error = %v, want config_already_exists", retryErr)
	}
}

func TestInitialConfigLoadUsesLeasedRootAfterEnvironmentChange(t *testing.T) {
	t.Setenv(config.PersistenceRootEnvName, t.TempDir())
	root, origin, err := config.ResolvePersistenceRootWithOrigin("")
	if err != nil {
		t.Fatal(err)
	}
	lease, err := corepkg.AcquireRootLock(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Close() }()
	other := t.TempDir()
	t.Setenv(config.PersistenceRootEnvName, other)
	req := serverbootstrap.Request{}
	cfg, err := loadLeasedConfig(&req, root, origin)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PersistenceRoot != root || cfg.Source.Sources["persistence_root"].Kind != config.SourceEnv {
		t.Fatal("initial config lost the leased root or its environment source")
	}
	if files, err := os.ReadDir(other); err != nil || len(files) != 0 {
		t.Fatalf("unexpected startup writes outside leased root: %v, %v", files, err)
	}
}

func TestActivationDoesNotPublishSkillsOutsideLeasedRoot(t *testing.T) {
	server := startDeferredOnboarding(t)
	startup := server.listenConfig()
	other := t.TempDir()
	t.Setenv(config.PersistenceRootEnvName, other)
	layout, err := prompts.GeneratedLayoutFor(other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.deps.OnboardingFinalizeClient().Finalize(t.Context(), &onboardingpb.FinalizeRequest{}); err != nil {
		t.Fatalf("finalize: %v (cause: %v)", err, errors.Unwrap(err))
	}
	active := server.listenConfig()
	if active.PersistenceRoot != startup.PersistenceRoot || active.Source.Sources["persistence_root"].Kind != startup.Source.Sources["persistence_root"].Kind {
		t.Fatal("activation changed the server's persistence root or its source")
	}
	assertGeneratedSkillsPublished(t, startup.PersistenceRoot)
	if _, err := os.Stat(layout.GeneratedSkillsRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("generated support outside leased root: %v", err)
	}
}

type finalizeServiceFunc func(context.Context, *onboardingpb.FinalizeRequest) (*onboardingpb.FinalizeSuccess, error)

func (f finalizeServiceFunc) Finalize(ctx context.Context, req *onboardingpb.FinalizeRequest) (*onboardingpb.FinalizeSuccess, error) {
	return f(ctx, req)
}

func TestStartupFinalizeActivationUsesServerOwnedContext(t *testing.T) {
	requestCtx, cancel := context.WithCancel(context.Background())
	cancel()
	activationCtxCanceled := true
	service := startupFinalizeService{
		service: finalizeServiceFunc(func(context.Context, *onboardingpb.FinalizeRequest) (*onboardingpb.FinalizeSuccess, error) {
			return &onboardingpb.FinalizeSuccess{SettingsPath: "/tmp/config.toml"}, nil
		}),
		activationContext: context.Background(),
		activate: func(ctx context.Context, _ *onboardingpb.FinalizeSuccess) error {
			activationCtxCanceled = ctx.Err() != nil
			return nil
		},
	}
	if _, err := service.Finalize(requestCtx, &onboardingpb.FinalizeRequest{}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if activationCtxCanceled {
		t.Fatal("activation used canceled request context")
	}
}

func writeServeSettings(t *testing.T, home string, contents string) {
	t.Helper()
	settingsDir := filepath.Join(home, config.ConfigDirName)
	if err := os.MkdirAll(settingsDir, 0o755); err != nil {
		t.Fatalf("create settings dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(settingsDir, "config.toml"), []byte(contents), 0o644); err != nil {
		t.Fatalf("write settings: %v", err)
	}
}

func assertReadinessRoles(t *testing.T, roles []*serverpb.SubagentRoleSummary, want []string) {
	t.Helper()
	got := make([]string, 0, len(roles))
	for _, role := range roles {
		got = append(got, role.Name)
	}
	if len(got) != len(want) {
		t.Fatalf("subagent roles = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("subagent roles = %+v, want %+v", got, want)
		}
	}
}

func TestServeFailsWhenConfiguredPortIsOccupied(t *testing.T) {
	workspace := newServeWorkspace(t)
	server := startServeTestServer(t, Request{WorkspaceRoot: workspace, WorkspaceRootExplicit: true})
	cfg := loadServeTestConfig(t, Request{WorkspaceRoot: workspace})
	releaseServeTestPortForConfig(cfg)
	listener, err := net.Listen("tcp", net.JoinHostPort(cfg.Settings.ServerHost, strconv.Itoa(cfg.Settings.ServerPort)))
	if err != nil {
		t.Fatalf("occupy configured port: %v", err)
	}
	defer func() { _ = listener.Close() }()
	if err := server.Serve(context.Background()); err == nil {
		t.Fatal("expected serve to fail when configured port is occupied")
	}
}
