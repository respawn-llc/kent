package transport

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"core/internal/testharness/postprocessfixture"
	"core/internal/testharness/requestfixture"
	"core/internal/testharness/testsetup"
	serverbootstrap "core/server/bootstrap"
	"core/server/core"
	"core/server/llm"
	"core/server/metadata"
	"core/server/runtimewire"
	"core/server/sessionstore"
	shelltool "core/server/tools/shell"
	"core/server/tools/shell/postprocess"
	remoteclient "core/shared/client"
	"core/shared/config"
	"core/shared/protoapi"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	connectionpb "core/shared/protoapi/gen/kent/api/connection"
	processpb "core/shared/protoapi/gen/kent/api/process"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sessionpb "core/shared/protoapi/gen/kent/api/session"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/textutil"
	"core/shared/worktreecontract"
)

func newGatewayTestServerForConfig(t *testing.T, cfg config.App, store *metadata.Store) (*core.Core, *httptest.Server) {
	return newGatewayTestServerForConfigOptions(t, cfg, store, core.Options{})
}

func newGatewayTestServerForConfigOptions(t *testing.T, cfg config.App, store *metadata.Store, options core.Options) (*core.Core, *httptest.Server) {
	t.Helper()
	cfg.Settings = testsetup.WriteProviderSettings(t, cfg.PersistenceRoot, cfg.Settings)
	authSupport := newGatewayTestAuthSupport(t, cfg.PersistenceRoot, true)
	background, err := serverbootstrap.BuildShellManager(cfg)
	if err != nil {
		t.Fatalf("BuildShellManager: %v", err)
	}
	t.Cleanup(func() { _ = background.Close() })
	appCore, err := core.NewWithContextOptions(context.Background(), cfg, authSupport, background, core.Options{
		MetadataStore: store, RuntimeClientFactory: options.RuntimeClientFactory,
		RootLease: options.RootLease, WorkspaceConfigLoadOptions: options.WorkspaceConfigLoadOptions,
	})
	if err != nil {
		t.Fatalf("core.NewWithContextOptions: %v", err)
	}
	t.Cleanup(func() { _ = appCore.Close() })
	gateway, err := NewGateway(appCore, gatewayTestIdentity())
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	server := httptest.NewServer(gateway.Handler())
	t.Cleanup(server.Close)
	return appCore, server
}

func resolveGatewayTestConfig(t *testing.T, workspace string) serverbootstrap.ConfigPlan {
	t.Helper()
	resolved, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspace})
	if err != nil {
		t.Fatalf("ResolveConfig: %v", err)
	}
	resolved.Config.Settings = testsetup.WriteProviderSettings(t, resolved.Config.PersistenceRoot, resolved.Config.Settings)
	return resolved
}

func registerGatewayTestBinding(t *testing.T, store *metadata.Store, cfg config.App) metadata.Binding {
	t.Helper()
	binding, err := store.RegisterWorkspaceBinding(t.Context(), cfg.WorkspaceRoot)
	if err != nil {
		t.Fatalf("RegisterBinding: %v", err)
	}
	return binding
}

type gatewaySelfRebindLLMClient struct {
	mu       sync.Mutex
	run      func() error
	requests int
}

func (c *gatewaySelfRebindLLMClient) Generate(context.Context, llm.Request, llm.StreamCallbacks) (llm.Response, error) {
	c.mu.Lock()
	c.requests++
	firstRequest := c.requests == 1
	run := c.run
	c.mu.Unlock()
	if firstRequest && run == nil {
		return llm.Response{}, errors.New("self-rebind callback is required")
	}
	if firstRequest {
		if err := run(); err != nil {
			return llm.Response{}, err
		}
	}
	return llm.Response{
		Assistant: llm.Message{
			Role:    llm.RoleAssistant,
			Content: textutil.Value("scheduled"),
			Phase:   textutil.Value(llm.MessagePhaseFinal),
		},
		Usage: llm.Usage{WindowTokens: 200000},
	}, nil
}

func (c *gatewaySelfRebindLLMClient) requestCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.requests
}

func (*gatewaySelfRebindLLMClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.InferProviderCapabilities("openai")
}

func (c *gatewaySelfRebindLLMClient) setRun(run func() error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.run = run
}

