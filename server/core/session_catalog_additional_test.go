package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"core/internal/testharness/scriptedllm"
	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/authmanager"
	"core/server/launch"
	"core/server/llm"
	"core/server/metadata"
	"core/server/runtimewire"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/shared/config"
	"core/shared/llmerrors"
	"core/shared/protoapi"
	chatpb "core/shared/protoapi/gen/kent/api/chat"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/toolspec"
)

func TestSessionCatalogBackgroundCompletionExecution(t *testing.T) {
	settings := config.DefaultOnboardingSettings()
	settings.Reviewer.Frequency = "off"
	settings.MinimumExecToBgSeconds = 1
	cfg := testsetup.ProgrammaticConfig(t, settings)
	releasePath := filepath.Join(cfg.WorkspaceRoot, "release-background")
	args, err := json.Marshal(map[string]any{
		"cmd":   "while ! " + serverapi.ShellCommand("test", "-e", releasePath) + "; do sleep 0.01; done",
		"shell": "/bin/sh", "login": false, "yield_time_ms": 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	followup := testsetup.NewStartBarrier()
	completion := scriptedllm.FinalAnswer("background completion handled")
	completion.BeforeResponse = followup.ArriveAndWait
	model := scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{
		scriptedllm.ToolBatch("start background process", llm.ToolCall{
			ID: "call-background", Name: string(toolspec.ToolExecCommand), Input: args,
		}),
		scriptedllm.FinalAnswer("waiting for background process"),
		completion,
	}})
	app, projectID, id := newCatalogScriptSession(t, cfg, testsetup.OpenStore(t, cfg.PersistenceRoot), model)
	defer followup.Unblock()
	releaseProcess := func() {
		if err := os.WriteFile(releasePath, nil, 0o600); err != nil {
			t.Error(err)
		}
	}
	defer releaseProcess()
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	result, err := app.ChatMutationClient().Steer(ctx, &chatpb.SteerRequest{
		QueueItemId: runtimeids.NewQueueItemID().String(), Target: chatCommandTarget(id.String()),
		Activation: &chatpb.Activation{Input: &chatpb.Activation_Text{Text: "start background process"}},
	})
	if err != nil || result.GetAccepted() == nil {
		t.Fatalf("initial turn admission = %v, %v", result, err)
	}
	if !testsetup.Until(time.Now().Add(5*time.Second), time.Millisecond, func() bool {
		for _, snapshot := range app.background.List() {
			if snapshot.OwnerSessionID == id.String() && snapshot.Backgrounded && snapshot.Running {
				return true
			}
		}
		return false
	}) {
		for _, request := range model.Requests() {
			for _, tool := range request.Tools {
				t.Logf("provider tool = %+v", tool)
			}
			for _, item := range request.Items {
				if item.Type == llm.ResponseItemTypeFunctionCallOutput {
					t.Logf("provider tool output = %s", item.Output)
				}
			}
		}
		t.Fatalf("model tool did not start a real background process; processes=%+v, remaining provider steps=%d", app.background.List(), model.RemainingSteps())
	}
	waitCatalogResidentIdle(t, app, id)
	select {
	case <-followup.Entered():
		t.Fatal("background continuation started before process release")
	default:
	}
	const category = projectpb.SessionCategory_SESSION_CATEGORY_MAIN
	requireCatalogSessionStatus(t, app, projectID, id.String(), category, projectpb.SessionStatus_SESSION_STATUS_IDLE)
	releaseProcess()
	select {
	case <-followup.Entered():
	case <-ctx.Done():
		t.Fatal("background process completion did not start a model continuation")
	}
	requireCatalogSessionStatus(t, app, projectID, id.String(), category, projectpb.SessionStatus_SESSION_STATUS_WORKING)
	followup.Unblock()
	waitCatalogResidentIdle(t, app, id)
	requireCatalogSessionStatus(t, app, projectID, id.String(), category, projectpb.SessionStatus_SESSION_STATUS_IDLE)
	if model.RemainingSteps() != 0 {
		t.Fatal("background continuation did not consume its model response")
	}
}

