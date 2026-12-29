package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"core/internal/testharness/requestfixture"
	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/authmanager"
	serverbootstrap "core/server/bootstrap"
	"core/server/llm"
	"core/server/metadata"
	"core/server/runtimewire"
	"core/server/sessionstore"
	"core/shared/apicontract"
	"core/shared/config"
	"core/shared/protoapi"
	chatpb "core/shared/protoapi/gen/kent/api/chat"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"
	"core/shared/textutil"
)

type chatCommandModel struct {
	sessionID string
	client    *chatSettingsBoundaryLLMClient
}

func newChatCommandCore(t *testing.T, clientError error) (*Core, config.App, metadata.Binding, <-chan chatCommandModel) {
	t.Helper()
	resolved, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{
		WorkspaceRoot: t.TempDir(), LoadOptions: config.LoadOptions{ConfigRoot: t.TempDir()},
	})
	if err != nil {
		t.Fatal(err)
	}
	metadataStore := testsetup.OpenMemoryRecordStore(t, resolved.Config.PersistenceRoot)
	resolved.Config.Settings = testsetup.ProviderSettings(resolved.Config.Settings)
	binding := testsetup.ProjectForWorkspace(t, metadataStore, resolved.Config.WorkspaceRoot)

	models := make(chan chatCommandModel, 8)
	app := openCoreTestApp(t, resolved.Config, auth.EmptyState(), Options{
		MetadataStore: metadataStore,
		RuntimeClientFactory: func(_ context.Context, request runtimewire.RuntimeClientRequest) (llm.Client, error) {
			if clientError != nil {
				return nil, clientError
			}
			model := newChatSettingsBoundaryLLMClient()
			if request.Purpose != runtimewire.RuntimeClientPurposeMain {
				model.unblock()
				return model, nil
			}
			models <- chatCommandModel{sessionID: request.SessionID, client: model}
			return model, nil
		},
	}, testsetup.StaticConfigLoaders(resolved.Config))
	t.Cleanup(func() {
		for {
			select {
			case model := <-models:
				model.client.unblock()
			default:
				return
			}
		}
	})
	return app, resolved.Config, binding, models
}

func awaitChatCommandModel(t *testing.T, models <-chan chatCommandModel) chatCommandModel {
	t.Helper()
	select {
	case model := <-models:
		t.Cleanup(model.client.unblock)
		select {
		case <-model.client.started:
			return model
		case <-time.After(5 * time.Second):
			t.Fatal("command did not reach the selected Session model")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("command did not open a Runtime")
	}
	return chatCommandModel{}
}

func TestNewChatUsesSelectedProjectWhenWorkspacePathIsShared(t *testing.T) {
	app, _, first, _ := newChatCommandCore(t, nil)
	workspace := t.TempDir()
	attached, err := app.MetadataStore().AttachWorkspaceToProject(t.Context(), first.ProjectID, workspace)
	if err != nil {
		t.Fatal(err)
	}
	second, err := app.MetadataStore().CreateProjectForWorkspaceWithKey(t.Context(), workspace, "Second", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, binding := range []metadata.Binding{attached, second} {
		t.Run(binding.ProjectID, func(t *testing.T) {
			enabled := true
			result, err := app.ChatMutationClient().Steer(t.Context(), &chatpb.SteerRequest{
				QueueItemId: runtimeids.NewQueueItemID().String(),
				Target: &chatpb.ChatTarget{Target: &chatpb.ChatTarget_NewChat{NewChat: &chatpb.NewChatTarget{
					ProjectId: binding.ProjectID, WorkspaceId: binding.WorkspaceID,
					InitialSettings: &chatsettingspb.InitialChatSettings{
						AgentRole: "default", Supervisor: chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_OFF,
						QuestionsEnabled: &enabled, AutoCompactionEnabled: &enabled,
					},
				}}},
				Activation: chatCommandActivation("prompt:missing", "/prompt:missing"),
			})
			if err != nil {
				t.Fatal(err)
			}
			id := result.GetSession().GetSessionId()
			projectID, err := app.MetadataStore().ResolveSessionProjectID(t.Context(), id)
			if err != nil || projectID != binding.ProjectID {
				t.Fatalf("Session Project = %q, error = %v, want %q", projectID, err, binding.ProjectID)
			}
			execution, err := app.MetadataStore().ResolveSessionExecutionTarget(t.Context(), id)
			if err != nil || execution.GetWorkspaceId() != binding.WorkspaceID {
				t.Fatalf("Session Workspace = %v, error = %v, want %q", execution, err, binding.WorkspaceID)
			}
		})
	}
}

func chatCommandTarget(id string) *chatpb.ChatTarget {
	return &chatpb.ChatTarget{Target: &chatpb.ChatTarget_Session{Session: &chatpb.ExistingSessionRequestTarget{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: id}}}}}
}