func TestGatewayProjectRemoteContinuesAfterActiveStepScheduledCrossProjectMove(t *testing.T) {
	home := t.TempDir()
	sourceWorkspace := t.TempDir()
	targetWorkspace := t.TempDir()
	t.Setenv("HOME", home)
	configureGatewayTestServerPort(t)

	sourceConfig := resolveGatewayTestConfig(t, sourceWorkspace)
	metadataStore := testsetup.OpenStore(t, sourceConfig.Config.PersistenceRoot)
	sourceBinding := registerGatewayTestBinding(t, metadataStore, sourceConfig.Config)
	targetConfig := resolveGatewayTestConfig(t, targetWorkspace)
	targetBinding := registerGatewayTestBinding(t, metadataStore, targetConfig.Config)

	modelClient := &gatewaySelfRebindLLMClient{}
	appCore, server := newGatewayTestServerForConfigOptions(t, sourceConfig.Config, metadataStore, core.Options{
		RuntimeClientFactory: runtimewire.RuntimeClientFactoryFunc(func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
			return modelClient, nil
		}),
	})
	movedSession := createGatewayAuthoritativeSession(t, appCore)
	activateGatewayController(t, appCore, movedSession.Meta().SessionID)
	foreignSession, err := session.Create(
		filepath.Join(targetConfig.Config.PersistenceRoot, "projects", targetBinding.ProjectID, "sessions"),
		"target",
		targetConfig.Config.WorkspaceRoot,
		sessioncontract.SessionCategoryMain,
		appCore.MetadataStore().AuthoritativeSessionStoreOptions()...,
	)
	if err != nil {
		t.Fatalf("session.Create foreign: %v", err)
	}
	if err := foreignSession.EnsureDurable(); err != nil {
		t.Fatalf("EnsureDurable foreign: %v", err)
	}

	remote, err := remoteclient.DialRemoteURLForProject(
		context.Background(),
		"ws"+server.URL[len("http"):],
		sourceBinding.ProjectID,
	)
	if err != nil {
		t.Fatalf("DialRemoteURLForProject: %v", err)
	}
	defer func() { _ = remote.Close() }()
	transcript, err := remote.SubscribeSessionTranscript(context.Background(), &transcriptpb.SubscribeRequest{
		SessionId: protoapi.SessionSelectorToProto(*movedSession.Identity().ShortID),
	})
	if err != nil {
		t.Fatalf("SubscribeSessionTranscript: %v", err)
	}
	defer func() { _ = transcript.Close() }()
	hydration, err := transcript.Next(context.Background())
	if err != nil {
		t.Fatalf("receive transcript hydration: %v", err)
	}
	if hydration.GetEvent().GetHydration() == nil {
		t.Fatalf("first transcript message = %v, want hydration", hydration)
	}

	modelClient.setRun(func() error {
		activeView, err := remote.GetSessionMainView(context.Background(), &sessionpb.MainViewRequest{
			SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: movedSession.Meta().SessionID}},
		})
		if err != nil {
			return err
		}
		active := activeView.MainView.Activity.ActiveStep
		if active == nil {
			return errors.New("originating Agent Step is required")
		}
		response, err := remote.RetargetSessionWorkspace(context.Background(), &sessionlaunchpb.SessionRetargetWorkspaceRequest{
			SessionId:     requestfixture.Selector(t, movedSession.Meta().SessionID),
			WorkspaceRoot: targetConfig.Config.WorkspaceRoot,
			ProjectId:     &targetBinding.ProjectID,
			Origin: &sessionlaunchpb.RuntimeStepOrigin{
				SessionId: movedSession.Meta().SessionID,
				StepId:    active.StepId,
			},
		})
		if err != nil {
			return err
		}
		if response.Scheduled == nil {
			return errors.New("active-step Session rebind completed synchronously")
		}
		acknowledgedView, err := remote.GetSessionMainView(context.Background(), &sessionpb.MainViewRequest{
			SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: movedSession.Meta().SessionID}},
		})
		if err != nil {
			return err
		}
		if got := acknowledgedView.MainView.Session.ExecutionTarget.GetWorkspaceId(); got != sourceBinding.WorkspaceID {
			return fmt.Errorf("acknowledged Session Workspace = %q, want source %q before Step boundary", got, sourceBinding.WorkspaceID)
		}
		return nil
	})
	submission, err := remote.SubmitUserTurn(context.Background(), &runtimepb.SubmitUserTurnRequest{QueueItemId: runtimeids.NewQueueItemID().String(), SessionId: movedSession.Meta().SessionID,
		Input: &runtimepb.UserTurnInput{Input: &runtimepb.UserTurnInput_Text{Text: "move this Session"}},
	})
	if err != nil {
		t.Fatalf("SubmitUserTurn with self-rebind: %v", err)
	}
	if submission.GetQueued() == nil {
		t.Fatalf("self-rebind submission result = %v, want queued", submission)
	}
	identityContext, cancelIdentity := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelIdentity()
	for {
		identityMessage, err := transcript.Next(identityContext)
		if err != nil {
			t.Fatalf("receive moved Session identity: %v", err)
		}
		identity := identityMessage.GetEvent().GetSessionIdentity()
		if identity == nil {
			continue
		}
		if identity.ExecutionTarget == nil || identity.ExecutionTarget.GetWorkspaceId() != targetBinding.WorkspaceID {
			t.Fatalf("moved Session identity = %#v, want target Workspace %q", identity, targetBinding.WorkspaceID)
		}
		break
	}

	const draft = "survives the handoff"
	if _, err := remote.PersistInputDraft(context.Background(), &sessionlaunchpb.SessionPersistInputDraftRequest{
		SessionId: movedSession.Meta().SessionID,
		Input:     draft,
	}); err != nil {
		t.Fatalf("PersistInputDraft after cross-Project move: %v", err)
	}
	if _, err := remote.PersistInputDraft(context.Background(), &sessionlaunchpb.SessionPersistInputDraftRequest{
		SessionId: foreignSession.Meta().SessionID,
		Input:     "must remain inaccessible",
	}); err == nil {
		t.Fatal("unrelated target-Project Session draft mutation unexpectedly allowed")
	}

	destination, found, err := remote.TakeSessionHandoff(
		context.Background(),
		movedSession.Meta().SessionID,
	)
	if err != nil {
		t.Fatalf("take Session handoff after move: %v", err)
	}
	if !found {
		t.Fatal("transcript subscription did not prepare a Session handoff")
	}
	if err := remote.Close(); err != nil {
		t.Fatalf("close source Project remote: %v", err)
	}
	defer func() { _ = destination.Close() }()
	binding, present := destination.ProjectBinding()
	if !present ||
		binding.ProjectID != targetBinding.ProjectID ||
		binding.WorkspaceID != targetBinding.WorkspaceID {
		t.Fatalf("reattached Session binding = %+v present=%t, want target binding", binding, present)
	}
	movedSessionID := movedSession.Meta().SessionID
	initialInput, err := destination.GetInitialInput(context.Background(), &sessionlaunchpb.SessionInitialInputRequest{
		SessionId: &movedSessionID,
	})
	if err != nil {
		t.Fatalf("GetInitialInput after reattach: %v", err)
	}
	if initialInput.Input != draft {
		t.Fatalf("reattached draft = %q, want %q", initialInput.Input, draft)
	}
	waitForGatewayCondition(t, "retained Runtime to finish its originating execution", func() bool {
		view, viewErr := destination.GetSessionMainView(context.Background(), &sessionpb.MainViewRequest{
			SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: movedSession.Meta().SessionID}},
		})
		return viewErr == nil && view.MainView.Activity.State == runtimepb.ActivityState_RUNTIME_ACTIVITY_REGISTERED_IDLE
	})
	if got := modelClient.requestCount(); got != 1 {
		t.Fatalf("provider requests after self-rebind = %d, want 1", got)
	}
}