func TestSessionCatalogQueuedBeforeActualStart(t *testing.T) {
	settings := config.DefaultOnboardingSettings()
	settings.Reviewer.Frequency = "off"
	cfg := testsetup.ProgrammaticConfig(t, settings)
	initial, successor := testsetup.NewStartBarrier(), testsetup.NewStartBarrier()
	first, second := scriptedllm.FinalAnswer("initial response"), scriptedllm.FinalAnswer("successor response")
	first.BeforeResponse, second.BeforeResponse = initial.ArriveAndWait, successor.ArriveAndWait
	model := scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{first, second}})
	app, projectID, id := newCatalogScriptSession(t, cfg, testsetup.OpenStore(t, cfg.PersistenceRoot), model)
	defer initial.Unblock()
	defer successor.Unblock()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const category = projectpb.SessionCategory_SESSION_CATEGORY_MAIN
	assertStatus := func(want projectpb.SessionStatus) {
		t.Helper()
		requireCatalogSessionStatus(t, app, projectID, id.String(), category, want)
	}
	sent, err := app.ChatMutationClient().Steer(ctx, &chatpb.SteerRequest{
		QueueItemId: runtimeids.NewQueueItemID().String(), Target: chatCommandTarget(id.String()),
		Activation: &chatpb.Activation{Input: &chatpb.Activation_Text{Text: "first turn"}},
	})
	if err != nil || sent.GetAccepted() == nil {
		t.Fatalf("first turn admission = %v, %v", sent, err)
	}
	select {
	case <-initial.Entered():
	case <-ctx.Done():
		t.Fatal("first turn did not reach model")
	}
	stopped, err := app.RuntimeLiveControlClient().LiveStop(ctx, &runtimepb.LiveStopRequest{
		SessionId: protoapi.SessionSelectorToProto(id),
	})
	if err != nil || stopped.GetStatus() != runtimepb.LiveStopStatus_RUNTIME_LIVE_STOP_STATUS_STOPPED {
		t.Fatalf("stop active turn = %v, %v", stopped, err)
	}
	waitCatalogResidentIdle(t, app, id)
	assertStatus(projectpb.SessionStatus_SESSION_STATUS_STOPPED)

	// Use the ordinary maintenance Step boundary to pause queue execution,
	// without blocking admission or starting qualifying work.
	maintenance := testsetup.NewStartBarrier()
	defer maintenance.Unblock()
	maintenanceDone := make(chan error, 1)
	go func() {
		maintenanceDone <- app.runtimeAuthority.RunSessionMaintenance(
			ctx, id.String(), func(ctx context.Context, _ *session.Store, active *sessionruntime.ActiveRuntimeMaintenance) error {
				if active == nil {
					t.Error("maintenance did not enter the resident Runtime")
				}
				return maintenance.ArriveAndWait(ctx)
			})
	}()
	select {
	case <-maintenance.Entered():
	case err := <-maintenanceDone:
		t.Fatalf("maintenance completed before barrier: %v", err)
	case <-ctx.Done():
		t.Fatal("maintenance did not enter")
	}
	queued, err := app.ChatMutationClient().Queue(ctx, &chatpb.QueueRequest{
		QueueItemId: runtimeids.NewQueueItemID().String(), Target: chatCommandTarget(id.String()),
		Activation: &chatpb.Activation{Input: &chatpb.Activation_Text{Text: "next turn"}},
	})
	if err != nil || queued.GetAccepted().GetDisposition() != chatpb.InputAdmissionDisposition_INPUT_ADMISSION_DISPOSITION_PENDING_QUEUE {
		t.Fatalf("queued behind maintenance = %v, %v", queued, err)
	}
	select {
	case <-successor.Entered():
		t.Fatal("successor started while maintenance still holds Step boundary")
	default:
	}
	assertStatus(projectpb.SessionStatus_SESSION_STATUS_STOPPED)
	maintenance.Unblock()
	select {
	case err := <-maintenanceDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("maintenance did not finish")
	}
	select {
	case <-successor.Entered():
	case <-ctx.Done():
		t.Fatal("accepted successor did not execute")
	}
	assertStatus(projectpb.SessionStatus_SESSION_STATUS_WORKING)
	successor.Unblock()
	waitCatalogResidentIdle(t, app, id)
	assertStatus(projectpb.SessionStatus_SESSION_STATUS_IDLE)
}