func chatCommandActivation(identity, token string) *chatpb.Activation {
	return &chatpb.Activation{Input: &chatpb.Activation_Command{Command: &chatpb.CommandInvocation{
		CatalogIdentity: identity, Token: token, SeparatorWhitespace: " ", Arguments: "src",
	}}}
}

func newChatCommandTarget(t *testing.T, app *Core, projectID, workspaceID string) *chatpb.ChatTarget {
	t.Helper()
	settings, err := app.ChatSettingsClient().ReadChatSettings(t.Context(), &chatsettingspb.ReadRequest{
		Target: &chatsettingspb.ReadRequest_NewChat{NewChat: &chatsettingspb.NewChatTarget{
			ProjectId: projectID, WorkspaceId: workspaceID,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	catalog := settings.GetNewChat()
	for _, choice := range catalog.Choices {
		if choice.Agent.Role == catalog.InitialAgentRole {
			return &chatpb.ChatTarget{Target: &chatpb.ChatTarget_NewChat{NewChat: &chatpb.NewChatTarget{
				ProjectId: projectID, WorkspaceId: workspaceID, InitialSettings: choice.Baseline,
			}}}
		}
	}
	t.Fatal("initial Agent is missing from catalog")
	return nil
}

func requireChatSessionCount(t *testing.T, app *Core, projectID string, want int) {
	t.Helper()
	page, err := app.MetadataStore().ListSessionPage(t.Context(), projectID, sessioncontract.SessionCategoryMain, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Sessions) != want {
		t.Fatalf("Session count = %d, want %d", len(page.Sessions), want)
	}
}

func TestNewChatTextInputCreatesOneSessionAndAcceptsAction(t *testing.T) {
	for _, queued := range []bool{false, true} {
		name := "Send"
		if queued {
			name = "Queue"
		}
		t.Run(name, func(t *testing.T) {
			app, _, binding, models := newChatCommandCore(t, nil)
			target := newChatCommandTarget(t, app, binding.ProjectID, binding.WorkspaceID)
			activation := &chatpb.Activation{Input: &chatpb.Activation_Text{Text: "first text"}}
			var result *chatpb.InputMutationSuccess
			var err error
			if queued {
				result, err = app.ChatMutationClient().Queue(t.Context(), &chatpb.QueueRequest{Target: target, Activation: activation, QueueItemId: runtimeids.NewQueueItemID().String()})
			} else {
				result, err = app.ChatMutationClient().Steer(t.Context(), &chatpb.SteerRequest{Target: target, Activation: activation, QueueItemId: runtimeids.NewQueueItemID().String()})
			}
			if err != nil || result.GetAccepted() == nil {
				t.Fatalf("first Send = %v, %v", result, err)
			}
			model := awaitChatCommandModel(t, models)
			if model.sessionID != result.Session.SessionId {
				t.Fatalf("action ran in %s, created %s", model.sessionID, result.Session.SessionId)
			}
			requireChatSessionCount(t, app, binding.ProjectID, 1)
		})
	}
}

func TestNewChatGoalSetCreatesOneSessionAndAcceptsAction(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		name := "completed"
		if stopped {
			name = "stopped"
		}
		t.Run(name, func(t *testing.T) {
			testNewChatGoalSet(t, stopped)
		})
	}
}

func testNewChatGoalSet(t *testing.T, stopped bool) {
	t.Helper()
	app, _, binding, models := newChatCommandCore(t, nil)
	result, err := app.ChatMutationClient().SetGoal(t.Context(), &runtimepb.GoalSetRequest{
		Target:    newChatCommandTarget(t, app, binding.ProjectID, binding.WorkspaceID),
		Objective: "finish the task", Actor: "user",
		ExecutionPolicy:   runtimepb.GoalExecutionPolicy_GOAL_EXECUTION_POLICY_START_OR_CONTINUE,
		InitialInputDraft: textutil.Value("unsent text"),
	})
	if err != nil || result.GetMutation() == nil {
		t.Fatalf("first Goal Set = %v, %v", result, err)
	}
	model := awaitChatCommandModel(t, models)
	if model.sessionID != result.Session.SessionId {
		t.Fatalf("Goal ran in %s, created %s", model.sessionID, result.Session.SessionId)
	}
	requireChatSessionCount(t, app, binding.ProjectID, 1)
	record, err := app.MetadataStore().ResolvePersistedSession(t.Context(), result.Session.SessionId)
	if err != nil {
		t.Fatal(err)
	}
	if record.Meta.InputDraft != "unsent text" {
		t.Fatalf("Goal Set lost unsent draft: %q", record.Meta.InputDraft)
	}

	id, err := runtimeids.ParseSessionID(result.Session.SessionId)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus := func(want projectpb.SessionStatus) {
		t.Helper()
		requireCatalogSessionStatus(t, app, binding.ProjectID, id.String(), projectpb.SessionCategory_SESSION_CATEGORY_MAIN, want)
	}
	assertStatus(projectpb.SessionStatus_SESSION_STATUS_WORKING)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var handle *runtime.LiveRunWaitHandle
	authority := app.runtimeAuthority
	if err := authority.WithCurrentRuntime(ctx, id, func(ctx context.Context, engine *runtime.Engine) error {
		var captureErr error
		handle, captureErr = engine.CaptureActiveRunResult()
		return captureErr
	}); err != nil {
		t.Fatalf("capture started Goal execution result: %v", err)
	}
	wantRun, wantCatalog := runtime.RunStatusCompleted, projectpb.SessionStatus_SESSION_STATUS_IDLE
	if stopped {
		wantRun, wantCatalog = runtime.RunStatusInterrupted, projectpb.SessionStatus_SESSION_STATUS_STOPPED
		response, err := app.RuntimeLiveControlClient().LiveStop(ctx, &runtimepb.LiveStopRequest{
			SessionId: protoapi.SessionSelectorToProto(id),
		})
		if err != nil || response.GetStatus() != runtimepb.LiveStopStatus_RUNTIME_LIVE_STOP_STATUS_STOPPED {
			t.Fatalf("stop running Goal: %v, %v", response, err)
		}
	} else {
		response, err := app.RuntimeControlClient().CompleteGoal(ctx, &runtimepb.GoalMutationRequest{
			SessionId: protoapi.SessionSelectorToProto(id), Actor: "user",
		})
		if err != nil || response.GetGoal() == nil {
			t.Fatalf("complete active Goal: %v, %v", response, err)
		}
		model.client.unblock()
	}
	terminal, terminalErr := handle.Wait(t.Context())
	if terminal.Status != wantRun || stopped && terminalErr == nil ||
		!stopped && terminalErr != nil && !errors.Is(terminalErr, runtime.ErrLiveRunNoFinalAnswer) {
		t.Fatalf("actual Goal Live Execution result = %v, %v; want %v", terminal.Status, terminalErr, wantRun)
	}
	assertStatus(wantCatalog)
}

func createPausedGoalSession(t *testing.T, app *Core, cfg config.App, projectID string) (*runtimepb.GoalMutationRequest, session.GoalState) {
	t.Helper()
	store := createCoreSettingsSession(t, app, cfg, projectID)
	if _, _, err := store.SetGoal("finish the task", session.GoalActorUser); err != nil {
		t.Fatal(err)
	}
	goal, _, _, err := store.SetGoalStatus(session.GoalStatusPaused, session.GoalActorUser)
	if err != nil {
		t.Fatal(err)
	}
	return &runtimepb.GoalMutationRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID), Actor: "user",
	}, goal
}

func TestResumePausedGoalStartsTurnInDormantSession(t *testing.T) {
	app, cfg, binding, models := newChatCommandCore(t, nil)
	request, goal := createPausedGoalSession(t, app, cfg, binding.ProjectID)
	response, err := app.RuntimeControlClient().ResumeGoal(t.Context(), request)
	if err != nil || response.GetGoal().GetId() != goal.ID || response.GetGoal().GetStatus() != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE {
		t.Fatalf("resume = %v, %v", response, err)
	}
	model := awaitChatCommandModel(t, models)
	if model.sessionID != request.SessionId.GetSessionId() {
		t.Fatalf("goal started in %s, want %v", model.sessionID, request.SessionId)
	}
}

func TestResumePausedGoalKeepsGoalPausedOnRuntimeOpenFailure(t *testing.T) {
	failure := errors.New("model client unavailable")
	app, cfg, binding, _ := newChatCommandCore(t, failure)
	request, goal := createPausedGoalSession(t, app, cfg, binding.ProjectID)
	if _, err := app.RuntimeControlClient().ResumeGoal(t.Context(), request); !errors.Is(err, failure) {
		t.Fatalf("resume error = %v, want %v", err, failure)
	}
	response, err := app.RuntimeControlClient().ShowGoal(t.Context(), &runtimepb.GoalShowRequest{SessionId: request.SessionId})
	if err != nil || response.GetGoal().GetId() != goal.ID || response.GetGoal().GetStatus() != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_PAUSED {
		t.Fatalf("goal after failed resume = %v, %v", response, err)
	}
}

func TestNewChatCompactionRetainsCreatedSessionOnOrdinaryRejection(t *testing.T) {
	app, _, binding, _ := newChatCommandCore(t, nil)
	result, err := app.ChatMutationClient().Compact(t.Context(), &chatpb.CompactRequest{
		Target:     newChatCommandTarget(t, app, binding.ProjectID, binding.WorkspaceID),
		Invocation: &chatpb.CompactionInvocation{Token: "/compact"},
	})
	if err != nil || result.GetSession() == nil || result.GetNotAccepted().GetTooSoon() == nil {
		t.Fatalf("first compaction = %v, %v", result, err)
	}
	record, err := app.MetadataStore().ResolvePersistedSession(t.Context(), result.Session.SessionId)
	if err != nil {
		t.Fatal(err)
	}
	if record.Meta.ModelRequestCount != 0 {
		t.Fatalf("ineligible compaction made %d model requests", record.Meta.ModelRequestCount)
	}
	requireChatSessionCount(t, app, binding.ProjectID, 1)
}

func TestNewChatTargetFailureReturnsCreatedSessionWithoutReplay(t *testing.T) {
	app, _, binding, _ := newChatCommandCore(t, nil)
	target := newChatCommandTarget(t, app, binding.ProjectID, binding.WorkspaceID)
	target.GetNewChat().Name = textutil.Value("future name")
	target.GetNewChat().WorktreeSelector = textutil.Value("unavailable-worktree")
	result, err := app.ChatMutationClient().Steer(t.Context(), &chatpb.SteerRequest{
		QueueItemId: runtimeids.NewQueueItemID().String(),
		Target:      target,
		Activation:  &chatpb.Activation{Input: &chatpb.Activation_Text{Text: "retained draft"}},
	})
	if err != nil || result.GetNotAccepted() == nil {
		t.Fatalf("target failure = %v, %v", result, err)
	}
	record, err := app.MetadataStore().ResolvePersistedSession(t.Context(), result.Session.SessionId)
	if err != nil {
		t.Fatal(err)
	}
	if record.Meta.Name == nil || *record.Meta.Name != "future name" || record.Meta.InputDraft != "retained draft" ||
		record.Meta.ModelRequestCount != 0 {
		t.Fatalf("known failure lost creation inputs or started inference: %+v", record.Meta)
	}
	requireChatSessionCount(t, app, binding.ProjectID, 1)
}

func TestChatReviewQueueCreatesChildAndLeavesParentRunning(t *testing.T) {
	app, cfg, binding, models := newChatCommandCore(t, nil)
	source := createCoreSettingsSession(t, app, cfg, binding.ProjectID)
	id := source.Meta().SessionID
	parentResult, err := app.ChatMutationClient().Steer(t.Context(), &chatpb.SteerRequest{QueueItemId: runtimeids.NewQueueItemID().String(), Target: chatCommandTarget(id), Activation: &chatpb.Activation{Input: &chatpb.Activation_Text{Text: "parent work"}}})
	if err != nil || parentResult.GetAccepted() == nil {
		t.Fatalf("parent acceptance = %v, %v", parentResult, err)
	}
	parent := awaitChatCommandModel(t, models)
	result, err := app.ChatMutationClient().Queue(t.Context(), &chatpb.QueueRequest{QueueItemId: runtimeids.NewQueueItemID().String(), Target: chatCommandTarget(id), Activation: chatCommandActivation("prompt:review", "/review")})
	if err != nil || result.GetAccepted() == nil {
		t.Fatalf("review acceptance = %v, %v", result, err)
	}
	childID := result.GetSession().GetSessionId()
	if childID == id {
		t.Fatal("busy review was admitted to its parent instead of a fresh child")
	}
	child := awaitChatCommandModel(t, models)
	if child.sessionID != childID || parent.sessionID != id {
		t.Fatalf("selected runtime = %s, want child %s", child.sessionID, childID)
	}
	record, err := session.ResolvePersistedSessionRecord(t.Context(), app.MetadataStore(), childID)
	if err != nil {
		t.Fatal(err)
	}
	parentID, err := runtimeids.ParseSessionID(id)
	if err != nil {
		t.Fatal(err)
	}
	if record.Meta.PreviousSessionID == nil || *record.Meta.PreviousSessionID != parentID {
		t.Fatalf("child previous Session = %v", record.Meta.PreviousSessionID)
	}
	activity, err := app.runtimeRegistry.RuntimeReadModelFeedSnapshot(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if !protoapi.RuntimeActivityActiveForControl(activity.GetActivity()) {
		t.Fatal("parent stopped when child command started")
	}
}

func TestChatBuiltinsSelectNewFreshAndEstablishedSessions(t *testing.T) {
	for _, test := range []struct {
		name, identity, token string
		newChat, established  bool
	}{
		{name: "review canonical New Chat", identity: "prompt:review", token: "/prompt:review", newChat: true},
		{name: "init alias idle fresh", identity: "prompt:init", token: "/init"},
		{name: "init canonical established", identity: "prompt:init", token: "/prompt:init", established: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			app, cfg, binding, models := newChatCommandCore(t, nil)
			source := createCoreSettingsSession(t, app, cfg, binding.ProjectID)
			id := source.Meta().SessionID
			target := chatCommandTarget(id)
			if test.established {
				log, err := source.MaterializeEventLog()
				if err != nil {
					t.Fatal(err)
				}
				text := "earlier conversation"
				if _, _, err := log.BorrowTranscriptWriter().AppendRecord(nil, session.MessageRecord{Role: session.MessageRoleUser, Content: &text}); err != nil {
					t.Fatal(err)
				}
			}
			if test.newChat {
				enabled := true
				target = &chatpb.ChatTarget{Target: &chatpb.ChatTarget_NewChat{NewChat: &chatpb.NewChatTarget{
					ProjectId: binding.ProjectID, WorkspaceId: binding.WorkspaceID,
					InitialSettings: &chatsettingspb.InitialChatSettings{AgentRole: "default", Supervisor: chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_OFF, QuestionsEnabled: &enabled, AutoCompactionEnabled: &enabled},
				}}}
			}
			result, err := app.ChatMutationClient().Steer(t.Context(), &chatpb.SteerRequest{QueueItemId: runtimeids.NewQueueItemID().String(), Target: target, Activation: chatCommandActivation(test.identity, test.token)})
			if err != nil || result.GetAccepted() == nil {
				t.Fatalf("command result = %v, %v", result, err)
			}
			selected := result.GetSession().GetSessionId()
			if (selected != id) != (test.newChat || test.established) {
				t.Fatalf("selected Session = %s, source = %s", selected, id)
			}
			model := awaitChatCommandModel(t, models)
			if model.sessionID != selected {
				t.Fatalf("executing Session = %s, want %s", model.sessionID, selected)
			}
			record, err := session.ResolvePersistedSessionRecord(t.Context(), app.MetadataStore(), selected)
			if err != nil {
				t.Fatal(err)
			}
			if test.established {
				if record.Meta.PreviousSessionID == nil || record.Meta.PreviousSessionID.String() != id {
					t.Fatalf("previous Session = %v, want %s", record.Meta.PreviousSessionID, id)
				}
			} else if record.Meta.PreviousSessionID != nil {
				t.Fatalf("unexpected child: %v", record.Meta.PreviousSessionID)
			}
		})
	}
}

func TestChatFileCommandRetainsSessionAndRequestedAdmission(t *testing.T) {
	app, cfg, binding, models := newChatCommandCore(t, nil)
	writeCorePromptFixture(t, cfg.WorkspaceRoot, "file", "file prompt $ARGUMENTS")
	source := createCoreSettingsSession(t, app, cfg, binding.ProjectID)
	id := source.Meta().SessionID
	activation := chatCommandActivation("prompt:file", "/prompt:file")
	result, err := app.ChatMutationClient().Steer(t.Context(), &chatpb.SteerRequest{QueueItemId: runtimeids.NewQueueItemID().String(), Target: chatCommandTarget(id), Activation: activation})
	if err != nil || result.GetAccepted() == nil || result.GetSession().GetSessionId() != id {
		t.Fatalf("idle file Send = %v, %v", result, err)
	}
	awaitChatCommandModel(t, models)
	pendingService := app.RuntimeControlClient().(apicontract.RuntimePendingWorkService)
	for _, queue := range []bool{false, true} {
		wantLane := runtimepb.PendingWorkLane_PENDING_WORK_LANE_STEER
		if queue {
			result, err = app.ChatMutationClient().Queue(t.Context(), &chatpb.QueueRequest{QueueItemId: runtimeids.NewQueueItemID().String(), Target: chatCommandTarget(id), Activation: activation})
			wantLane = runtimepb.PendingWorkLane_PENDING_WORK_LANE_QUEUE
		} else {
			result, err = app.ChatMutationClient().Steer(t.Context(), &chatpb.SteerRequest{QueueItemId: runtimeids.NewQueueItemID().String(), Target: chatCommandTarget(id), Activation: activation})
		}
		if err != nil || result.GetAccepted() == nil || result.GetSession().GetSessionId() != id {
			t.Fatalf("busy file submission = %v, %v", result, err)
		}
		pending, err := pendingService.ListPendingWork(t.Context(), &runtimepb.ListPendingWorkRequest{SessionId: id})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range pending.PendingWork.Items {
			if item.Id == result.GetAccepted().GetQueueItem().GetId() {
				found = true
				if item.Lane != wantLane {
					t.Fatalf("file command lane = %v, want %v", item.Lane, wantLane)
				}
			}
		}
		if !found {
			t.Fatal("accepted file command is absent from parent Pending Work")
		}
	}
}

func TestChatShellAdmissionUsesRequestedLane(t *testing.T) {
	app, cfg, binding, models := newChatCommandCore(t, nil)
	source := createCoreSettingsSession(t, app, cfg, binding.ProjectID)
	id := source.Meta().SessionID
	_, err := app.ChatMutationClient().Steer(t.Context(), &chatpb.SteerRequest{
		QueueItemId: runtimeids.NewQueueItemID().String(), Target: chatCommandTarget(id),
		Activation: &chatpb.Activation{Input: &chatpb.Activation_Text{Text: "start"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	awaitChatCommandModel(t, models)
	for _, queue := range []bool{false, true} {
		itemID := runtimeids.NewQueueItemID().String()
		activation := &chatpb.Activation{Input: &chatpb.Activation_Shell{Shell: &chatpb.ShellCommand{Command: "echo accepted"}}}
		var result *chatpb.InputMutationSuccess
		if queue {
			result, err = app.ChatMutationClient().Queue(t.Context(), &chatpb.QueueRequest{
				QueueItemId: itemID, Target: chatCommandTarget(id), Activation: activation,
			})
		} else {
			result, err = app.ChatMutationClient().Steer(t.Context(), &chatpb.SteerRequest{
				QueueItemId: itemID, Target: chatCommandTarget(id), Activation: activation,
			})
		}
		if err != nil {
			t.Fatal(err)
		}
		expected := chatpb.InputAdmissionDisposition_INPUT_ADMISSION_DISPOSITION_PENDING_STEER
		if queue {
			expected = chatpb.InputAdmissionDisposition_INPUT_ADMISSION_DISPOSITION_PENDING_QUEUE
		}
		if accepted := result.GetAccepted(); accepted == nil || accepted.Disposition != expected || accepted.QueueItem.Id != itemID {
			t.Fatalf("Shell admission = %+v", result)
		}
	}
}

func TestChatCommandFailuresRetainCreatedSessionIdentity(t *testing.T) {
	t.Run("New Chat resolution failure", func(t *testing.T) {
		app, _, binding, _ := newChatCommandCore(t, nil)
		enabled := true
		result, err := app.ChatMutationClient().Steer(t.Context(), &chatpb.SteerRequest{QueueItemId: runtimeids.NewQueueItemID().String(), Target: &chatpb.ChatTarget{Target: &chatpb.ChatTarget_NewChat{NewChat: &chatpb.NewChatTarget{
			ProjectId: binding.ProjectID, WorkspaceId: binding.WorkspaceID,
			InitialSettings: &chatsettingspb.InitialChatSettings{AgentRole: "default", Supervisor: chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_OFF, QuestionsEnabled: &enabled, AutoCompactionEnabled: &enabled},
		}}},
			Activation: chatCommandActivation("prompt:missing", "/prompt:missing"),
		})
		if err != nil || result.GetNotAccepted().GetPromptCommandNotFound() == nil {
			t.Fatalf("missing command result = %v, %v", result, err)
		}
		if _, err := session.ResolvePersistedSessionRecord(t.Context(), app.MetadataStore(), result.GetSession().GetSessionId()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("child Runtime opening failure", func(t *testing.T) {
		app, cfg, binding, _ := newChatCommandCore(t, errors.New("model unavailable"))
		source := createCoreSettingsSession(t, app, cfg, binding.ProjectID)
		log, err := source.MaterializeEventLog()
		if err != nil {
			t.Fatal(err)
		}
		text := "earlier conversation"
		if _, _, err := log.BorrowTranscriptWriter().AppendRecord(nil, session.MessageRecord{Role: session.MessageRoleUser, Content: &text}); err != nil {
			t.Fatal(err)
		}
		result, err := app.ChatMutationClient().Steer(t.Context(), &chatpb.SteerRequest{QueueItemId: runtimeids.NewQueueItemID().String(), Target: chatCommandTarget(source.Meta().SessionID), Activation: chatCommandActivation("prompt:init", "/init")})
		if err != nil || result.GetNotAccepted() == nil {
			t.Fatalf("child opening failure = %v, %v", result, err)
		}
		id := result.GetSession().GetSessionId()
		if id == source.Meta().SessionID {
			t.Fatal("failed child was not delivered")
		}
		if _, err := session.ResolvePersistedSessionRecord(t.Context(), app.MetadataStore(), id); err != nil {
			t.Fatal(err)
		}
	})
}