func TestGatewaySessionReattachCapabilitySurvivesGatewayReplacement(t *testing.T) {
	home := t.TempDir()
	sourceWorkspace := t.TempDir()
	targetWorkspace := t.TempDir()
	t.Setenv("HOME", home)
	configureGatewayTestServerPort(t)

	sourceConfig := resolveGatewayTestConfig(t, sourceWorkspace)
	metadataStore := testsetup.OpenStore(t, sourceConfig.Config.PersistenceRoot)
	sourceBinding := registerGatewayTestBinding(t, metadataStore, sourceConfig.Config)
	targetConfig := resolveGatewayTestConfig(t, targetWorkspace)
	targetBinding := registerGatewayTestBinding(t, metadataStore, targetConfig.Config)
	appCore, _ := newGatewayTestServerForConfig(t, sourceConfig.Config, metadataStore)
	movedSession := createGatewayAuthoritativeSession(t, appCore)

	firstGateway, err := NewGateway(appCore, gatewayTestIdentity())
	if err != nil {
		t.Fatalf("NewGateway first: %v", err)
	}
	if movedSession.Identity().ShortID == nil {
		t.Fatal("fresh Session has no assigned number")
	}
	firstAttachment, err := invokeBinaryAttachSession(
		firstGateway,
		t.Context(),
		&connectionState{attachedProject: sourceBinding.ProjectID},
		&connectionpb.AttachSessionRequest{SessionId: protoapi.SessionSelectorToProto(*movedSession.Identity().ShortID)},
	)
	if err != nil {
		t.Fatalf("attach Session before move: %v", err)
	}
	capability := firstAttachment.GetSession().GetReattachCapability()

	if _, err := appCore.SessionLifecycleClient().RetargetSessionWorkspace(
		t.Context(), &sessionlaunchpb.SessionRetargetWorkspaceRequest{
			SessionId:     requestfixture.Selector(t, movedSession.Meta().SessionID),
			WorkspaceRoot: targetConfig.Config.WorkspaceRoot,
			ProjectId:     &targetBinding.ProjectID,
		},
	); err != nil {
		t.Fatalf("move Session: %v", err)
	}

	replacementGateway, err := NewGateway(appCore, gatewayTestIdentity())
	if err != nil {
		t.Fatalf("NewGateway replacement: %v", err)
	}
	attachment, err := invokeBinaryAttachSession(
		replacementGateway,
		t.Context(),
		&connectionState{attachedProject: sourceBinding.ProjectID},
		&connectionpb.AttachSessionRequest{
			SessionId:          protoapi.SessionSelectorToProto(movedSession.Identity().ID),
			ReattachCapability: &capability,
		},
	)
	if err != nil {
		t.Fatalf("reattach moved Session through replacement Gateway: %v", err)
	}
	if got := attachment.GetSession().GetProjectId(); got != targetBinding.ProjectID {
		t.Fatalf("reattached Project = %q, want %q", got, targetBinding.ProjectID)
	}
}