func TestSessionCatalogIdleAgentReplacementRetainsErrorUntilRestart(t *testing.T) {
	settings := config.DefaultOnboardingSettings()
	settings.Reviewer.Frequency = "off"
	cfg := testsetup.ProgrammaticConfig(t, settings)
	provider := testsetup.NewStartBarrier()
	providerErr := llmerrors.NewProviderContractError("scripted", nil, errors.New("controlled terminal failure"))
	failing := scriptedllm.FinalAnswer("unused")
	failing.BeforeResponse = func(ctx context.Context) error {
		if err := provider.ArriveAndWait(ctx); err != nil {
			return err
		}
		return providerErr
	}
	model := scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{failing}})
	open := testsetup.StoreOpener(t, cfg.PersistenceRoot)
	app, projectID, id := newCatalogScriptSession(t, cfg, open(), model)
	defer provider.Unblock()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const category = projectpb.SessionCategory_SESSION_CATEGORY_MAIN
	const failed = projectpb.SessionStatus_SESSION_STATUS_ERROR
	sent, err := app.ChatMutationClient().Steer(ctx, &chatpb.SteerRequest{
		QueueItemId: runtimeids.NewQueueItemID().String(), Target: chatCommandTarget(id.String()),
		Activation: &chatpb.Activation{Input: &chatpb.Activation_Text{Text: "run failing turn"}},
	})
	if err != nil || sent.GetAccepted() == nil {
		t.Fatalf("turn admission = %v, %v", sent, err)
	}
	select {
	case <-provider.Entered():
	case <-ctx.Done():
		t.Fatal("failing turn did not reach provider")
	}
	authority := app.runtimeAuthority
	handle, live := authority.SessionExecution(id)
	if !live {
		t.Fatal("failing turn did not have an exact live execution")
	}
	var waiter *runtime.LiveRunWaitHandle
	if err := authority.WithCurrentRuntime(ctx, id, func(_ context.Context, engine *runtime.Engine) error {
		var err error
		waiter, err = engine.CaptureActiveRunResult()
		return err
	}); err != nil {
		t.Fatal(err)
	}
	provider.Unblock()
	runResult, runErr := waiter.Wait(t.Context())
	if runResult.Status != runtime.RunStatusFailed || !errors.Is(runErr, providerErr) {
		t.Fatalf("terminal live run = %+v, %v; want provider failure", runResult, runErr)
	}
	if err := handle.Wait(ctx); err != nil {
		t.Fatalf("execution did not finish: %v", err)
	}
	waitCatalogResidentIdle(t, app, id)
	requireCatalogSessionStatus(t, app, projectID, id.String(), category, failed)
	switched, err := app.ChatSettingsClient().MutateChatSettings(ctx, &chatsettingspb.MutationRequest{
		Session: &chatsettingspb.SessionTarget{SessionId: protoapi.SessionSelectorToProto(id)},
		Operation: &chatsettingspb.MutationOperation{
			Operation: &chatsettingspb.MutationOperation_AgentRole{AgentRole: config.BuiltInSubagentRoleFast},
		},
	})
	if err != nil || !switched.GetResult().GetApplied().GetChanged() || switched.GetSettings().GetSelectedAgent().GetRole() != config.BuiltInSubagentRoleFast {
		t.Fatalf("idle Agent replacement = %v, %v", switched, err)
	}
	requireCatalogSessionStatus(t, app, projectID, id.String(), category, failed)
	if got := len(model.Requests()); got != 1 {
		t.Fatalf("idle Agent replacement started a model request: total requests = %d", got)
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	// Reopen the same directory. The Session remains discoverable, but
	// terminal execution outcomes belong only to the previous server.
	reopened := newCoreTestAppWithOptions(t, cfg, auth.EmptyState(), Options{MetadataStore: open()})
	requireCatalogSessionStatus(t, reopened, projectID, id.String(), category, projectpb.SessionStatus_SESSION_STATUS_IDLE)
	if _, active := reopened.runtimeRegistry.RuntimeMainViewSnapshot(id.String()); active {
		t.Fatal("reading the reopened catalog activated a Runtime")
	}
}

func newCatalogScriptSession(t *testing.T, cfg config.App, meta *metadata.Store, model llm.Client) (*Core, string, runtimeids.SessionID) {
	t.Helper()
	binding := testsetup.ProjectForWorkspace(t, meta, cfg.WorkspaceRoot)
	app := newCoreTestAppWithOptions(t, cfg, auth.EmptyState(), Options{
		MetadataStore: meta,
		RuntimeClientFactory: func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
			return model, nil
		},
	})
	store := createCoreSettingsSession(t, app, cfg, binding.ProjectID)
	if err := store.SetName(new("Catalog execution fixture")); err != nil {
		t.Fatal(err)
	}
	id := store.Identity().ID
	openCatalogRuntime(t, app, cfg, binding.ProjectID, id, model, []toolspec.ID{toolspec.ToolExecCommand}, true, false)
	return app, binding.ProjectID, id
}

func openCatalogRuntime(t *testing.T, app *Core, cfg config.App, projectID string, id runtimeids.SessionID, model llm.Client, enabledTools []toolspec.ID, questions, autoCompaction bool) {
	t.Helper()
	filesystem, err := runtimewire.NewFilesystemContext(cfg.WorkspaceRoot, cfg.WorkspaceRoot, projectID)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := sessionruntime.NewAgentRuntimePlan(sessionruntime.AgentRuntimePlanOptions{
		RuntimeInputs: runtimewire.RuntimeInputs{
			MainWorkspaceRoot: cfg.WorkspaceRoot, FilesystemContext: filesystem, Client: model,
			RuntimeSettings: launch.RuntimeSettings{
				ActiveSettings: cfg.Settings, Source: cfg.Source,
				EnabledTools: enabledTools, QuestionsEnabled: questions, AutoCompactionEnabled: autoCompaction,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.runtimeAuthority.OpenRuntime(t.Context(), sessionruntime.RuntimeOpenRequest{SessionID: id, Runtime: &plan}); err != nil {
		t.Fatal(err)
	}
}

func waitCatalogResidentIdle(t *testing.T, app *Core, id runtimeids.SessionID) {
	t.Helper()
	testsetup.RequireUntil(t, time.Now().Add(5*time.Second), time.Millisecond, func() bool {
		view, resident := app.runtimeRegistry.RuntimeMainViewSnapshot(id.String())
		return resident && view.GetActivity().GetState() == runtimepb.ActivityState_RUNTIME_ACTIVITY_REGISTERED_IDLE
	}, "resident Runtime did not become idle")
}