func TestGatewayRequiresExplicitWorkspaceSelectionForMultiWorkspaceProject(t *testing.T) {
	home := t.TempDir()
	workspaceA := t.TempDir()
	workspaceB := t.TempDir()
	t.Setenv("HOME", home)
	configureGatewayTestServerPort(t)

	resolvedA := resolveGatewayTestConfig(t, workspaceA)
	metadataStore := testsetup.OpenStore(t, resolvedA.Config.PersistenceRoot)
	bindingA := registerGatewayTestBinding(t, metadataStore, resolvedA.Config)
	bindingB, err := metadataStore.AttachWorkspaceToProject(context.Background(), bindingA.ProjectID, workspaceB)
	if err != nil {
		t.Fatalf("AttachWorkspaceToProject B: %v", err)
	}

	_, server := newGatewayTestServerForConfig(t, resolvedA.Config, metadataStore)

	conn := dialGateway(t, server)
	defer func() { _ = conn.Close() }()
	handshakeGateway(t, conn)
	attachResult := attachGatewayProject(t, conn, "attach-project", &connectionpb.AttachProjectRequest{ProjectId: bindingA.ProjectID})
	if attachResult.GetError() == nil {
		t.Fatalf("expected explicit workspace selection error, got %+v", attachResult)
	}

	attachResult = attachGatewayProject(t, conn, "attach-project-explicit", &connectionpb.AttachProjectRequest{
		ProjectId: bindingA.ProjectID,
		Workspace: &connectionpb.AttachProjectRequest_WorkspaceId{WorkspaceId: bindingB.WorkspaceID},
	})
	if attachResult.GetSuccess() == nil {
		t.Fatalf("explicit Project attachment failed: %+v", attachResult.GetError())
	}
	planResp := callGatewaySessionPlan(t, conn, "session-plan", gatewaySessionPlanRequest(t))
	target := gatewaySessionExecutionTarget(t, conn, "main-view-after-explicit-workspace", planResp.Plan.SessionId)
	if got, want := target.EffectiveWorkdir, bindingB.CanonicalRoot; got != want {
		t.Fatalf("planned execution workdir = %q, want %q", got, want)
	}
}

func TestGatewayAttachProjectResolvesSharedWorkspaceWithinProject(t *testing.T) {
	home := t.TempDir()
	workspaceA := t.TempDir()
	sharedWorkspace := t.TempDir()
	t.Setenv("HOME", home)
	configureGatewayTestServerPort(t)

	resolvedA := resolveGatewayTestConfig(t, workspaceA)
	metadataStore := testsetup.OpenStore(t, resolvedA.Config.PersistenceRoot)
	bindingA := registerGatewayTestBinding(t, metadataStore, resolvedA.Config)
	sharedA, err := metadataStore.AttachWorkspaceToProject(t.Context(), bindingA.ProjectID, sharedWorkspace)
	if err != nil {
		t.Fatalf("AttachWorkspaceToProject A: %v", err)
	}
	bindingB, err := metadataStore.CreateProjectForWorkspaceWithKey(t.Context(), sharedWorkspace, "Shared workspace", "")
	if err != nil {
		t.Fatalf("CreateProjectForWorkspace B: %v", err)
	}

	_, server := newGatewayTestServerForConfig(t, resolvedA.Config, metadataStore)
	conn := dialGateway(t, server)
	t.Cleanup(func() { _ = conn.Close() })
	handshakeGateway(t, conn)

	readMethod := chatsettingspb.File_kent_api_chat_settings_chat_settings_proto.Services().
		ByName("ChatSettingsService").Methods().ByName("Read")
	for _, selected := range []metadata.Binding{sharedA, bindingB} {
		attachment := attachGatewayProject(t, conn, "attach-shared-workspace", &connectionpb.AttachProjectRequest{
			ProjectId: selected.ProjectID,
			Workspace: &connectionpb.AttachProjectRequest_WorkspaceRoot{WorkspaceRoot: sharedWorkspace},
		})
		if success := attachment.GetSuccess(); success == nil ||
			success.GetProject().GetProjectId() != selected.ProjectID ||
			success.GetProject().GetWorkspaceId() != selected.WorkspaceID {
			t.Fatalf("AttachProject for %s = %+v, want its shared Workspace %s", selected.ProjectID, attachment, selected.WorkspaceID)
		}

		settings := &chatsettingspb.ReadResult{}
		callGatewayDescriptor(t, conn, "read-shared-workspace-settings", readMethod,
			&chatsettingspb.ReadRequest{Target: &chatsettingspb.ReadRequest_NewChat{
				NewChat: &chatsettingspb.NewChatTarget{ProjectId: selected.ProjectID, WorkspaceId: selected.WorkspaceID},
			}},
			settings,
		)
		if settings.GetSuccess().GetNewChat() == nil {
			t.Fatalf("New Chat settings for %s/%s = %+v", selected.ProjectID, selected.WorkspaceID, settings)
		}
	}
}

func TestGatewayAttachMissingNumericSessionOmitsUnknownUUID(t *testing.T) {
	fixture := newRoutePolicyFixture(t)
	shortID, err := runtimeids.NewSessionShortID(runtimeids.MaxSessionShortID)
	if err != nil {
		t.Fatal(err)
	}
	request := &connectionpb.AttachSessionRequest{SessionId: protoapi.SessionSelectorToProto(shortID)}
	state := &connectionState{attachedProject: fixture.bindingA.ProjectID}
	_, err = invokeBinaryAttachSession(fixture.gateway, t.Context(), state, request)
	if !errors.Is(err, sessioncontract.ErrSessionNotFound) {
		t.Fatalf("missing numeric attachment = %v", err)
	}
	if closeErr := fixture.appCore.MetadataStore().Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	failure, ok := binaryAttachSessionFailure(fixture.gateway, state, request, err).(*connectionpb.AttachSessionError)
	if !ok || failure.GetSessionNotFound() == nil || failure.GetSessionNotFound().SessionId != nil {
		t.Fatalf("missing numeric failure invented an identity: %v", failure)
	}
	if err := protoapi.Validate(failure); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayAttachSessionScopeDenialUsesUnavailableOutcome(t *testing.T) {
	fixture := newRoutePolicyFixture(t)
	sessionID, err := runtimeids.ParseSessionID(fixture.foreignSessionID)
	if err != nil {
		t.Fatal(err)
	}
	request := &connectionpb.AttachSessionRequest{SessionId: protoapi.SessionSelectorToProto(sessionID)}
	failure, ok := binaryAttachSessionFailure(
		fixture.gateway,
		&connectionState{attachedProject: fixture.bindingA.ProjectID},
		request,
		serverapi.WithSessionTarget(
			serverapi.CanonicalSessionTarget{ID: sessionID},
			sessionOutsideActiveProjectError{sessionID: sessionID.String()},
		),
	).(*connectionpb.AttachSessionError)
	if !ok || failure.Code != "session_not_found" ||
		failure.GetSessionNotFound().GetSessionId() != sessionID.String() {
		t.Fatalf("scope denial attachment outcome = %v, want unavailable Session outcome", failure)
	}
}

func TestGatewayAttachSessionClearsWorkspaceOverrideForLaterPlans(t *testing.T) {
	home := t.TempDir()
	workspaceA := t.TempDir()
	workspaceB := t.TempDir()
	t.Setenv("HOME", home)
	configureGatewayTestServerPort(t)

	resolvedB := resolveGatewayTestConfig(t, workspaceB)
	metadataStore := testsetup.OpenStore(t, resolvedB.Config.PersistenceRoot)
	bindingB := registerGatewayTestBinding(t, metadataStore, resolvedB.Config)
	resolvedA := resolveGatewayTestConfig(t, workspaceA)
	if _, err := metadataStore.AttachWorkspaceToProject(context.Background(), bindingB.ProjectID, resolvedA.Config.WorkspaceRoot); err != nil {
		t.Fatalf("AttachWorkspaceToProject: %v", err)
	}

	_, server := newGatewayTestServerForConfig(t, resolvedA.Config, metadataStore)

	storeB, err := session.Create(
		filepath.Join(filepath.Join(resolvedA.Config.PersistenceRoot, "projects"), bindingB.ProjectID, "sessions"),
		"workspace-b",
		resolvedB.Config.WorkspaceRoot, sessioncontract.SessionCategoryMain, metadataStore.AuthoritativeSessionStoreOptions()...,
	)
	if err != nil {
		t.Fatalf("session.Create workspace B: %v", err)
	}
	if err := storeB.EnsureDurable(); err != nil {
		t.Fatalf("EnsureDurable workspace B: %v", err)
	}

	conn := dialGateway(t, server)
	defer func() { _ = conn.Close() }()
	handshakeGateway(t, conn)
	attachResult := attachGatewayProject(t, conn, "attach-project", &connectionpb.AttachProjectRequest{
		ProjectId: bindingB.ProjectID,
		Workspace: &connectionpb.AttachProjectRequest_WorkspaceRoot{WorkspaceRoot: resolvedA.Config.WorkspaceRoot},
	})
	if attachResult.GetSuccess() == nil {
		t.Fatalf("Project attachment failed: %+v", attachResult.GetError())
	}
	if result := attachGatewaySession(t, conn, "attach-session", storeB.Meta().SessionID); result.GetSuccess() == nil {
		t.Fatalf("Session attachment failed: %+v", result.GetError())
	}

	planResp := callGatewaySessionPlan(t, conn, "session-plan", gatewaySessionPlanRequest(t))
	wantWorkspaceRoot, err := config.CanonicalWorkspaceRoot(resolvedB.Config.WorkspaceRoot)
	if err != nil {
		t.Fatalf("CanonicalWorkspaceRoot B: %v", err)
	}
	target := gatewaySessionExecutionTarget(t, conn, "main-view-after-attach-session", planResp.Plan.SessionId)
	if got, want := target.EffectiveWorkdir, wantWorkspaceRoot; got != want {
		t.Fatalf("planned execution workdir = %q, want %q", got, want)
	}
}

func TestGatewayScopesProcessListAndAllowsGlobalProcessAccess(t *testing.T) {
	home := t.TempDir()
	workspaceA := t.TempDir()
	workspaceB := t.TempDir()
	t.Setenv("HOME", home)
	configureGatewayTestServerPort(t)

	resolvedA := resolveGatewayTestConfig(t, workspaceA)
	metadataStore := testsetup.OpenStore(t, resolvedA.Config.PersistenceRoot)
	bindingA := registerGatewayTestBinding(t, metadataStore, resolvedA.Config)
	resolvedB := resolveGatewayTestConfig(t, workspaceB)
	bindingB := registerGatewayTestBinding(t, metadataStore, resolvedB.Config)

	appCore, server := newGatewayTestServerForConfig(t, resolvedA.Config, metadataStore)
	appCore.Background().SetMinimumExecToBgTime(time.Millisecond)

	storeA := createGatewayAuthoritativeSession(t, appCore)
	storeB, err := session.Create(
		filepath.Join(filepath.Join(resolvedB.Config.PersistenceRoot, "projects"), bindingB.ProjectID, "sessions"),
		"workspace-b",
		resolvedB.Config.WorkspaceRoot, sessioncontract.SessionCategoryMain, metadataStore.AuthoritativeSessionStoreOptions()...,
	)
	if err != nil {
		t.Fatalf("session.Create foreign: %v", err)
	}
	if err := storeB.EnsureDurable(); err != nil {
		t.Fatalf("EnsureDurable foreign: %v", err)
	}

	ownResult, err := appCore.Background().Start(context.Background(), shelltool.ExecRequest{
		OwnerSessionShortID: testsetup.ShellLogSessionShortID(t),
		Postprocessor:       postprocessfixture.NewRunner(t, postprocess.Settings{Mode: config.ShellPostprocessingModeBuiltin}),
		Command:             []string{"/bin/sh", "-lc", "printf own\\n; sleep 1"},
		DisplayCommand:      "printf own; sleep 1",
		OwnerSessionID:      storeA.Meta().SessionID,
		OwnerStepID:         "step-a",
		Workdir:             appCore.Config().WorkspaceRoot,
		YieldTime:           time.Millisecond,
	})
	if err != nil {
		t.Fatalf("start own process: %v", err)
	}
	foreignResult, err := appCore.Background().Start(context.Background(), shelltool.ExecRequest{
		OwnerSessionShortID: testsetup.ShellLogSessionShortID(t),
		Postprocessor:       postprocessfixture.NewRunner(t, postprocess.Settings{Mode: config.ShellPostprocessingModeBuiltin}),
		Command:             []string{"/bin/sh", "-lc", "printf foreign\\n; sleep 1"},
		DisplayCommand:      "printf foreign; sleep 1",
		OwnerSessionID:      storeB.Meta().SessionID,
		OwnerStepID:         "step-b",
		Workdir:             resolvedB.Config.WorkspaceRoot,
		YieldTime:           time.Millisecond,
	})
	if err != nil {
		t.Fatalf("start foreign process: %v", err)
	}

	remote, err := remoteclient.DialRemoteURLForProject(context.Background(), "ws"+server.URL[len("http"):], bindingA.ProjectID)
	if err != nil {
		t.Fatalf("DialRemoteURLForProject: %v", err)
	}
	defer func() { _ = remote.Close() }()

	listed, err := remote.ListProcesses(context.Background(), &processpb.ListRequest{
		ProjectId: bindingA.ProjectID,
	})
	if err != nil {
		t.Fatalf("ListProcesses: %v", err)
	}
	if len(listed.Processes) != 1 || listed.Processes[0].Id != ownResult.SessionID {
		t.Fatalf("expected only own project process, got %+v", listed.Processes)
	}
	unbound, err := remoteclient.DialRemoteURL(context.Background(), "ws"+server.URL[len("http"):])
	if err != nil {
		t.Fatalf("DialRemoteURL: %v", err)
	}
	defer func() { _ = unbound.Close() }()
	for name, client := range map[string]*remoteclient.Remote{"unbound": unbound, "unrelated Project": remote} {
		t.Run(name, func(t *testing.T) {
			got, err := client.GetProcess(context.Background(), &processpb.GetRequest{ProcessId: foreignResult.SessionID})
			if err != nil {
				t.Fatalf("GetProcess: %v", err)
			}
			if got.Process == nil || got.Process.Id != foreignResult.SessionID {
				t.Fatalf("GetProcess = %+v, want process %s", got, foreignResult.SessionID)
			}
			if _, err := client.GetInlineOutput(context.Background(), &processpb.InlineOutputRequest{ProcessId: foreignResult.SessionID, MaxChars: 128}); err != nil {
				t.Fatalf("GetInlineOutput: %v", err)
			}
			if _, err := client.GetProcess(context.Background(), &processpb.GetRequest{ProcessId: "unknown-process"}); err == nil {
				t.Fatal("GetProcess accepted an unknown process ID")
			}
			if _, err := client.GetInlineOutput(context.Background(), &processpb.InlineOutputRequest{ProcessId: "unknown-process", MaxChars: 128}); err == nil {
				t.Fatal("GetInlineOutput accepted an unknown process ID")
			}
		})
	}
	if _, err := remote.KillProcess(context.Background(), &processpb.KillRequest{ProcessId: foreignResult.SessionID}); err != nil {
		t.Fatalf("expected globally identified foreign process kill to succeed, got %v", err)
	}
	if _, err := remote.GetProcess(context.Background(), &processpb.GetRequest{ProcessId: ownResult.SessionID}); err != nil {
		t.Fatalf("expected own process get to succeed, got %v", err)
	}
	if bindingA.ProjectID == bindingB.ProjectID {
		t.Fatalf("expected distinct project ids, both=%q", bindingA.ProjectID)
	}
}

func TestGatewayProcessAccessWithoutProviderCredentials(t *testing.T) {
	appCore, server, _ := newGatewayTestServerWithAuth(t, false)
	appCore.Background().SetMinimumExecToBgTime(time.Millisecond)
	store := createGatewayAuthoritativeSession(t, appCore)
	started, err := appCore.Background().Start(context.Background(), shelltool.ExecRequest{
		OwnerSessionShortID: testsetup.ShellLogSessionShortID(t),
		Postprocessor:       postprocessfixture.NewRunner(t, postprocess.Settings{Mode: config.ShellPostprocessingModeBuiltin}),
		Command:             []string{"/bin/sh", "-lc", "sleep 1"},
		DisplayCommand:      "sleep 1",
		OwnerSessionID:      store.Meta().SessionID,
		Workdir:             appCore.Config().WorkspaceRoot,
		YieldTime:           time.Millisecond,
	})
	if err != nil {
		t.Fatalf("start process: %v", err)
	}
	remote, err := remoteclient.DialRemoteURL(context.Background(), "ws"+server.URL[len("http"):])
	if err != nil {
		t.Fatalf("DialRemoteURL: %v", err)
	}
	defer func() { _ = remote.Close() }()
	if _, err := remote.GetProcess(context.Background(), &processpb.GetRequest{ProcessId: started.SessionID}); err != nil {
		t.Fatalf("GetProcess before provider authentication: %v", err)
	}
	if _, err := remote.GetInlineOutput(context.Background(), &processpb.InlineOutputRequest{ProcessId: started.SessionID, MaxChars: 128}); err != nil {
		t.Fatalf("GetInlineOutput before provider authentication: %v", err)
	}
}

func TestGatewayRemoteResolveWorktreeCreateTarget(t *testing.T) {
	appCore, _ := newGatewayTestCoreWithStore(t, true, true, testsetup.OpenMemoryRecordStore, true, false)
	server := newGatewayHTTPTestServer(t, appCore)
	defer server.Close()

	store := createGatewayAuthoritativeSession(t, appCore)

	remote, err := remoteclient.DialRemoteURLForProject(context.Background(), "ws"+server.URL[len("http"):], appCore.ProjectID())
	if err != nil {
		t.Fatalf("DialRemote: %v", err)
	}
	defer func() { _ = remote.Close() }()

	resp, err := remote.ResolveWorktreeCreateTarget(context.Background(), &worktreepb.CreateTargetResolveRequest{
		Scope:  worktreecontract.SessionManagementScope(&sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}),
		Target: "HEAD",
	})
	if err != nil {
		t.Fatalf("ResolveWorktreeCreateTarget: %v", err)
	}
	if resp.Resolution.Kind != worktreepb.CreateTargetResolutionKind_WORKTREE_CREATE_TARGET_RESOLUTION_KIND_DETACHED_REF {
		t.Fatalf("resolution kind = %q, want detached_ref", resp.Resolution.Kind)
	}
	if strings.TrimSpace(resp.Resolution.GetResolvedRef()) == "" {
		t.Fatalf("expected resolved ref oid, got %+v", resp.Resolution)
	}
}

func initGatewayGitWorkspace(t *testing.T, workspaceRoot string) {
	t.Helper()
	runGatewayGit(t, workspaceRoot, "init", "-b", "main")
	readmePath := filepath.Join(workspaceRoot, "README.md")
	if err := os.WriteFile(readmePath, []byte("gateway test\n"), 0o644); err != nil {
		t.Fatalf("WriteFile README.md: %v", err)
	}
	runGatewayGit(t, workspaceRoot, "add", "README.md")
	runGatewayGit(t, workspaceRoot, "commit", "-m", "init")
}

func runGatewayGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = appendTestGitCommitIdentityEnv(sanitizeTestGitEnv(os.Environ()))
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	return string(output)
}
