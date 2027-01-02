package workflowrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	modelstub "core/internal/testharness/pty/blackbox"
	"core/internal/testharness/requestfixture"
	"core/internal/testharness/sessionfixture"
	"core/internal/testharness/testsetup"
	"core/internal/testharness/workflowfixture"
	"core/prompts"
	agentruntime "core/server/agentruntime"
	"core/server/attentionnotify"
	"core/server/authservice"
	"core/server/chatcontext"
	"core/server/launch"
	"core/server/llm"
	"core/server/metadata"
	"core/server/registry"
	"core/server/runprompt"
	"core/server/runtimecontrol"
	"core/server/runtimewire"
	"core/server/sessionlaunch"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	askquestion "core/server/tools"
	"core/server/tools/shell"
	"core/server/workflow"
	"core/server/workflowexecution"
	"core/server/workflowruntime"
	"core/server/workflowstore"
	"core/server/workflowview"
	"core/server/worktreeservice"
	"core/shared/config"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/serverapi"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/workflowcontract"
	"core/shared/worktreecontract"

	"github.com/BurntSushi/toml"

	"google.golang.org/protobuf/proto"
)

const currentNodeRunnerWait = 60 * time.Second

type currentNodeRunnerFixture struct {
	cfg              config.App
	metadata         *metadata.Store
	store            *workflowstore.Store
	authority        *sessionruntime.Authority
	runtimes         *registry.RuntimeRegistry
	controller       *workflowexecution.CurrentNodeController
	starter          *Starter
	executionTargets *worktree.Service
	projectID        string
	workspaceID      string
	workspace        string
	client           currentNodeRunnerClient
	roles            testsetup.RoleResolver
	persistenceGate  *sessiontest.PersistenceGate
	background       *shell.Manager
	backgroundNotice chan struct{}
	controllerClose  error
	events           currentNodeRunnerEvents
	configLoaders    config.Loaders
	configSnapshot   atomic.Pointer[config.App]

	mu             sync.Mutex
	clientRequests []runtimewire.RuntimeClientRequest
	clientErr      error
}

// Subscribe before inspecting the owner so a commit between the inspection
// and the wait cannot be missed. Only fixture-owned event feeds publish here.
type currentNodeRunnerEvents struct {
	mu      sync.Mutex
	changed chan struct{}
}

func (e *currentNodeRunnerEvents) subscribe() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.changed == nil {
		e.changed = make(chan struct{})
	}
	return e.changed
}

func (e *currentNodeRunnerEvents) publish() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.changed != nil {
		close(e.changed)
	}
	e.changed = make(chan struct{})
}

func (e *currentNodeRunnerEvents) PublishWorkflowEvent(context.Context, workflowcontract.Event) error {
	e.publish()
	return nil
}

type currentNodeRunnerClient interface {
	llm.Client
	Requests() []llm.Request
	RequestChanges() <-chan struct{}
}

type currentNodeRunnerConversationState struct {
	nodes       []workflow.CurrentNode
	approvals   []workflow.PendingApproval
	association workflowstore.TaskSessionAssociation
	target      *worktreepb.SessionExecutionTarget
	history     []string
}

func workflowPostCompletionCompactionResponse(summary string) llm.CompactionResponse {
	return llm.CompactionResponse{
		OutputItems: []llm.ResponseItem{llm.ResponseItem{
			Type:             llm.ResponseItemTypeCompaction,
			ID:               textutil.Value("workflow-post-completion"),
			EncryptedContent: textutil.Value("encrypted"),
		}},
		Usage: llm.Usage{InputTokens: textutil.Value(1_000), OutputTokens: textutil.Value(100), WindowTokens: 200_000, ContextUsage: &llm.ContextUsage{Tokens: 1_000, MeasurementPoint: llm.ContextMeasurementInput}},
	}
}

func newCurrentNodeRunnerFixture(t *testing.T, steps ...ScriptedRuntimeStep) *currentNodeRunnerFixture {
	return newCurrentNodeRunnerFixtureWithClient(t, NewScriptedClient(
		llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true}, steps...,
	))
}

func newMemoryCurrentNodeRunnerFixture(t *testing.T, steps ...ScriptedRuntimeStep) *currentNodeRunnerFixture {
	t.Helper()
	return newMemoryCurrentNodeRunnerFixtureWithOptions(t, config.LoadOptions{}, steps...)
}

func newMemoryCurrentNodeRunnerFixtureWithOptions(t *testing.T, options config.LoadOptions, steps ...ScriptedRuntimeStep) *currentNodeRunnerFixture {
	t.Helper()
	return newCurrentNodeRunnerFixtureForConfig(t, NewScriptedClient(
		llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true}, steps...,
	), false, options, false, testsetup.OpenMemoryRecordStore, nil)
}

func newCurrentNodeRunnerFixtureWithLoadOptions(t *testing.T, options config.LoadOptions, steps ...ScriptedRuntimeStep) *currentNodeRunnerFixture {
	return newCurrentNodeRunnerFixtureForConfig(
		t,
		NewScriptedClient(
			llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true},
			steps...,
		),
		false,
		options,
		true,
		testsetup.OpenStore,
		nil,
	)
}

func newCurrentNodeRunnerFixtureWithClient(t *testing.T, client currentNodeRunnerClient) *currentNodeRunnerFixture {
	return newCurrentNodeRunnerFixtureWithClientAndPersistence(t, client, false, config.LoadOptions{})
}

func newCurrentNodeRunnerFixtureWithPersistenceGate(
	t *testing.T,
	client currentNodeRunnerClient,
) *currentNodeRunnerFixture {
	return newCurrentNodeRunnerFixtureWithClientAndPersistence(t, client, true, config.LoadOptions{})
}

func newCurrentNodeRunnerFixtureWithClientAndPersistence(
	t *testing.T,
	client currentNodeRunnerClient,
	withPersistenceGate bool,
	loadOptions config.LoadOptions,
) *currentNodeRunnerFixture {
	t.Helper()
	return newCurrentNodeRunnerFixtureForConfig(t, client, withPersistenceGate, loadOptions, false, testsetup.OpenStore, nil)
}

func newCurrentNodeRunnerFixtureWithBackground(
	t *testing.T,
	client currentNodeRunnerClient,
	background *shell.Manager,
) *currentNodeRunnerFixture {
	t.Helper()
	return newCurrentNodeRunnerFixtureForConfig(
		t, client, false, config.LoadOptions{}, false, testsetup.OpenStore, background,
	)
}

func newCurrentNodeRunnerFixtureForConfig(
	t *testing.T, client currentNodeRunnerClient, withPersistenceGate bool, loadOptions config.LoadOptions, fromDisk bool,
	openStore func(testing.TB, string) *metadata.Store,
	background *shell.Manager,
) *currentNodeRunnerFixture {
	t.Helper()
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(config.PersistenceRootEnvName, filepath.Join(home, "persistence"))
	root := filepath.Join(home, "persistence")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultOnboardingSettings()
	settings.Model = "workflow-base"
	settings.Workflow.CompletionMode = config.WorkflowCompletionModeStructuredOutput
	settings.Reviewer.Frequency = "off"
	settings.Subagents["coder"] = config.SubagentRole{
		Description: "Coder",
		Settings:    config.Settings{Model: "workflow-coder"},
		Sources:     map[string]config.Origin{"model": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model"}}},
	}
	settings.Subagents["reviewer"] = config.SubagentRole{
		Description: "Reviewer",
		Settings:    config.Settings{Model: "workflow-reviewer"},
		Sources:     map[string]config.Origin{"model": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model"}}},
	}
	base := testsetup.ProgrammaticConfigAt(root, workspace, settings, testsetup.OmitReviewerContextWindow)
	if err := os.MkdirAll(base.Settings.Worktrees.BaseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if fromDisk {
		writeCurrentNodeConfig(t, base)
	}
	cfg, err := config.ApplyLoadOptionsToSnapshot(base, loadOptions)
	if err != nil {
		t.Fatal(err)
	}
	metadataStore := openStore(t, cfg.PersistenceRoot)
	binding := testsetup.ProjectForWorkspace(t, metadataStore, workspace)

	if err := metadataStore.SetProjectKey(context.Background(), binding.ProjectID, "RUN"); err != nil {
		t.Fatalf("set project key: %v", err)
	}
	roles := testsetup.QuestionsEnabled("coder", "reviewer")
	store, err := workflowstore.New(metadataStore, workflowstore.WithRoleResolver(roles))
	if err != nil {
		t.Fatalf("new workflow store: %v", err)
	}
	fixture := &currentNodeRunnerFixture{
		cfg:         cfg,
		metadata:    metadataStore,
		store:       store,
		projectID:   binding.ProjectID,
		workspaceID: binding.WorkspaceID,
		workspace:   binding.CanonicalRoot,
		client:      client,
		roles:       roles,
		background:  background,
	}
	if background != nil {
		fixture.backgroundNotice = make(chan struct{}, 1)
	}
	if !fromDisk {
		fixture.setCurrentNodeConfig(base)
		fixture.configLoaders = testsetup.ConfigSnapshotLoaders(func() config.App { return *fixture.configSnapshot.Load() })
	}
	store.SetWorkflowEventPublisher(&fixture.events)
	storeOptions := metadataStore.AuthoritativeSessionStoreOptions()
	if withPersistenceGate {
		persisted := gatedMetadataSessionPersistence{
			sessions: sessiontest.NewPersistence(),
			metadata: metadataStore,
		}
		fixture.persistenceGate = sessiontest.NewPersistenceGate(persisted)
		storeOptions = append(storeOptions, session.WithPersistenceObserver(fixture.persistenceGate))
	}
	fixture.runtimes = registry.NewRuntimeRegistry(fixture.metadata)
	connectionRotation := launch.NewConnectionRotation(testsetup.OpenStore(t, t.TempDir()), 0)
	connectionResolver := authservice.NewConnectionResolver(cfg.PersistenceRoot, nil, nil, fixture.configLoaders)
	var controller *workflowexecution.CurrentNodeController
	fixture.authority = sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{
		OpenRunLog:                    testsetup.OpenMemoryRunLog,
		ConnectionRotation:            connectionRotation,
		ConnectionResolver:            connectionResolver,
		WorkspaceMembership:           fixture.metadata,
		ProjectWorkspaceContextReader: fixture.metadata,
		StoreOptions:                  storeOptions,
		Background:                    background,
		PromptFeed:                    fixture.runtimes,
		EventFeed: func(resource runtimeids.SessionResourceRef, event agentruntime.Event) {
			if fixture.backgroundNotice != nil && event.Kind == agentruntime.EventConversationUpdated &&
				event.CommittedTranscriptChanged && event.Message.MessageType != nil &&
				*event.Message.MessageType == llm.MessageTypeBackgroundNotice {
				select {
				case fixture.backgroundNotice <- struct{}{}:
				default:
				}
			}
			fixture.runtimes.PublishAuthorityRuntimeEvent(resource, event)
			fixture.events.publish()
		},
		ResourceLifecycle: fixture.runtimes,
		StepLifecycle:     runtimewire.NewStepLifecycle(fixture.runtimes),
	})
	t.Cleanup(func() {
		if fixture.controller != nil {
			if err := fixture.controller.Close(); fixture.controllerClose != nil {
				if !errors.Is(err, fixture.controllerClose) {
					t.Errorf("close current node controller error = %v, want %v", err, fixture.controllerClose)
				}
			} else if err != nil {
				t.Errorf("close current node controller: %v", err)
			}
		}
		if err := fixture.authority.Close(context.Background()); err != nil {
			t.Errorf("close runtime authority: %v", err)
		}
	})
	permit := workflowexecution.NewTaskMutationCoordinator()
	dependencyCounter, err := workflowview.NewTaskDependencyCounter(metadataStore)
	if err != nil {
		t.Fatalf("new Task dependency counter: %v", err)
	}
	starter, err := NewStarter(cfg.Settings, metadataStore, store, connectionResolver, StarterOptions{
		ConnectionRotation: connectionRotation,
		WorkspaceConfig:    chatcontext.NewFixedRootWorkspaceResolver(metadataStore, cfg.WorkspaceRoot, loadOptions, connectionResolver.LoadWorkspace),
		RuntimeAuthority:   fixture.authority,
		TaskDependencies:   dependencyCounter,
		RuntimeClientFactory: func(_ context.Context, request runtimewire.RuntimeClientRequest) (llm.Client, error) {
			fixture.mu.Lock()
			fixture.clientRequests = append(fixture.clientRequests, request)
			err := fixture.clientErr
			fixture.mu.Unlock()
			if err != nil {
				return nil, err
			}
			return fixture.client, nil
		},
	})
	if err != nil {
		t.Fatalf("new starter: %v", err)
	}
	fixture.starter = starter
	controller, err = workflowexecution.NewCurrentNodeController(store, starter, fixture.authority, permit, workflowexecution.CurrentNodeControllerConfig{
		AgentConcurrency: 1,
		ExecutionTargets: fixture,
	})
	if err != nil {
		t.Fatalf("new current node controller: %v", err)
	}
	fixture.controller = controller
	fixture.authority.SetWorkflowSessionExecutionOwner(controller)
	return fixture
}

func (f *currentNodeRunnerFixture) setCurrentNodeConfig(cfg config.App) {
	cfg.Settings.Connections = maps.Clone(cfg.Settings.Connections)
	cfg.Settings.EnabledTools = maps.Clone(cfg.Settings.EnabledTools)
	cfg.Settings.Subagents = maps.Clone(cfg.Settings.Subagents)
	for name, role := range cfg.Settings.Subagents {
		role.Settings.EnabledTools = maps.Clone(role.Settings.EnabledTools)
		role.Sources = maps.Clone(role.Sources)
		cfg.Settings.Subagents[name] = role
	}
	f.configSnapshot.Store(&cfg)
}

func (f *currentNodeRunnerFixture) changeConfig(t testing.TB, cfg config.App) {
	t.Helper()
	if f.configLoaders.Workspace == nil {
		writeCurrentNodeConfig(t, cfg)
		return
	}
	f.setCurrentNodeConfig(cfg)
}

func writeCurrentNodeConfig(t testing.TB, cfg config.App) {
	t.Helper()
	rendered, err := config.RenderSettingsTOMLForOnboarding(cfg.Settings, config.OnboardingWriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if _, err := toml.Decode(rendered, &document); err != nil {
		t.Fatal(err)
	}
	if threshold := cfg.Settings.Workflow.PreCompactionTokens; threshold != nil {
		document["workflow"].(map[string]any)["pre_compaction_tokens"] = *threshold
	}
	roles := map[string]any{}
	for name, role := range cfg.Settings.Subagents {
		values := map[string]any{}
		toolSettings := map[string]any{}
		toolKeys := map[string]toolspec.ID{}
		for _, id := range toolspec.CatalogIDs() {
			toolKeys["tools."+toolspec.ConfigName(id)] = id
		}
		for key := range role.Sources {
			switch key {
			case "model":
				values[key] = role.Settings.Model
			case "thinking_level":
				values[key] = role.Settings.ThinkingLevel
			case "connection":
				values[key] = role.Settings.Connection.TOMLValue()
			case "model_capabilities":
				values[key] = map[string]any{"supports_reasoning_effort": role.Settings.ModelCapabilities.SupportsReasoningEffort, "supports_vision_inputs": role.Settings.ModelCapabilities.SupportsVisionInputs}
			default:
				id, supported := toolKeys[key]
				if !supported {
					t.Fatalf("fixture setting %s needs an authored TOML declaration", key)
				}
				toolSettings[toolspec.ConfigName(id)] = role.Settings.EnabledTools[id]
			}
		}
		if len(toolSettings) > 0 {
			values["tools"] = toolSettings
		}
		roles[name] = values
	}
	document["subagents"] = roles
	var contents bytes.Buffer
	if err := toml.NewEncoder(&contents).Encode(document); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.PersistenceRoot, "config.toml"), contents.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *currentNodeRunnerFixture) createTask(t *testing.T, workflowID runtimeids.WorkflowID) workflowstore.TaskRecord {
	t.Helper()
	if _, err := f.store.LinkWorkflowWithDefaultPolicy(context.Background(), f.projectID, workflowID, workflowstore.WorkflowLinkDefaultAlways); err != nil {
		t.Fatalf("link workflow: %v", err)
	}
	task, err := f.store.CreateTask(context.Background(), workflowstore.CreateTaskRequest{
		ProjectID: f.projectID, WorkflowID: &workflowID, Title: "Runner task", Body: "Implement it.",
		SourceWorkspaceID: f.workspaceID,
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	return task
}

func (f *currentNodeRunnerFixture) startTask(t *testing.T, task workflowstore.TaskRecord) workflow.CurrentNodeReference {
	t.Helper()
	return f.startTaskWithExecutionTarget(t, task, &workflowstore.ExecutionTargetCandidate{
		Snapshot: workflowstore.ExecutionTargetSnapshot{
			Mode: workflowcontract.ExecutionTargetModeNone, Provenance: workflowstore.ExecutionTargetProvenanceResolved,
		},
		Root: workflowstore.ExecutionRoot{SourceWorkspaceID: f.workspaceID, SourceWorkspaceRoot: f.workspace},
	})
}

func (f *currentNodeRunnerFixture) startTaskWithExecutionTarget(t *testing.T, task workflowstore.TaskRecord, candidate *workflowstore.ExecutionTargetCandidate) workflow.CurrentNodeReference {
	t.Helper()
	started, err := f.controller.StartTask(
		context.Background(),
		task.ID,
		candidate,
	)
	if err != nil {
		t.Fatalf("start task: %v", err)
	}
	if len(started.Mutation.Created) != 1 {
		t.Fatalf("start mutation = %+v, want one Current Node", started.Mutation)
	}
	return started.Mutation.Created[0].Reference
}

func (f *currentNodeRunnerFixture) commitTaskStart(ctx context.Context, taskID runtimeids.TaskID) (workflowstore.StartTaskResult, error) {
	target, err := f.store.GetTaskExecutionTargetContext(ctx, taskID)
	if err != nil {
		return workflowstore.StartTaskResult{}, err
	}
	var candidate *workflowstore.ExecutionTargetCandidate
	if target.Task.ExecutionTarget == nil {
		candidate = &workflowstore.ExecutionTargetCandidate{
			Snapshot: workflowstore.ExecutionTargetSnapshot{Mode: workflowcontract.ExecutionTargetModeNone, Provenance: workflowstore.ExecutionTargetProvenanceResolved},
			Root:     workflowstore.ExecutionRoot{SourceWorkspaceID: f.workspaceID, SourceWorkspaceRoot: f.workspace},
		}
	}
	plan, err := f.store.PlanTaskStart(ctx, taskID, candidate)
	if err != nil {
		return workflowstore.StartTaskResult{}, err
	}
	return commitRunnerPlan(ctx, f, plan, f.store.CommitTaskStart)
}

func (f *currentNodeRunnerFixture) commitCurrentNode(ctx context.Context, req workflowstore.CurrentNodeCompletionRequest) (workflowstore.CurrentNodeCompletionOutcome, error) {
	plan, err := f.store.PlanCurrentNodeCompletion(ctx, req)
	if err != nil {
		return workflowstore.CurrentNodeCompletionOutcome{}, err
	}
	return commitRunnerPlan(ctx, f, plan, f.store.CommitCurrentNodeCompletion)
}

func commitRunnerPlan[P interface {
	StartContexts() []workflowstore.CurrentNodeStartContext
}, R any](
	ctx context.Context, f *currentNodeRunnerFixture, plan P,
	commit func(context.Context, P, []workflowstore.PlannedCurrentNodeSession) (R, error),
) (R, error) {
	var sessions []workflowstore.PlannedCurrentNodeSession
	var assignments []workflowexecution.CurrentNodeAssignment
	for _, input := range plan.StartContexts() {
		prepared, err := f.starter.PrepareCurrentNode(ctx, input, workflowruntime.TaskPromptDeliveryAssignment)
		if err != nil {
			var zero R
			return zero, err
		}
		if prepared.Session != nil {
			sessions = append(sessions, *prepared.Session)
			assignments = append(assignments, prepared.Assignment)
		}
	}
	result, err := commit(ctx, plan, sessions)
	if err != nil {
		return result, err
	}
	for _, assignment := range assignments {
		if _, err := assignment(ctx); err != nil {
			return result, err
		}
	}
	return result, nil
}

func (f *currentNodeRunnerFixture) restartRuntime(t *testing.T) {
	t.Helper()
	if err := f.controller.Close(); err != nil {
		t.Fatalf("close pre-restart Current Node controller: %v", err)
	}
	if err := f.authority.Close(context.Background()); err != nil {
		t.Fatalf("close pre-restart runtime authority: %v", err)
	}

	f.runtimes = registry.NewRuntimeRegistry(f.metadata)
	storeOptions := f.metadata.AuthoritativeSessionStoreOptions()
	connectionResolver := authservice.NewConnectionResolver(f.cfg.PersistenceRoot, nil, nil, f.configLoaders)
	f.authority = sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{
		ConnectionResolver:            connectionResolver,
		OpenRunLog:                    testsetup.OpenMemoryRunLog,
		WorkspaceMembership:           f.metadata,
		ProjectWorkspaceContextReader: f.metadata,
		StoreOptions:                  storeOptions,
		Background:                    f.background,
		PromptFeed:                    f.runtimes,
		EventFeed: func(resource runtimeids.SessionResourceRef, event agentruntime.Event) {
			f.runtimes.PublishAuthorityRuntimeEvent(resource, event)
			f.events.publish()
		},
		ResourceLifecycle: f.runtimes,
		StepLifecycle:     runtimewire.NewStepLifecycle(f.runtimes),
	})
	permit := workflowexecution.NewTaskMutationCoordinator()
	dependencyCounter, err := workflowview.NewTaskDependencyCounter(f.metadata)
	if err != nil {
		t.Fatalf("new restarted Task dependency counter: %v", err)
	}
	f.starter, err = NewStarter(f.cfg.Settings, f.metadata, f.store, connectionResolver, StarterOptions{
		WorkspaceConfig:  chatcontext.NewFixedRootWorkspaceResolver(f.metadata, f.cfg.WorkspaceRoot, config.LoadOptions{}, connectionResolver.LoadWorkspace),
		RuntimeAuthority: f.authority,
		TaskDependencies: dependencyCounter,
		RuntimeClientFactory: func(_ context.Context, request runtimewire.RuntimeClientRequest) (llm.Client, error) {
			f.mu.Lock()
			f.clientRequests = append(f.clientRequests, request)
			clientErr := f.clientErr
			f.mu.Unlock()
			if clientErr != nil {
				return nil, clientErr
			}
			return f.client, nil
		},
	})
	if err != nil {
		t.Fatalf("new restarted Workflow starter: %v", err)
	}
	f.controller, err = workflowexecution.NewCurrentNodeController(
		f.store,
		f.starter,
		f.authority,
		permit,
		workflowexecution.CurrentNodeControllerConfig{
			AgentConcurrency: 1,
			ExecutionTargets: f,
		},
	)
	if err != nil {
		t.Fatalf("new restarted Current Node controller: %v", err)
	}
	f.authority.SetWorkflowSessionExecutionOwner(f.controller)
}

func (f *currentNodeRunnerFixture) waitForCurrentNode(t *testing.T, taskID runtimeids.TaskID, predicate func([]workflow.CurrentNode) bool) []workflow.CurrentNode {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), currentNodeRunnerWait)
	defer cancel()
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	for {
		changed := f.events.subscribe()
		nodes, err := f.store.ListCurrentNodes(ctx, taskID)
		if err != nil {
			t.Fatalf("list Current Nodes: %v", err)
		}
		if predicate(nodes) {
			return nodes
		}
		select {
		case <-changed:
		case <-poll.C:
		case <-ctx.Done():
			t.Fatalf("Current Nodes = %+v did not reach expected state: %v", nodes, context.Cause(ctx))
		}
	}
}

func (f *currentNodeRunnerFixture) waitForDormantRetainedSession(
	t *testing.T,
	taskID runtimeids.TaskID,
) (runtimeids.SessionID, session.SessionDescriptor) {
	t.Helper()
	nodes := f.waitForCurrentNode(t, taskID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].SessionID != nil
	})
	sessionID := *nodes[0].SessionID
	descriptor, err := session.NewOpenSessionDescriptor(sessionID)
	if err != nil {
		t.Fatalf("open retained Session descriptor: %v", err)
	}
	time.Sleep(3 * time.Minute)
	synctest.Wait()
	deadline := time.Now().Add(currentNodeRunnerWait)
	for {
		admission, admissionErr := f.authority.WithDormantSessionStore(
			context.Background(),
			descriptor,
			func(context.Context, *session.Store) error { return nil },
		)
		if admissionErr != nil {
			t.Fatalf("wait for dormant retained Session: %v", admissionErr)
		}
		if !admission.RuntimeAvailable {
			return sessionID, descriptor
		}
		if time.Now().After(deadline) {
			t.Fatal("retained Session runtime remained open")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *currentNodeRunnerFixture) appendManualCompactionReplacement(
	t *testing.T,
	descriptor session.SessionDescriptor,
) {
	t.Helper()
	_, err := f.authority.WithDormantSessionStore(
		context.Background(),
		descriptor,
		func(_ context.Context, store *session.Store) error {
			log, err := store.MaterializeEventLog()
			if err != nil {
				return err
			}
			stepID := "manual-compaction"
			_, receipt, err := log.BorrowTranscriptWriter().AppendHistoryReplacement(
				&stepID,
				session.HistoryReplacementRecord{
					Engine: "local",
					Mode:   session.CompactionModeManual,
				},
			)
			if err != nil {
				return err
			}
			if !receipt.Committed {
				return errors.New("manual compaction replacement did not commit")
			}
			return nil
		},
	)
	if err != nil {
		t.Fatalf("persist successful manual compaction replacement: %v", err)
	}
}

func (f *currentNodeRunnerFixture) waitForTaskQuiescence(t *testing.T, taskID runtimeids.TaskID) {
	t.Helper()
	deadline := time.Now().Add(currentNodeRunnerWait)
	for time.Now().Before(deadline) {
		observation, err := f.controller.ObserveWorkflowTaskExecutions([]runtimeids.TaskID{taskID})
		if err != nil {
			t.Fatalf("inspect Task quiescence: %v", err)
		}
		if observation.Quiescence[taskID] {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("Task %s did not reach Workflow execution quiescence", taskID)
}

func (f *currentNodeRunnerFixture) waitForSessionExecutionQuiescence(
	t *testing.T,
	sessionID runtimeids.SessionID,
) {
	t.Helper()
	for {
		execution, active := f.authority.SessionExecution(sessionID)
		if !active {
			return
		}
		if err := execution.Close(t.Context()); err != nil {
			t.Fatalf("wait for Session %s execution quiescence: %v", sessionID, err)
		}
	}
}

func (f *currentNodeRunnerFixture) workflowExecutionOwned(reference workflow.CurrentNodeReference) (bool, error) {
	snapshots, err := f.authority.CurrentWorkflowTaskExecutionSnapshots()
	if err != nil {
		return false, err
	}
	for _, execution := range snapshots[reference.TaskID] {
		if execution.Ref.CurrentNode.Equal(reference) {
			return true, nil
		}
	}
	return false, nil
}

func (f *currentNodeRunnerFixture) runtimeRequests() []runtimewire.RuntimeClientRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]runtimewire.RuntimeClientRequest(nil), f.clientRequests...)
}

func (f *currentNodeRunnerFixture) openRetainedRuntime(
	t *testing.T,
	sessionID runtimeids.SessionID,
) runtimeids.SessionResourceRef {
	t.Helper()
	requests := f.runtimeRequests()
	var prepared *runtimewire.RuntimeClientRequest
	for index := len(requests) - 1; index >= 0; index-- {
		if requests[index].SessionID == sessionID.String() {
			prepared = &requests[index]
			break
		}
	}
	if prepared == nil {
		t.Fatalf("runtime client was never prepared for Session %s", sessionID)
	}
	return f.openPreparedRuntime(t, context.Background(), sessionID, f.workspace, *prepared)
}

func (f *currentNodeRunnerFixture) openPreparedRuntime(t *testing.T, ctx context.Context, sessionID runtimeids.SessionID, root string, prepared runtimewire.RuntimeClientRequest) runtimeids.SessionResourceRef {
	t.Helper()
	options := sessionfixture.WorkspaceOptions(t, root, f.projectID, f.client, launch.RuntimeSettings{
		ActiveSettings: prepared.ActiveSettings, EnabledTools: prepared.EnabledTools,
		Source:           config.SourceReport{Sources: prepared.Sources},
		QuestionsEnabled: true, AutoCompactionEnabled: true,
	})
	options.MainWorkspaceRoot = f.workspace
	plan := sessionfixture.Plan(t, options)
	attachment, err := f.authority.OpenRuntime(ctx, sessionruntime.RuntimeOpenRequest{SessionID: sessionID, Runtime: &plan})
	if err != nil {
		t.Fatalf("open retained runtime: %v", err)
	}

	return attachment
}

func (f *currentNodeRunnerFixture) retainedRuntimeCompactionMode(
	t *testing.T,
	sessionID runtimeids.SessionID,
) string {
	t.Helper()
	var mode string
	if err := f.authority.WithCurrentRuntime(
		context.Background(),
		sessionID,
		func(_ context.Context, engine *agentruntime.Engine) error {
			mode = engine.CompactionMode()
			return nil
		},
	); err != nil {
		t.Fatalf("inspect retained runtime compaction mode: %v", err)
	}
	return mode
}

func (f *currentNodeRunnerFixture) failWhenWorkflowAssignmentPersists(
	t *testing.T,
	identity string,
	cause error,
) *atomic.Bool {
	t.Helper()
	matched := new(atomic.Bool)
	f.persistenceGate.FailWhen(func(snapshot session.PersistedStoreSnapshot) bool {
		assignment := snapshot.Meta.ActiveWorkflowAssignmentState
		if assignment == nil ||
			assignment.Identity == nil ||
			*assignment.Identity != identity {
			return false
		}
		matched.Store(true)
		return true
	}, cause)
	return matched
}

func (f *currentNodeRunnerFixture) onlyProjectSessionMeta(t *testing.T) session.Meta {
	t.Helper()
	sessionIDs, err := f.metadata.ListProjectSessionIDs(context.Background(), f.projectID)
	if err != nil {
		t.Fatalf("list project sessions: %v", err)
	}
	if len(sessionIDs) != 1 {
		t.Fatalf("project Session IDs = %+v, want exactly one", sessionIDs)
	}
	record, err := f.metadata.ResolvePersistedSession(context.Background(), sessionIDs[0])
	if err != nil {
		t.Fatalf("resolve project Session: %v", err)
	}
	if record.Meta == nil {
		t.Fatal("resolved project Session metadata is absent")
	}
	return *record.Meta
}

func (f *currentNodeRunnerFixture) workflowAssignmentRecordCount(
	t *testing.T,
	sessionID runtimeids.SessionID,
) int {
	t.Helper()
	record, err := f.metadata.ResolvePersistedSession(context.Background(), sessionID.String())
	if err != nil {
		t.Fatalf("resolve persisted Session %s: %v", sessionID, err)
	}
	store, err := session.Open(record.SessionDir, f.metadata.AuthoritativeSessionStoreOptions()...)
	if err != nil {
		t.Fatalf("open persisted Session %s: %v", sessionID, err)
	}
	var count int
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize event log for Session %s: %v", sessionID, err)
	}
	const recordsPerWindow = 128
	window, err := eventLog.ReadRecentRecords(recordsPerWindow)
	if err != nil {
		t.Fatalf("read workflow assignment records for Session %s: %v", sessionID, err)
	}
	for {
		for _, event := range window.Records {
			payload, payloadErr := event.Payload()
			if payloadErr != nil {
				t.Fatalf("read workflow assignment event for Session %s: %v", sessionID, payloadErr)
			}
			message, ok := payload.(session.MessageRecord)
			if ok &&
				message.MessageType != nil &&
				*message.MessageType == session.MessageTypeWorkflowMode {
				count++
			}
		}
		if window.ReachedStart {
			break
		}
		seen := 0
		window, err = eventLog.ReadSegmentBackward(window.StartOffset, func(session.EventRecord) bool {
			seen++
			return seen == recordsPerWindow
		})
		if err != nil {
			t.Fatalf("read older workflow assignment records for Session %s: %v", sessionID, err)
		}
	}
	return count
}

func (f *currentNodeRunnerFixture) waitForModelRequests(t *testing.T, count int) []llm.Request {
	t.Helper()
	for {
		changed := f.client.RequestChanges()
		if len(f.client.Requests()) >= count {
			break
		}
		select {
		case <-changed:
		case <-t.Context().Done():
			t.Fatalf("model requests = %d, want %d: %v", len(f.client.Requests()), count, context.Cause(t.Context()))
		}
	}
	requests := f.client.Requests()
	if len(requests) != count {
		t.Fatalf("model requests = %d, want %d", len(requests), count)
	}
	return requests
}

func (f *currentNodeRunnerFixture) waitForManualCompaction(
	t *testing.T,
	sessionID runtimeids.SessionID,
	client *compactingScriptedClient,
) {
	t.Helper()
	for {
		changed := f.events.subscribe()
		record, err := f.metadata.ResolvePersistedSession(t.Context(), sessionID.String())
		if err != nil {
			t.Fatalf("resolve manually compacted Session: %v", err)
		}
		if len(client.CompactionCalls()) == 1 && record.Meta != nil &&
			record.Meta.ActiveWorkflowAssignmentState != nil && record.Meta.ActiveWorkflowAssignmentState.Identity == nil {
			return
		}
		select {
		case <-changed:
		case <-t.Context().Done():
			t.Fatalf("manual compaction did not clear Workflow assignment: %v", context.Cause(t.Context()))
		}
	}
}

func (f *currentNodeRunnerFixture) waitForAssistantFinal(
	t *testing.T,
	sessionID runtimeids.SessionID,
	text string,
) {
	t.Helper()
	for {
		changed := f.events.subscribe()
		found := false
		err := f.authority.WithCurrentRuntime(
			context.Background(),
			sessionID,
			func(_ context.Context, engine *agentruntime.Engine) error {
				page, err := engine.TranscriptNewestSegmentPage()
				if err != nil {
					return err
				}
				for _, row := range agentruntime.TranscriptCommittedRowFactsFromSnapshot(page.Snapshot) {
					if row.Kind == agentruntime.TranscriptCommittedRowFactAssistant &&
						row.Assistant != nil &&
						row.Assistant.Phase == llm.MessagePhaseFinal &&
						row.Assistant.Text == text {
						found = true
						return nil
					}
				}
				return nil
			},
		)
		if err != nil {
			t.Fatalf("read retained Session transcript: %v", err)
		}
		if found {
			return
		}
		select {
		case <-changed:
		case <-t.Context().Done():
			t.Fatalf("assistant final %q was not persisted in Session %s: %v", text, sessionID, context.Cause(t.Context()))
		}
	}
}

func (f *currentNodeRunnerFixture) conversationState(
	t *testing.T,
	taskID runtimeids.TaskID,
	source workflow.CurrentNodeReference,
	sessionID runtimeids.SessionID,
) currentNodeRunnerConversationState {
	t.Helper()
	nodes, err := f.store.ListCurrentNodes(context.Background(), taskID)
	if err != nil {
		t.Fatalf("list Current Nodes: %v", err)
	}
	approvals, err := f.store.ListPendingApprovals(context.Background(), taskID)
	if err != nil {
		t.Fatalf("list pending Approvals: %v", err)
	}
	association, err := f.store.LatestTaskSessionForNode(context.Background(), source)
	if err != nil {
		t.Fatalf("resolve retained source Session: %v", err)
	}
	target, err := f.metadata.ResolveOptionalSessionExecutionTarget(context.Background(), sessionID.String())
	if err != nil {
		t.Fatalf("resolve execution target: %v", err)
	}
	history, err := f.metadata.ReadPromptHistory(context.Background(), sessionID.String())
	if err != nil {
		t.Fatalf("read prompt history: %v", err)
	}
	return currentNodeRunnerConversationState{
		nodes:       nodes,
		approvals:   approvals,
		association: association,
		target:      target,
		history:     history,
	}
}

func assertConversationWorkflowStateUnchanged(
	t *testing.T,
	before, after currentNodeRunnerConversationState,
) {
	t.Helper()
	if !reflect.DeepEqual(after.nodes, before.nodes) {
		t.Fatalf("Current Nodes after continuation = %+v, want unchanged %+v", after.nodes, before.nodes)
	}
	if !reflect.DeepEqual(after.approvals, before.approvals) {
		t.Fatalf("pending Approvals after continuation = %+v, want unchanged %+v", after.approvals, before.approvals)
	}
	if !reflect.DeepEqual(after.association, before.association) {
		t.Fatalf("retained source association after continuation = %+v, want unchanged %+v", after.association, before.association)
	}
	if !reflect.DeepEqual(after.target, before.target) {
		t.Fatalf("execution target after continuation = %+v, want unchanged %+v", after.target, before.target)
	}
}

func (f *currentNodeRunnerFixture) runHeadlessOrdinaryContinuation(
	t *testing.T,
	sessionID runtimeids.SessionID,
	prompt string,
	answer string,
) (string, int) {
	t.Helper()
	provider, err := modelstub.StartScriptedResponsesStub(modelstub.Script{
		Steps: []modelstub.ScriptStep{
			modelstub.ToolBatch("inspect", llm.ToolCall{
				ID:    "ordinary-tool",
				Name:  string(toolspec.ToolExecCommand),
				Input: json.RawMessage(`{"cmd":"true"}`),
			}),
			modelstub.FinalAnswer(answer),
		},
	})
	if err != nil {
		t.Fatalf("start scripted Responses provider: %v", err)
	}
	t.Cleanup(func() { _ = provider.Stop() })
	definition := f.cfg.Settings.Connections[(*f.cfg.Settings.Connection)[0]]
	definition.Endpoint = textutil.Value(provider.URL())
	f.cfg.Settings.Connections[(*f.cfg.Settings.Connection)[0]] = definition
	f.cfg.Settings = testsetup.WriteProviderSettings(t, f.cfg.PersistenceRoot, f.cfg.Settings)
	f.runtimes.WithAttentionNotifications(attentionnotify.NewBroker(), testsetup.SessionNavigationBinding)
	liveRunObserver := runtimecontrol.NewService(f.authority, f.metadata).
		WithLiveWatchPromptSources(f.runtimes, f.runtimes)
	headless := runprompt.NewInProcessRunPromptClient(runprompt.HeadlessBootstrap{
		Operations: sessionfixture.Operations(t),
		Metadata:   f.metadata,
		SessionLaunch: sessionlaunch.NewService(launch.Planner{
			Config:            f.cfg,
			ContainerDir:      filepath.Join(f.cfg.PersistenceRoot, "projects", f.projectID, "sessions"),
			StoreOptions:      f.metadata.AuthoritativeSessionStoreOptions(),
			PersistedSessions: f.metadata,
			ExecutionTargets:  f.metadata,
			SessionProjects:   f.metadata, ManagedWorktreeRoots: f.metadata,
		}, sessionlaunch.ChatSettingsOwner{}, nil),
		PromptHistory:    f.metadata,
		RuntimeAuthority: f.authority,
		LiveRunObserver:  liveRunObserver,
	})
	response, err := headless.RunPrompt(context.Background(), requestfixture.RunPrompt(t, serverapi.RunPromptRequest{
		Intent: serverapi.OpenExistingSessionLaunchIntent(sessionID),
		Prompt: prompt,
	}), nil)
	if err != nil {
		t.Fatalf("headless ordinary continuation: %v", err)
	}
	if response == nil {
		t.Fatal("headless ordinary continuation returned no response")
	}
	return response.GetFinalAnswer(), provider.ScriptedRequestCount()
}

func (f *currentNodeRunnerFixture) waitForPendingApproval(t *testing.T, taskID runtimeids.TaskID) workflow.PendingApproval {
	t.Helper()
	for {
		changed := f.events.subscribe()
		approvals, err := f.store.ListPendingApprovals(context.Background(), taskID)
		if err != nil {
			t.Fatalf("list pending Approvals: %v", err)
		}
		if len(approvals) == 1 {
			return approvals[0]
		}
		select {
		case <-changed:
		case <-t.Context().Done():
			t.Fatalf("pending Approvals = %+v, want exactly one: %v", approvals, context.Cause(t.Context()))
		}
	}
}

func requireToolCompletionRequests(t *testing.T, requests []llm.Request) {
	t.Helper()
	for index, request := range requests {
		if request.StructuredOutput != nil {
			t.Fatalf("request %d changed retained completion mode to structured output", index+1)
		}
		if !requestAdvertisesTool(request, toolspec.ToolCompleteNode) {
			t.Fatalf("request %d omitted retained complete_node tool: %+v", index+1, request.Tools)
		}
	}
}

type indexedWorkflowAssignment struct {
	index      int
	sourcePath string
}

func workflowAssignments(request llm.Request) []indexedWorkflowAssignment {
	assignments := make([]indexedWorkflowAssignment, 0, 2)
	for index, item := range request.Items {
		if item.Type != llm.ResponseItemTypeMessage ||
			item.Role == nil ||
			*item.Role != llm.RoleDeveloper ||
			item.MessageType == nil ||
			*item.MessageType != llm.MessageTypeWorkflowMode ||
			item.SourcePath == nil {
			continue
		}
		assignments = append(assignments, indexedWorkflowAssignment{
			index:      index,
			sourcePath: *item.SourcePath,
		})
	}
	return assignments
}

func requireToolOutputBeforeAssignment(
	t *testing.T,
	request llm.Request,
	callID string,
	assignment indexedWorkflowAssignment,
) {
	t.Helper()
	for index, item := range request.Items {
		if item.Type == llm.ResponseItemTypeFunctionCallOutput &&
			item.CallID != nil &&
			*item.CallID == callID {
			if index >= assignment.index {
				t.Fatalf("tool output index = %d, assignment index = %d; want tool output first", index, assignment.index)
			}
			return
		}
	}
	t.Fatalf("request omitted tool output for call %q", callID)
}

func TestCurrentNodeAgentStartsFreshSessionWithLatestRoleAndCompletionContract(t *testing.T) {
	f := newMemoryCurrentNodeRunnerFixture(t, ScriptedFinalAnswer(`{"commentary":"done"}`))
	writeWorkflowContextFixture(t, f)
	workflowID := createCurrentNodeAgentWorkflow(t, f.store)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)

	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].Scheduling == nil
	})
	if count, err := f.store.CountTaskSessions(context.Background(), task.ID); err != nil || count != 1 {
		t.Fatalf("retained Session count = %d, %v; want one", count, err)
	}
	requests := f.runtimeRequests()
	if len(requests) == 0 {
		t.Fatal("runtime client was never prepared")
	}
	for _, request := range requests {
		if request.ActiveSettings.Model != "workflow-coder" {
			t.Fatalf("runtime client request model = %q, want latest coder role settings", request.ActiveSettings.Model)
		}
	}
	if len(f.client.Requests()) != 1 {
		t.Fatalf("model requests = %d, want one workflow turn", len(f.client.Requests()))
	}
	modelRequests := f.client.Requests()
	if len(modelRequests) != 1 || modelRequests[0].StructuredOutput == nil {
		t.Fatalf("model requests = %+v, want structured Current Node completion contract", modelRequests)
	}
	baseContextTypes := make([]llm.MessageType, 0, 5)
	assignmentIndex := -1
	for index, item := range modelRequests[0].Items {
		if item.Type == llm.ResponseItemTypeMessage &&
			item.Role != nil &&
			*item.Role == llm.RoleDeveloper &&
			item.MessageType != nil {
			if *item.MessageType == llm.MessageTypeWorkflowMode {
				assignmentIndex = index
				continue
			}
			baseContextTypes = append(baseContextTypes, *item.MessageType)
		}
	}
	assignments := workflowAssignments(modelRequests[0])
	wantBaseContextTypes := []llm.MessageType{
		llm.MessageTypeSkills,
		llm.MessageTypeAgentsMD,
		llm.MessageTypeAgentsMD,
		llm.MessageTypeEnvironment,
	}
	if !slices.Equal(baseContextTypes, wantBaseContextTypes) {
		t.Fatalf("fresh workflow request base context types = %v, want %v", baseContextTypes, wantBaseContextTypes)
	}
	if len(assignments) != 1 || assignmentIndex != assignments[0].index || assignmentIndex <= len(baseContextTypes)-1 {
		t.Fatalf("fresh workflow request assignment = index %d/%+v after base context %v, want exactly one assignment last", assignmentIndex, assignments, baseContextTypes)
	}
	meta := f.onlyProjectSessionMeta(t)
	if meta.Continuation == nil || meta.Continuation.AgentRole == nil || *meta.Continuation.AgentRole != "coder" {
		t.Fatalf("fresh workflow Session continuation = %+v, want persisted coder identity", meta.Continuation)
	}
}

func TestCurrentNodeAgentSeedsProjectWorkspacesBeforeFirstRestoredRequest(t *testing.T) {
	f := newMemoryCurrentNodeRunnerFixture(t, ScriptedFinalAnswer(`{"commentary":"done"}`))
	if _, err := f.metadata.AttachWorkspaceToProject(context.Background(), f.projectID, t.TempDir()); err != nil {
		t.Fatalf("attach second Project Workspace: %v", err)
	}
	workflowID := createCurrentNodeAgentWorkflow(t, f.store)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)

	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].Scheduling == nil
	})
	requests := f.client.Requests()
	if len(requests) != 1 {
		t.Fatalf("model requests = %d, want one Workflow turn", len(requests))
	}
	var workspaceReminderCount int
	var workspaceReminderIndex, assignmentIndex int
	var hasWorkspaceReminder, hasAssignment bool
	for index, item := range requests[0].Items {
		if item.Type != llm.ResponseItemTypeMessage ||
			item.Role == nil ||
			*item.Role != llm.RoleDeveloper ||
			item.MessageType == nil {
			continue
		}
		switch *item.MessageType {
		case llm.MessageTypeWorkspaces:
			workspaceReminderCount++
			workspaceReminderIndex = index
			hasWorkspaceReminder = true
		case llm.MessageTypeWorkflowMode:
			assignmentIndex = index
			hasAssignment = true
		}
	}
	if workspaceReminderCount != 1 || !hasAssignment || !hasWorkspaceReminder ||
		assignmentIndex <= workspaceReminderIndex {
		t.Fatalf(
			"first Workflow request Workspaces reminder/assignment = %d/%d/%d, want one reminder before assignment",
			workspaceReminderCount,
			workspaceReminderIndex,
			assignmentIndex,
		)
	}
}

func TestCompletedWorkflowSessionAllowsOrdinaryHeadlessContinuation(t *testing.T) {
	f := newCurrentNodeRunnerFixtureWithLoadOptions(
		t, config.LoadOptions{},
		ScriptedFinalAnswer(`{"transition":"next","commentary":"ready for approval"}`),
		ScriptedToolBatch("inspect", llm.ToolCall{
			ID:    "inspect",
			Name:  string(toolspec.ToolExecCommand),
			Input: json.RawMessage(`{"cmd":"true"}`),
		}),
		ScriptedFinalAnswer("ordinary answer"),
	)
	workflowID := createCurrentNodeLinearWorkflow(
		t,
		f.store,
		"Completed Session continuation",
		[]currentNodeWorkflowStep{
			{kind: workflow.NodeKindAgent, role: "coder", prompt: "Complete the first node."},
			{kind: workflow.NodeKindAgent, role: "coder", prompt: "Continue after approval."},
		},
		[]currentNodeLinearTransition{{
			id:               "next",
			mode:             workflow.ContextModeContinueSession,
			requiresApproval: true,
		}},
	)
	task := f.createTask(t, workflowID)
	source := f.startTask(t, task)
	approval := f.waitForPendingApproval(t, task.ID)
	f.waitForTaskQuiescence(t, task.ID)
	association, err := f.store.LatestTaskSessionForNode(context.Background(), source)
	if err != nil {
		t.Fatalf("resolve retained source Session: %v", err)
	}
	sessionID := association.SessionID

	before := f.conversationState(t, task.ID, source, sessionID)
	prompt := "continue this ordinary conversation"

	result, providerRequests := f.runHeadlessOrdinaryContinuation(t, sessionID, prompt, "ordinary answer")
	if result != "ordinary answer" {
		t.Fatalf("headless response = %q, want ordinary answer", result)
	}
	after := f.conversationState(t, task.ID, source, sessionID)
	assertConversationWorkflowStateUnchanged(t, before, after)
	if len(after.approvals) != 1 ||
		after.approvals[0].ID != approval.ID ||
		!after.approvals[0].Source.Equal(source) {
		t.Fatalf("pending Approvals after continuation = %+v, want unchanged Approval %+v", after.approvals, approval)
	}
	if len(after.history) != len(before.history)+1 || after.history[len(after.history)-1] != prompt {
		t.Fatalf("prompt history after continuation = %+v, want %q appended to %+v", after.history, prompt, before.history)
	}
	if got := len(f.client.Requests()); got != 1 {
		t.Fatalf("Workflow model requests = %d, want one initial Workflow request", got)
	}
	if providerRequests != 2 {
		t.Fatalf("ordinary continuation provider requests = %d, want tool step plus final answer", providerRequests)
	}
}

func TestIdleContinuationOrdersAcceptanceAgainstSameSessionApproval(t *testing.T) {
	successor := testsetup.NewStartBarrier()
	next := ScriptedFinalAnswer(`{"commentary":"done"}`)
	next.BeforeResponse = successor.ArriveAndWait
	f := newCurrentNodeRunnerFixture(t,
		ScriptedFinalAnswer(`{"transition":"next","commentary":"ready"}`),
		ScriptedFinalAnswer("ordinary answer"), next,
	)
	defer successor.Unblock()
	workflowID := createCurrentNodeLinearWorkflow(t, f.store, "Continue the retained Session",
		[]currentNodeWorkflowStep{
			{kind: workflow.NodeKindAgent, role: "coder", prompt: "Request approval."},
			{kind: workflow.NodeKindAgent, role: "coder", prompt: "Continue after approval."},
		}, []currentNodeLinearTransition{{id: "next", mode: workflow.ContextModeContinueSession, requiresApproval: true}})
	task := f.createTask(t, workflowID)
	source := f.startTask(t, task)
	approval := f.waitForPendingApproval(t, task.ID)
	f.waitForTaskQuiescence(t, task.ID)
	association, err := f.store.LatestTaskSessionForNode(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	id := association.SessionID
	f.openRetainedRuntime(t, id)
	descriptor, err := session.NewOpenSessionDescriptor(id)
	if err != nil {
		t.Fatal(err)
	}
	makeInput := func(itemID runtimeids.QueueItemID, text string) sessionruntime.ContinuationInput {
		resource, err := f.authority.PrepareIdleContinuation(t.Context(), id, sessionruntime.AgentExecutionRequest{Descriptor: descriptor, Resource: sessionruntime.CurrentAgentResource{}})
		if err != nil || resource == nil {
			t.Fatalf("prepare idle candidate: %v, %v", resource, err)
		}
		return sessionruntime.ContinuationInput{Session: id, Idle: true, Resource: resource,
			Message: agentruntime.QueuedUserInput{ID: itemID.String(), ExecutionText: text, CanonicalPresentation: text}}
	}
	firstID := runtimeids.NewQueueItemID()
	handle, changed, err := f.authority.AcceptContinuation(t.Context(), makeInput(firstID, "before Approval"))
	if err != nil || changed || handle.Item.ID != firstID.String() {
		t.Fatalf("ordinary acceptance before Approval: %v, %v, %v", handle, changed, err)
	}
	if err := handle.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.waitForAssistantFinal(t, id, "ordinary answer")

	ctx, cancel := context.WithTimeout(t.Context(), currentNodeRunnerWait)
	defer cancel()
	preparing := testsetup.NewStartBarrier()
	defer preparing.Unblock()
	stale := testsetup.Start(func() (*runtimepb.LiveSteerSuccess, error) {
		return runprompt.LiveSteer(ctx, runprompt.HeadlessBootstrap{
			Metadata: f.metadata, RuntimeAuthority: f.authority, PromptHistory: f.metadata,
			ResolveSessionLaunch: func(ctx context.Context, _ string) (*sessionlaunch.Service, error) {
				if err := preparing.ArriveAndWait(ctx); err != nil {
					return nil, err
				}
				return sessionlaunch.NewService(launch.Planner{
					Config: f.cfg, ContainerDir: filepath.Join(f.cfg.PersistenceRoot, "projects", f.projectID, "sessions"),
					StoreOptions: f.metadata.AuthoritativeSessionStoreOptions(), PersistedSessions: f.metadata,
					ExecutionTargets: f.metadata, SessionProjects: f.metadata, ManagedWorktreeRoots: f.metadata,
				}, sessionlaunch.ChatSettingsOwner{}, nil), nil
			},
		}, &runtimepb.LiveSteerRequest{
			SessionId: requestfixture.Selector(t, id.String()), QueueItemId: runtimeids.NewQueueItemID().String(), Text: "stale send",
		})
	})
	select {
	case <-preparing.Entered():
	case result := <-stale:
		t.Fatalf("send did not begin ordinary idle preparation: %+v", result)
	case <-ctx.Done():
		t.Fatal("send did not begin ordinary idle preparation")
	}
	if _, err := f.controller.ApplyPendingApproval(ctx, approval.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-successor.Entered():
	case <-ctx.Done():
		t.Fatal("replacement Workflow execution did not start")
	}
	running, live := f.authority.SessionExecution(id)
	if !live {
		t.Fatal("successor did not use the retained Session")
	}
	ref, scoped := running.Scope().Workflow()
	if !scoped || ref.CurrentNode.Equal(source) {
		t.Fatalf("same-Session successor scope = %+v", running.Scope())
	}
	preparing.Unblock()
	select {
	case result := <-stale:
		if result.Value != nil || !errors.Is(result.Err, serverapi.ErrWorkflowSteerScopeClosed) {
			t.Fatalf("stale send after Approval = %+v", result)
		}
	case <-ctx.Done():
		t.Fatal("stale send did not reject")
	}
}

func TestSteerDuringWorkflowAssignmentToActiveChat(t *testing.T) {
	gate := newActualManualCompactionResponseGate()
	chat := ScriptedFinalAnswer("ordinary answer")
	chat.BeforeResponse = gate.beforeResponse
	f := newCurrentNodeRunnerFixture(t,
		ScriptedFinalAnswer(`{"transition":"next","commentary":"ready"}`),
		chat, ScriptedFinalAnswer("follow-up answer"), ScriptedFinalAnswer(`{"commentary":"done"}`),
	)
	t.Cleanup(gate.releaseResponse)
	workflowID := createCurrentNodeLinearWorkflow(t, f.store, "Workflow during Chat",
		[]currentNodeWorkflowStep{
			{kind: workflow.NodeKindAgent, role: "coder", prompt: "Request approval."},
			{kind: workflow.NodeKindAgent, role: "coder", prompt: "Continue after approval."},
		}, []currentNodeLinearTransition{{id: "next", mode: workflow.ContextModeContinueSession, requiresApproval: true}})
	task := f.createTask(t, workflowID)
	source := f.startTask(t, task)
	approval := f.waitForPendingApproval(t, task.ID)
	f.waitForTaskQuiescence(t, task.ID)
	association, err := f.store.LatestTaskSessionForNode(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	id := association.SessionID
	f.openRetainedRuntime(t, id)
	service := runtimecontrol.NewService(f.authority, f.metadata).WithPromptHistoryStore(f.metadata)
	steer := func(text string) {
		t.Helper()
		result, err := service.AdmitChatUserTurn(t.Context(), id.String(), runtimeinput.PendingWorkLaneSteer,
			runtimecontrol.PreparedUserTurn{QueueItemID: runtimeids.NewQueueItemID().String(), ExecutionText: text, HistoryText: text})
		if err != nil || !result.Accepted {
			t.Fatalf("steer %q: %+v, %v", text, result, err)
		}
	}
	steer("ordinary conversation")
	gate.wait(t)
	applied := make(chan error, 1)
	go func() {
		_, err := f.controller.ApplyPendingApproval(t.Context(), approval.ID)
		applied <- err
	}()
	// Approval commits the successor before assignment waits for the open model step.
	for deadline := time.Now().Add(currentNodeRunnerWait); ; {
		node, err := f.store.ResolveCurrentSessionNode(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if node != nil && !node.Reference.Equal(source) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("successor did not acquire the open Session: %+v", node)
		}
		time.Sleep(time.Millisecond)
	}
	steer("first follow-up")
	steer("second follow-up")
	gate.releaseResponse()
	if err := <-applied; err != nil {
		t.Fatal(err)
	}
	next := f.waitForModelRequests(t, 3)[2]
	var messages []string
	for _, item := range next.Items {
		if item.Role != nil && *item.Role == llm.RoleUser && item.Content != nil {
			messages = append(messages, *item.Content)
		}
	}
	if !reflect.DeepEqual(messages, []string{"ordinary conversation", "first follow-up", "second follow-up"}) {
		t.Fatalf("model saw user messages %q", messages)
	}
}

func TestCompletedWorkflowSessionAllowsOrdinaryInteractiveContinuation(t *testing.T) {
	f := newCurrentNodeRunnerFixture(
		t,
		ScriptedFinalAnswer(`{"transition":"next","commentary":"ready for approval"}`),
		ScriptedToolBatch("inspect", llm.ToolCall{
			ID:    "inspect",
			Name:  string(toolspec.ToolExecCommand),
			Input: json.RawMessage(`{"cmd":"true"}`),
		}),
		ScriptedFinalAnswer("ordinary answer"),
	)
	workflowID := createCurrentNodeLinearWorkflow(
		t,
		f.store,
		"Completed Session interactive continuation",
		[]currentNodeWorkflowStep{
			{kind: workflow.NodeKindAgent, role: "coder", prompt: "Complete the first node."},
			{kind: workflow.NodeKindAgent, role: "coder", prompt: "Continue after approval."},
		},
		[]currentNodeLinearTransition{{
			id:               "next",
			mode:             workflow.ContextModeContinueSession,
			requiresApproval: true,
		}},
	)
	task := f.createTask(t, workflowID)
	source := f.startTask(t, task)
	approval := f.waitForPendingApproval(t, task.ID)
	f.waitForTaskQuiescence(t, task.ID)
	association, err := f.store.LatestTaskSessionForNode(context.Background(), source)
	if err != nil {
		t.Fatalf("resolve retained source Session: %v", err)
	}
	sessionID := association.SessionID
	before := f.conversationState(t, task.ID, source, sessionID)
	f.openRetainedRuntime(t, sessionID)

	service := runtimecontrol.NewService(f.authority, nil).
		WithPromptHistoryStore(f.metadata)
	response, err := service.SubmitUserTurn(
		context.Background(),
		&runtimepb.SubmitUserTurnRequest{QueueItemId: runtimeids.NewQueueItemID().String(), SessionId: sessionID.String(),
			Input: &runtimepb.UserTurnInput{Input: &runtimepb.UserTurnInput_Text{Text: "continue ordinary conversation"}},
		},
	)
	if err != nil {
		t.Fatalf("interactive ordinary continuation: %v", err)
	}
	if response == nil || response.GetQueued() == nil || response.GetQueued().GetQueueItemId() == "" {
		t.Fatalf("interactive continuation response = %+v, want queued acceptance", response)
	}
	f.waitForModelRequests(t, 3)
	f.waitForAssistantFinal(t, sessionID, "ordinary answer")
	for index, request := range f.client.Requests() {
		for _, item := range request.Items {
			if item.MessageType != nil && (*item.MessageType == llm.MessageTypeHeadlessMode || *item.MessageType == llm.MessageTypeHeadlessModeExit) {
				t.Fatalf("request %d received unexpected headless transition %s", index+1, *item.MessageType)
			}
		}
	}

	after := f.conversationState(t, task.ID, source, sessionID)
	assertConversationWorkflowStateUnchanged(t, before, after)
	if len(after.approvals) != 1 ||
		after.approvals[0].ID != approval.ID ||
		!after.approvals[0].Source.Equal(source) {
		t.Fatalf("pending Approvals after continuation = %+v, want unchanged Approval %+v", after.approvals, approval)
	}
	if len(after.history) != len(before.history)+1 ||
		after.history[len(after.history)-1] != "continue ordinary conversation" {
		t.Fatalf("prompt history after continuation = %+v, want one ordinary prompt appended to %+v", after.history, before.history)
	}
}

func TestWorkflowMovedPastSessionAllowsOrdinaryHeadlessContinuation(t *testing.T) {
	f := newCurrentNodeRunnerFixtureWithLoadOptions(
		t, config.LoadOptions{},
		ScriptedFinalAnswer(`{"transition":"next","commentary":"source complete"}`),
		ScriptedFinalAnswer(`{"commentary":"successor complete"}`),
	)
	workflowID := createCurrentNodeLinearWorkflow(
		t,
		f.store,
		"Moved Session continuation",
		[]currentNodeWorkflowStep{
			{kind: workflow.NodeKindAgent, role: "coder", prompt: "Complete the source node."},
			{kind: workflow.NodeKindAgent, role: "coder", prompt: "Complete the successor node."},
		},
		[]currentNodeLinearTransition{{
			id:   "next",
			mode: workflow.ContextModeNewSession,
		}},
	)
	task := f.createTask(t, workflowID)
	source := f.startTask(t, task)
	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && !nodes[0].Reference.Equal(source)
	})
	f.waitForTaskQuiescence(t, task.ID)
	association, err := f.store.LatestTaskSessionForNode(context.Background(), source)
	if err != nil {
		t.Fatalf("resolve retained source Session: %v", err)
	}
	sessionID := association.SessionID
	if count, err := f.store.CountTaskSessions(context.Background(), task.ID); err != nil || count != 2 {
		t.Fatalf("Task Session count after Workflow movement = %d, %v; want source and successor Sessions", count, err)
	}
	before := f.conversationState(t, task.ID, source, sessionID)
	prompt := "continue the old ordinary conversation"

	result, providerRequests := f.runHeadlessOrdinaryContinuation(t, sessionID, prompt, "ordinary answer")
	if result != "ordinary answer" {
		t.Fatalf("headless old retained Session response = %q, want ordinary answer", result)
	}
	after := f.conversationState(t, task.ID, source, sessionID)
	assertConversationWorkflowStateUnchanged(t, before, after)
	if len(after.history) != len(before.history)+1 || after.history[len(after.history)-1] != prompt {
		t.Fatalf("prompt history after continuation = %+v, want %q appended to %+v", after.history, prompt, before.history)
	}
	if got := len(f.client.Requests()); got != 2 {
		t.Fatalf("Workflow model requests = %d, want source and successor turns only", got)
	}
	if providerRequests != 2 {
		t.Fatalf("ordinary continuation provider requests = %d, want tool step plus final answer", providerRequests)
	}
}

func TestWorkflowMovedPastSessionAllowsOrdinaryInteractiveContinuation(t *testing.T) {
	f := newCurrentNodeRunnerFixture(
		t,
		ScriptedFinalAnswer(`{"transition":"next","commentary":"source complete"}`),
		ScriptedFinalAnswer(`{"commentary":"successor complete"}`),
		ScriptedToolBatch("inspect", llm.ToolCall{
			ID:    "inspect-old-session",
			Name:  string(toolspec.ToolExecCommand),
			Input: json.RawMessage(`{"cmd":"true"}`),
		}),
		ScriptedFinalAnswer("ordinary answer"),
	)
	workflowID := createCurrentNodeLinearWorkflow(
		t,
		f.store,
		"Moved Session interactive continuation",
		[]currentNodeWorkflowStep{
			{kind: workflow.NodeKindAgent, role: "coder", prompt: "Complete the source node."},
			{kind: workflow.NodeKindAgent, role: "coder", prompt: "Complete the successor node."},
		},
		[]currentNodeLinearTransition{{
			id:   "next",
			mode: workflow.ContextModeNewSession,
		}},
	)
	task := f.createTask(t, workflowID)
	source := f.startTask(t, task)
	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && !nodes[0].Reference.Equal(source)
	})
	f.waitForTaskQuiescence(t, task.ID)
	association, err := f.store.LatestTaskSessionForNode(context.Background(), source)
	if err != nil {
		t.Fatalf("resolve retained source Session: %v", err)
	}
	sessionID := association.SessionID
	if count, err := f.store.CountTaskSessions(context.Background(), task.ID); err != nil || count != 2 {
		t.Fatalf("Task Session count after Workflow movement = %d, %v; want source and successor Sessions", count, err)
	}
	before := f.conversationState(t, task.ID, source, sessionID)
	f.openRetainedRuntime(t, sessionID)

	service := runtimecontrol.NewService(f.authority, nil).
		WithPromptHistoryStore(f.metadata)
	response, err := service.SubmitUserTurn(
		context.Background(),
		&runtimepb.SubmitUserTurnRequest{QueueItemId: runtimeids.NewQueueItemID().String(), SessionId: sessionID.String(),
			Input: &runtimepb.UserTurnInput{Input: &runtimepb.UserTurnInput_Text{Text: "continue the old ordinary conversation"}},
		},
	)
	if err != nil {
		t.Fatalf("interactive old retained Session continuation: %v", err)
	}
	if response == nil || response.GetQueued() == nil || response.GetQueued().GetQueueItemId() == "" {
		t.Fatalf("interactive old retained Session response = %+v, want queued acceptance", response)
	}
	f.waitForModelRequests(t, 4)
	f.waitForAssistantFinal(t, sessionID, "ordinary answer")
	after := f.conversationState(t, task.ID, source, sessionID)
	assertConversationWorkflowStateUnchanged(t, before, after)
	if len(after.history) != len(before.history)+1 ||
		after.history[len(after.history)-1] != "continue the old ordinary conversation" {
		t.Fatalf("prompt history after continuation = %+v, want one ordinary prompt appended to %+v", after.history, before.history)
	}
}

func writeWorkflowContextFixture(t *testing.T, f *currentNodeRunnerFixture) {
	t.Helper()
	for path, content := range map[string]string{
		filepath.Join(f.cfg.PersistenceRoot, "AGENTS.md"):                                        "global workflow instructions",
		filepath.Join(f.workspace, "AGENTS.md"):                                                  "workspace workflow instructions",
		filepath.Join(f.workspace, config.ConfigDirName, "skills", "workflow-skill", "SKILL.md"): "---\nname: workflow-skill\ndescription: workflow test skill\n---\n\n# Body\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("create workflow context directory: %v", err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write workflow context fixture: %v", err)
		}
	}
}

func TestCurrentNodeAgentWritesToSiblingWorkspaceThroughCreatedRuntime(t *testing.T) {
	sibling := t.TempDir()
	target := filepath.Join(sibling, "workflow.txt")
	if err := os.WriteFile(target, []byte("before\n"), 0o644); err != nil {
		t.Fatalf("write workflow sibling fixture: %v", err)
	}
	input, err := json.Marshal(map[string]string{
		"path":       target,
		"old_string": "before",
		"new_string": "workflow sibling",
	})
	if err != nil {
		t.Fatalf("marshal sibling edit input: %v", err)
	}
	f := newCurrentNodeRunnerFixtureWithLoadOptions(
		t, config.LoadOptions{Tools: "edit"},
		ScriptedToolBatch("write sibling", llm.ToolCall{
			ID:    "sibling-patch",
			Name:  string(toolspec.ToolEdit),
			Input: input,
		}),
		ScriptedToolBatch("complete", llm.ToolCall{
			ID:    "complete-sibling",
			Name:  string(toolspec.ToolCompleteNode),
			Input: json.RawMessage(`{"transition":"done","commentary":"done"}`),
		}),
		ScriptedFinalAnswer("done"),
	)
	f.cfg, err = config.ApplyLoadOptionsToSnapshot(f.cfg, config.LoadOptions{Tools: "edit"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.metadata.AttachWorkspaceToProject(context.Background(), f.projectID, sibling); err != nil {
		t.Fatalf("AttachWorkspaceToProject sibling: %v", err)
	}
	workflowID := createCurrentNodeAgentWorkflowWithCompletionMode(t, f.store, string(config.WorkflowCompletionModeTool))
	task := f.createTask(t, workflowID)
	currentNode := f.startTask(t, task)
	f.waitForTaskQuiescence(t, currentNode.TaskID)
	if data, err := os.ReadFile(target); err != nil || string(data) != "workflow sibling\n" {
		t.Fatalf("workflow sibling file = %q, error = %v", data, err)
	}
}

func TestContinueSessionRetainsInitialCompletionModeAcrossNodeOverride(t *testing.T) {
	f := newMemoryCurrentNodeRunnerFixture(
		t,
		ScriptedToolBatch(
			"complete first node",
			llm.ToolCall{
				ID:    "complete-first",
				Name:  string(toolspec.ToolCompleteNode),
				Input: json.RawMessage(`{"transition":"next","commentary":"first done"}`),
			},
		),
		ScriptedRuntimeError(ErrScriptedRuntime),
	)
	workflowID := createCurrentNodeTwoStepWorkflow(
		t,
		f.store,
		"Retained Session completion mode",
		workflow.ContextModeContinueSession,
		currentNodeWorkflowStep{
			kind:           workflow.NodeKindAgent,
			role:           "coder",
			prompt:         "Complete the first node.",
			completionMode: string(config.WorkflowCompletionModeTool),
		},
		currentNodeWorkflowStep{
			kind:           workflow.NodeKindAgent,
			role:           "coder",
			prompt:         "Complete the second node.",
			completionMode: string(config.WorkflowCompletionModeStructuredOutput),
		},
	)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)

	f.waitForTaskQuiescence(t, task.ID)
	requests := f.client.Requests()
	if len(requests) != 2 {
		nodes, err := f.store.ListCurrentNodes(t.Context(), task.ID)
		if err != nil {
			t.Fatalf("list Current Nodes after %d model requests: %v", len(requests), err)
		}
		for _, node := range nodes {
			if node.Scheduling != nil && node.Scheduling.Interruption != nil {
				t.Logf("Current Node %v interrupted: %+v", node.Reference, *node.Scheduling.Interruption)
			}
		}
		t.Fatalf("model requests = %d, want 2; Current Nodes: %+v", len(requests), nodes)
	}
	requireToolCompletionRequests(t, requests)
	sourceAssignments := workflowAssignments(requests[0])
	targetAssignments := workflowAssignments(requests[1])
	if len(sourceAssignments) != 1 {
		t.Fatalf("source workflow assignments = %+v, want exactly one", sourceAssignments)
	}
	if len(targetAssignments) != 2 {
		t.Fatalf("continued workflow assignments = %+v, want source plus exactly one target assignment", targetAssignments)
	}
	if targetAssignments[0].sourcePath != sourceAssignments[0].sourcePath {
		t.Fatalf("continued source assignment = %+v, want inherited %+v", targetAssignments[0], sourceAssignments[0])
	}
	if targetAssignments[1].sourcePath == targetAssignments[0].sourcePath {
		t.Fatalf("target assignment reused source Current Node identity: %+v", targetAssignments)
	}
	requireToolOutputBeforeAssignment(t, requests[1], "complete-first", targetAssignments[1])
}

func TestApprovalAppliesStrictPreviousTargetOnceAfterSourceRetires(t *testing.T) {
	client := NewCompactingScriptedClient(
		llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true, SupportsResponsesCompact: true, SupportsPromptCacheKey: true},
		[]llm.CompactionResponse{workflowPostCompletionCompactionResponse("review")},
		ScriptedFinalAnswer(`{"transition":"review","commentary":"done"}`),
		ScriptedFinalAnswer(`{"transition":"rework","commentary":"changes"}`),
		ScriptedRuntimeError(ErrScriptedRuntime),
	)
	f := newCurrentNodeRunnerFixtureWithClient(t, client)
	task := f.createTask(t, createCurrentNodeApprovalLoopWorkflow(t, f.store, true))
	implementation := f.startTask(t, task)
	approval := f.waitForPendingApproval(t, task.ID)
	f.waitForTaskQuiescence(t, task.ID)
	retained, err := f.store.LatestTaskSessionForNode(context.Background(), implementation)
	if err != nil {
		t.Fatalf("resolve retained implementation: %v", err)
	}
	if _, err := f.controller.ApplyPendingApproval(context.Background(), approval.ID); err != nil {
		t.Fatalf("apply pending Approval: %v", err)
	}
	f.waitForModelRequests(t, 3)
	target := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].Reference.Equal(implementation) && nodes[0].SessionID != nil
	})
	if *target[0].SessionID != retained.SessionID {
		t.Fatalf("strict previous target Session = %q, want %q", *target[0].SessionID, retained.SessionID)
	}
}

func TestApprovalStartsScriptTargetWithoutAgentAssignment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a POSIX shell script")
	}
	f := newMemoryCurrentNodeRunnerFixture(
		t,
		ScriptedFinalAnswer(`{"transition":"next","commentary":"ready for approval"}`),
	)
	markerPath := filepath.Join(f.workspace, "approved-script.started")
	scriptPath := filepath.Join(f.workspace, "approved-script.sh")
	script := "#!/bin/sh\n: > " + workflowRunnerShellQuote(markerPath) + "\nprintf '%s' '{\"commentary\":\"approved script ran\"}'\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write approved Script: %v", err)
	}
	workflowID := createCurrentNodeLinearWorkflow(
		t,
		f.store,
		"Approved Script target",
		[]currentNodeWorkflowStep{
			{kind: workflow.NodeKindAgent, role: "coder", prompt: "Prepare the script transition."},
			{kind: workflow.NodeKindScript, scriptPath: scriptPath},
		},
		[]currentNodeLinearTransition{{
			id:               "next",
			mode:             workflow.ContextModeNewSession,
			requiresApproval: true,
		}},
	)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)
	approval := f.waitForPendingApproval(t, task.ID)
	f.waitForTaskQuiescence(t, task.ID)

	if _, err := f.controller.ApplyPendingApproval(context.Background(), approval.ID); err != nil {
		t.Fatalf("apply Script target Approval: %v", err)
	}
	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].Scheduling == nil
	})
	f.waitForTaskQuiescence(t, task.ID)
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("approved Script did not create marker: %v", err)
	}
	if requests := f.client.Requests(); len(requests) != 1 {
		t.Fatalf("model requests = %d, want only the source Agent request", len(requests))
	}
}

func TestManualMoveToRetainedTargetAssignsBeforeResumingLockedSession(t *testing.T) {
	auditScriptPath := filepath.Join(t.TempDir(), "audit.sh")
	if err := os.WriteFile(auditScriptPath, []byte("#!/bin/sh\nexit 23\n"), 0o755); err != nil {
		t.Fatalf("write Audit Script: %v", err)
	}
	f := newCurrentNodeRunnerFixture(
		t,
		ScriptedFinalAnswer(`{"transition":"review","commentary":"implemented"}`),
		ScriptedCancellation(),
		ScriptedCancellation(),
	)
	workflowID := createCurrentNodeLinearWorkflow(
		t,
		f.store,
		"Manual Move retained target assignment",
		[]currentNodeWorkflowStep{
			{kind: workflow.NodeKindAgent, role: "coder", prompt: "Implement the task."},
			{kind: workflow.NodeKindAgent, role: "coder", prompt: "Review the pull request."},
			{kind: workflow.NodeKindScript, scriptPath: auditScriptPath},
		},
		[]currentNodeLinearTransition{
			{
				id:            "review",
				mode:          workflow.ContextModeContinueSession,
				contextSource: workflow.ContextSource{Kind: workflow.ContextSourcePreviousTargetOrNew},
			},
			{id: "audit", mode: workflow.ContextModeNewSession},
		},
	)
	task := f.createTask(t, workflowID)
	initial := f.startTask(t, task)
	f.waitForModelRequests(t, 2)
	review := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			!nodes[0].Reference.Equal(initial) &&
			nodes[0].SessionID != nil &&
			nodes[0].Scheduling != nil &&
			nodes[0].Scheduling.Interruption != nil
	})[0]
	f.waitForTaskQuiescence(t, task.ID)
	if count := f.workflowAssignmentRecordCount(t, *review.SessionID); count != 1 {
		t.Fatalf("workflow assignment records before Manual Move = %d, want initial Review assignment", count)
	}

	workflowfixture.SaveStoreGraph(t, context.Background(), f.store, workflowID, func(
		_ workflow.Definition,
		request *workflowstore.WorkflowGraphSaveRequest,
	) {
		var auditNodeID workflow.NodeID
		for index := range request.Nodes {
			if request.Nodes[index].ID == review.Reference.NodeID {
				request.Nodes[index].SubagentRole = "reviewer"
			}
			if request.Nodes[index].Key == "step_3" {
				auditNodeID = request.Nodes[index].ID
			}
		}
		if auditNodeID == "" {
			t.Fatal("Audit Script Node not found")
		}
		reworkGroupID := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
		request.TransitionGroups = append(request.TransitionGroups, workflow.TransitionGroup{
			ID:           reworkGroupID,
			WorkflowID:   workflowID,
			SourceNodeID: auditNodeID,
			TransitionID: "rework",
			DisplayName:  "Rework",
		})
		request.Edges = append(request.Edges, workflow.Edge{
			ID:                workflow.EdgeID(runtimeids.NewGraphEntityID()),
			WorkflowID:        workflowID,
			TransitionGroupID: reworkGroupID,
			Key:               "rework",
			TargetNodeID:      review.Reference.NodeID,
			AssigneeSelection: workflow.AssigneeSelectionConfigured,
			ThinkingSelection: workflow.ThinkingSelectionConfigured,
			ContextMode:       workflow.ContextModeContinueSession,
			ContextSource:     workflow.ContextSource{Kind: workflow.ContextSourcePreviousTarget},
			PromptTemplate:    "Review the updated pull request.",
		})
	})
	definition, _, err := f.store.GetDefinition(context.Background(), workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	var auditNodeID workflow.NodeID
	for _, node := range definition.Nodes {
		if workflow.NodeKey(node) == "step_3" {
			auditNodeID = workflow.NodeIDOf(node)
			break
		}
	}
	if auditNodeID == "" {
		t.Fatal("updated workflow has no Audit Script Node")
	}
	auditMove, err := f.store.PrepareManualMove(context.Background(), workflowstore.ManualMoveRequest{
		TaskID:       task.ID,
		TargetNodeID: auditNodeID,
	})
	if err != nil {
		t.Fatalf("prepare Manual Move to Audit Script: %v", err)
	}
	if _, err := f.controller.ManualMove(context.Background(), auditMove, nil); err != nil {
		t.Fatalf("apply Manual Move to Audit Script: %v", err)
	}
	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			nodes[0].Reference.NodeID == auditNodeID &&
			nodes[0].Scheduling != nil &&
			nodes[0].Scheduling.Interruption != nil
	})
	f.waitForTaskQuiescence(t, task.ID)
	rework := workflow.TransitionID("rework")
	prepared, err := f.store.PrepareManualMove(context.Background(), workflowstore.ManualMoveRequest{
		TaskID:        task.ID,
		TargetNodeID:  review.Reference.NodeID,
		TransitionKey: &rework,
	})
	if err != nil {
		t.Fatalf("prepare Manual Move to retained Review: %v", err)
	}
	moved, err := f.controller.ManualMove(context.Background(), prepared, nil)
	if err != nil {
		t.Fatalf("apply Manual Move to retained Review: %v", err)
	}
	if moved.Outcome != workflowstore.ManualMoveResultOutcomeApplied ||
		len(moved.Mutation.Created) != 1 ||
		moved.Mutation.Created[0].SessionID == nil ||
		*moved.Mutation.Created[0].SessionID != *review.SessionID {
		t.Fatalf("Manual Move target = %+v, want retained Session %s", moved.Mutation.Created, *review.SessionID)
	}
	requests := f.waitForModelRequests(t, 3)
	if count := f.workflowAssignmentRecordCount(t, *review.SessionID); count != 2 {
		t.Fatalf("workflow assignment records before provider work = %d, want one appended target assignment", count)
	}
	assignments := workflowAssignments(requests[2])
	previousAssignments := workflowAssignments(requests[1])
	if len(assignments) != len(previousAssignments)+1 ||
		assignments[len(assignments)-1].sourcePath != workflowruntime.CurrentNodePromptIdentity(review.Reference) {
		t.Fatalf("resumed workflow assignments = %+v, want one new Manual Move target assignment after retained history", assignments)
	}
	runtimeRequests := f.runtimeRequests()
	runtimeModels := make([]string, 0, len(runtimeRequests))
	for _, request := range runtimeRequests {
		runtimeModels = append(runtimeModels, request.ActiveSettings.Model)
	}
	if len(runtimeModels) == 0 || runtimeModels[len(runtimeModels)-1] != "workflow-coder" {
		t.Fatalf("Manual Move runtime models = %v, want retained coder model last", runtimeModels)
	}
}

func TestManualMoveFromInterruptedScriptAssignsAgentBeforeModelRequest(t *testing.T) {
	scriptPath := filepath.Join(t.TempDir(), "fail.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nexit 23\n"), 0o755); err != nil {
		t.Fatalf("write failing Script: %v", err)
	}
	f := newMemoryCurrentNodeRunnerFixture(t, ScriptedRuntimeError(ErrScriptedRuntime))
	workflowID := createCurrentNodeTwoStepWorkflow(
		t,
		f.store,
		"Manual Move Script to Agent assignment",
		workflow.ContextModeNewSession,
		currentNodeWorkflowStep{kind: workflow.NodeKindScript, scriptPath: scriptPath},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "reviewer", prompt: "Review the task."},
	)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)
	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			nodes[0].Scheduling != nil &&
			nodes[0].Scheduling.Interruption != nil
	})
	f.waitForTaskQuiescence(t, task.ID)
	definition, _, err := f.store.GetDefinition(context.Background(), workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	var target workflow.NodeID
	for _, node := range definition.Nodes {
		if node.Kind() == workflow.NodeKindAgent {
			target = workflow.NodeIDOf(node)
			break
		}
	}
	if target == "" {
		t.Fatal("workflow has no Agent target")
	}
	prepared, err := f.store.PrepareManualMove(context.Background(), workflowstore.ManualMoveRequest{
		TaskID:       task.ID,
		TargetNodeID: target,
	})
	if err != nil {
		t.Fatalf("prepare Script-to-Agent Manual Move: %v", err)
	}
	moved, err := f.controller.ManualMove(context.Background(), prepared, nil)
	if err != nil {
		t.Fatalf("apply Script-to-Agent Manual Move: %v", err)
	}
	if moved.Outcome != workflowstore.ManualMoveResultOutcomeApplied ||
		len(moved.Mutation.Created) != 1 {
		t.Fatalf("Script-to-Agent Manual Move target = %+v, want one Agent", moved.Mutation.Created)
	}
	targetNode := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			nodes[0].Reference.Equal(moved.Mutation.Created[0].Reference) &&
			nodes[0].SessionID != nil
	})[0]
	requests := f.waitForModelRequests(t, 1)
	assignments := workflowAssignments(requests[0])
	if len(assignments) != 1 ||
		assignments[0].sourcePath != workflowruntime.CurrentNodePromptIdentity(targetNode.Reference) {
		t.Fatalf("Script-to-Agent request assignments = %+v, want exactly one target assignment", assignments)
	}
	runtimeRequests := f.runtimeRequests()
	if len(runtimeRequests) != 1 || runtimeRequests[0].ActiveSettings.Model != "workflow-reviewer" {
		t.Fatalf("Script-to-Agent runtime requests = %+v, want reviewer model", runtimeRequests)
	}
}

func TestManualMoveAssignmentPreparationFailureLeavesOriginCurrent(t *testing.T) {
	cause := errors.New("assignment preparation failed")
	f := newCurrentNodeRunnerFixtureWithClient(t, NewScriptedClient(llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true}))
	scriptPath := filepath.Join(t.TempDir(), "fail.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nexit 23\n"), 0o755); err != nil {
		t.Fatalf("write failing Script: %v", err)
	}
	workflowID := createCurrentNodeTwoStepWorkflow(
		t,
		f.store,
		"Manual Move assignment preparation failure",
		workflow.ContextModeNewSession,
		currentNodeWorkflowStep{kind: workflow.NodeKindScript, scriptPath: scriptPath},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "reviewer", prompt: "Review the task."},
	)
	task := f.createTask(t, workflowID)
	origin := f.startTask(t, task)
	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			nodes[0].Reference.Equal(origin) &&
			nodes[0].Scheduling != nil &&
			nodes[0].Scheduling.Interruption != nil
	})
	f.waitForTaskQuiescence(t, task.ID)
	definition, _, err := f.store.GetDefinition(context.Background(), workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	var target workflow.NodeID
	for _, node := range definition.Nodes {
		if node.Kind() == workflow.NodeKindAgent {
			target = workflow.NodeIDOf(node)
			break
		}
	}
	if target == "" {
		t.Fatal("workflow has no Agent target")
	}
	prepared, err := f.store.PrepareManualMove(context.Background(), workflowstore.ManualMoveRequest{
		TaskID:       task.ID,
		TargetNodeID: target,
	})
	if err != nil {
		t.Fatalf("prepare Manual Move: %v", err)
	}
	f.mu.Lock()
	f.clientErr = cause
	f.mu.Unlock()
	_, err = f.controller.ManualMove(context.Background(), prepared, nil)
	if !errors.Is(err, cause) {
		t.Fatalf("Manual Move error = %v, want %v", err, cause)
	}
	nodes, err := f.store.ListCurrentNodes(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("list Current Nodes: %v", err)
	}
	if len(nodes) != 1 || !nodes[0].Reference.Equal(origin) {
		t.Fatalf("Current Nodes after assignment failure = %+v, want origin %v", nodes, origin)
	}
	if len(f.client.Requests()) != 0 {
		t.Fatalf("model requests after assignment failure = %d, want none", len(f.client.Requests()))
	}
}

func TestManualMoveRetainedSessionCompactionPreparationFailurePreservesPromptFacingMetadata(t *testing.T) {
	cause := errors.New("provider preparation failed")
	f := newCurrentNodeRunnerFixtureWithClient(
		t,
		NewScriptedClient(
			llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true},
			ScriptedRuntimeError(ErrScriptedRuntime),
		),
	)
	workflowID := createCurrentNodeChainedWorkflow(t, f.store, workflow.ContextModeCompactAndContinueSession)
	task := f.createTask(t, workflowID)
	origin := f.startTask(t, task)
	nodes := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			nodes[0].Reference.Equal(origin) &&
			nodes[0].Scheduling != nil &&
			nodes[0].Scheduling.Interruption != nil &&
			nodes[0].SessionID != nil
	})
	f.waitForTaskQuiescence(t, task.ID)
	sessionID := *nodes[0].SessionID
	before, err := f.metadata.ResolvePersistedSession(context.Background(), sessionID.String())
	if err != nil || before.Meta == nil {
		t.Fatalf("resolve retained Session before Manual Move: %+v, %v", before, err)
	}
	beforeAssignments := f.workflowAssignmentRecordCount(t, sessionID)
	definition, _, err := f.store.GetDefinition(context.Background(), workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	var target workflow.NodeID
	for _, node := range definition.Nodes {
		if node.Kind() == workflow.NodeKindAgent && workflow.NodeIDOf(node) != origin.NodeID {
			target = workflow.NodeIDOf(node)
			break
		}
	}
	if target == "" {
		t.Fatal("workflow has no retained Agent target")
	}
	prepared, err := f.store.PrepareManualMove(context.Background(), workflowstore.ManualMoveRequest{
		TaskID:       task.ID,
		TargetNodeID: target,
	})
	if err != nil {
		t.Fatalf("PrepareManualMove: %v", err)
	}
	f.mu.Lock()
	f.clientErr = cause
	f.mu.Unlock()
	if _, err := f.controller.ManualMove(context.Background(), prepared, nil); err != nil {
		t.Fatalf("ApplyManualMove: %v", err)
	}
	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].Reference.NodeID == target && nodes[0].Scheduling != nil &&
			nodes[0].Scheduling.Interruption != nil
	})
	f.waitForTaskQuiescence(t, task.ID)
	after, err := f.metadata.ResolvePersistedSession(context.Background(), sessionID.String())
	if err != nil || after.Meta == nil {
		t.Fatalf("resolve retained Session after rejected Manual Move: %+v, %v", after, err)
	}
	if !textutil.EqualOptional(before.Meta.Name, after.Meta.Name) ||
		before.Meta.FirstPromptPreview != after.Meta.FirstPromptPreview ||
		!reflect.DeepEqual(before.Meta.Continuation, after.Meta.Continuation) ||
		!reflect.DeepEqual(before.Meta.ChatSettings, after.Meta.ChatSettings) ||
		!reflect.DeepEqual(before.Meta.Locked, after.Meta.Locked) {
		t.Fatalf("retained Session prompt-facing metadata changed after rejected Manual Move:\nbefore=%+v\nafter=%+v", before.Meta, after.Meta)
	}
	if assignments := f.workflowAssignmentRecordCount(t, sessionID); assignments != beforeAssignments {
		t.Fatalf(
			"retained Session assignments after rejected Manual Move = %d, want %d unchanged before compaction",
			assignments,
			beforeAssignments,
		)
	}
}

func TestStartBindsSessionBeforeAssignmentAndWaitsForAssignmentBeforeProvider(t *testing.T) {
	f := newCurrentNodeRunnerFixtureWithPersistenceGate(
		t,
		NewScriptedClient(
			llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true},
			ScriptedRuntimeError(ErrScriptedRuntime),
		),
	)
	workflowID := createCurrentNodeAgentWorkflow(t, f.store)
	task := f.createTask(t, workflowID)
	assignmentPending, releaseAssignment := f.persistenceGate.BlockWhen(
		func(snapshot session.PersistedStoreSnapshot) bool {
			state := snapshot.Meta.ActiveWorkflowAssignmentState
			return state != nil && state.Identity != nil
		},
	)
	t.Cleanup(releaseAssignment)

	currentNode := f.startTask(t, task)
	select {
	case <-assignmentPending:
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("workflow assignment did not reach persistence")
	}
	nodes, err := f.store.ListCurrentNodes(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("list Current Nodes before assignment commit: %v", err)
	}
	if len(nodes) != 1 || !nodes[0].Reference.Equal(currentNode) || nodes[0].SessionID == nil {
		t.Fatalf("Current Nodes before assignment commit = %+v, want exact bound %v", nodes, currentNode)
	}
	if requests := f.client.Requests(); len(requests) != 0 {
		t.Fatalf("provider requests before assignment commit = %d, want none", len(requests))
	}

	releaseAssignment()
	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			nodes[0].Reference.Equal(currentNode) &&
			nodes[0].SessionID != nil &&
			nodes[0].Scheduling != nil &&
			nodes[0].Scheduling.Interruption != nil &&
			len(f.client.Requests()) == 1
	})
}

func TestUncommittedInitialAssignmentRetainsExactSessionForExplicitResume(t *testing.T) {
	cause := errors.New("assignment persistence failed")
	f := newCurrentNodeRunnerFixtureWithPersistenceGate(
		t,
		NewScriptedClient(
			llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true},
			ScriptedRuntimeError(ErrScriptedRuntime),
		),
	)
	workflowID := createCurrentNodeAgentWorkflow(t, f.store)
	task := f.createTask(t, workflowID)
	f.persistenceGate.FailWhen(func(snapshot session.PersistedStoreSnapshot) bool {
		state := snapshot.Meta.ActiveWorkflowAssignmentState
		return snapshot.Meta.LastSequence > 0 && state != nil && state.Identity == nil
	}, cause)

	currentNode := f.startTask(t, task)
	nodes := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			nodes[0].Reference.Equal(currentNode) &&
			nodes[0].Scheduling != nil &&
			nodes[0].Scheduling.Interruption != nil
	})
	f.waitForTaskQuiescence(t, task.ID)
	if nodes[0].SessionID == nil {
		t.Fatal("Current Node lost its committed Session after assignment failure")
	}
	committedID := *nodes[0].SessionID
	sessionIDs, err := f.metadata.ListProjectSessionIDs(context.Background(), f.projectID)
	if err != nil {
		t.Fatalf("list project Sessions: %v", err)
	}
	if len(sessionIDs) != 1 || sessionIDs[0] != committedID.String() {
		t.Fatalf("project Sessions after uncommitted assignment = %+v, want exact committed Session", sessionIDs)
	}

	f.restartRuntime(t)
	resumed, err := f.controller.ResumeTask(context.Background(), task.ID, nil)
	if err != nil {
		t.Fatalf("ResumeTask after assignment failure: %v", err)
	}
	if resumed.Outcome != workflowexecution.TaskResumeApplied ||
		len(resumed.CurrentNodes) != 1 ||
		!resumed.CurrentNodes[0].Reference.Equal(currentNode) {
		t.Fatalf("ResumeTask result = %+v, want applied %v", resumed, currentNode)
	}
	nodes = f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			nodes[0].Reference.Equal(currentNode) &&
			nodes[0].SessionID != nil &&
			nodes[0].Scheduling != nil &&
			nodes[0].Scheduling.Interruption != nil &&
			len(f.client.Requests()) == 1
	})
	if *nodes[0].SessionID != committedID {
		t.Fatalf("Resume changed exact Session from %s to %s", committedID, *nodes[0].SessionID)
	}
	assignments := workflowAssignments(f.client.Requests()[0])
	if len(assignments) != 1 ||
		assignments[0].sourcePath != workflowruntime.CurrentNodePromptIdentity(currentNode) {
		t.Fatalf("resumed request assignments = %+v, want original Current Node assignment", assignments)
	}
}

func TestManualMoveAssignmentFailureInterruptsCommittedDestination(t *testing.T) {
	cause := errors.New("assignment persistence failed")
	f := newCurrentNodeRunnerFixtureWithPersistenceGate(
		t,
		NewScriptedClient(llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true}),
	)
	scriptPath := filepath.Join(t.TempDir(), "fail.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nexit 23\n"), 0o755); err != nil {
		t.Fatalf("write failing Script: %v", err)
	}
	workflowID := createCurrentNodeTwoStepWorkflow(
		t,
		f.store,
		"Manual Move uncommitted assignment cleanup",
		workflow.ContextModeNewSession,
		currentNodeWorkflowStep{kind: workflow.NodeKindScript, scriptPath: scriptPath},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "reviewer", prompt: "Review the task."},
	)
	task := f.createTask(t, workflowID)
	origin := f.startTask(t, task)
	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			nodes[0].Reference.Equal(origin) &&
			nodes[0].Scheduling != nil &&
			nodes[0].Scheduling.Interruption != nil
	})
	f.waitForTaskQuiescence(t, task.ID)
	definition, _, err := f.store.GetDefinition(context.Background(), workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	var target workflow.NodeID
	for _, node := range definition.Nodes {
		if node.Kind() == workflow.NodeKindAgent {
			target = workflow.NodeIDOf(node)
			break
		}
	}
	if target == "" {
		t.Fatal("workflow has no Agent target")
	}
	f.persistenceGate.FailWhen(func(snapshot session.PersistedStoreSnapshot) bool {
		state := snapshot.Meta.ActiveWorkflowAssignmentState
		return snapshot.Meta.LastSequence > 0 && state != nil && state.Identity == nil
	}, cause)
	prepared, err := f.store.PrepareManualMove(context.Background(), workflowstore.ManualMoveRequest{
		TaskID:       task.ID,
		TargetNodeID: target,
	})
	if err != nil {
		t.Fatalf("prepare Manual Move: %v", err)
	}
	moved, err := f.controller.ManualMove(context.Background(), prepared, nil)
	if err != nil {
		t.Fatalf("Manual Move: %v", err)
	}
	if moved.Outcome != workflowstore.ManualMoveResultOutcomeApplied {
		t.Fatalf("Manual Move result = %+v, want committed destination", moved)
	}
	nodes := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].Reference.NodeID == target && nodes[0].Scheduling != nil && nodes[0].Scheduling.Interruption != nil
	})
	if nodes[0].SessionID == nil {
		t.Fatal("failed destination lost its committed Session")
	}
	sessionIDs, err := f.metadata.ListProjectSessionIDs(context.Background(), f.projectID)
	if err != nil {
		t.Fatalf("list project Sessions: %v", err)
	}
	if len(sessionIDs) != 1 || sessionIDs[0] != nodes[0].SessionID.String() {
		t.Fatalf("project Sessions after uncommitted assignment = %+v, want exact committed Session", sessionIDs)
	}
	if requests := f.client.Requests(); len(requests) != 0 {
		t.Fatalf("provider requests after assignment failure = %d, want none", len(requests))
	}
}

func TestCompactAndContinueSessionEstablishesTargetRoleGeneration(t *testing.T) {
	client := NewCompactingScriptedClient(
		llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true, SupportsResponsesCompact: true, SupportsPromptCacheKey: true},
		[]llm.CompactionResponse{workflowPostCompletionCompactionResponse("direct-source")},
		ScriptedToolBatch(
			"complete first node",
			llm.ToolCall{
				ID:    "complete-first",
				Name:  string(toolspec.ToolCompleteNode),
				Input: json.RawMessage(`{"transition":"next","commentary":"first done"}`),
			},
		),
		ScriptedFinalAnswer(`{"commentary":"reviewed"}`),
	)
	f := newCurrentNodeRunnerFixtureWithClient(t, client)
	f.cfg.Settings.CompactionMode = config.CompactionModeNative
	f.changeConfig(t, f.cfg)
	configureCompactionThinking(t, f)
	workflowID := createCurrentNodeTwoStepWorkflow(
		t,
		f.store,
		"Compact role boundary",
		workflow.ContextModeCompactAndContinueSession,
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "Complete the first node."},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "reviewer", prompt: "Review the work."},
	)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)
	f.waitForModelRequests(t, 2)
	compactions := client.CompactionCalls()
	if len(compactions) != 1 {
		t.Fatalf("direct continuation compactions = %d, want one", len(compactions))
	}
	requireLazyCompactionPreservesRequestPrefix(t, client.Requests()[0], compactions[0])
	if client.Requests()[0].Model != "workflow-coder" || client.Requests()[1].Model != "workflow-reviewer" {
		t.Fatalf("direct continuation models = %q -> %q, want coder -> reviewer", client.Requests()[0].Model, client.Requests()[1].Model)
	}
	if client.Requests()[0].ReasoningEffort != "low" || client.Requests()[1].ReasoningEffort != "high" {
		t.Fatalf("direct continuation Thinking = %q -> %q, want low -> high (models %q -> %q)", client.Requests()[0].ReasoningEffort, client.Requests()[1].ReasoningEffort, client.Requests()[0].Model, client.Requests()[1].Model)
	}

	requests := f.runtimeRequests()
	if len(requests) != 2 || requests[0].ActiveSettings.Model != "workflow-coder" || requests[1].ActiveSettings.Model != "workflow-reviewer" {
		t.Fatalf("runtime role models = %+v, want coder then reviewer", requests)
	}
	if requests[0].Connection.ID != "coder" || requests[1].Connection.ID != "coder" {
		t.Fatalf("compact-and-continue connection selection = %v then %v", requests[0].Connection.ID, requests[1].Connection.ID)
	}
	meta := f.onlyProjectSessionMeta(t)
	if meta.ConnectionID == nil || *meta.ConnectionID != "coder" {
		t.Fatalf("compaction changed the saved connection: %v", meta.ConnectionID)
	}
	if meta.Continuation == nil || meta.Continuation.AgentRole == nil || *meta.Continuation.AgentRole != "reviewer" {
		t.Fatalf("compacted workflow Session continuation = %+v, want persisted reviewer identity", meta.Continuation)
	}
}

func TestWorkflowPostCompletionCompactionReachesCACTargetWithoutSecondSummary(t *testing.T) {
	t.Run("complete", func(t *testing.T) {
		testWorkflowPostCompletionCAC(t, false)
	})
	t.Run("interrupt-target", func(t *testing.T) {
		testWorkflowPostCompletionCAC(t, true)
	})
}

func testWorkflowPostCompletionCAC(t *testing.T, interrupt bool) {
	t.Helper()
	targetStarted, targetRelease := make(chan context.Context, 1), make(chan struct{})
	target := ScriptedFinalAnswer(`{"commentary":"target done"}`)
	target.BeforeResponse = func(ctx context.Context) error {
		targetStarted <- ctx
		select {
		case <-targetRelease:
			return nil
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	client := NewCompactingScriptedClient(
		llm.ProviderCapabilities{
			ProviderID:               "test",
			SupportsResponsesAPI:     true,
			SupportsResponsesCompact: true,
			SupportsPromptCacheKey:   true,
		},
		[]llm.CompactionResponse{{
			OutputItems: []llm.ResponseItem{llm.ResponseItem{
				Type:             llm.ResponseItemTypeCompaction,
				ID:               textutil.Value("workflow-post-completion"),
				EncryptedContent: textutil.Value("encrypted"),
			}},
			Usage: llm.Usage{InputTokens: textutil.Value(1_000), OutputTokens: textutil.Value(100), WindowTokens: 200_000, ContextUsage: &llm.ContextUsage{Tokens: 1_000, MeasurementPoint: llm.ContextMeasurementInput}},
		}},
		ScriptedToolBatch(
			"complete first node",
			llm.ToolCall{
				ID:    "complete-first",
				Name:  string(toolspec.ToolCompleteNode),
				Input: json.RawMessage(`{"transition":"next_1","commentary":"first done"}`),
			},
		),
		ScriptedToolBatch(
			"complete second node",
			llm.ToolCall{
				ID:    "complete-second",
				Name:  string(toolspec.ToolCompleteNode),
				Input: json.RawMessage(`{"transition":"next_2","commentary":"second done"}`),
			},
		),
		target,
	)
	f := newCurrentNodeRunnerFixtureWithClient(t, client)
	release := sync.OnceFunc(func() { close(targetRelease) })
	t.Cleanup(release)
	f.cfg.Settings.CompactionMode = config.CompactionModeNative
	f.changeConfig(t, f.cfg)
	workflowID := createCurrentNodeThreeStepWorkflow(
		t,
		f.store,
		"Successful post-turn compaction",
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "Complete the first node."},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "Complete the second node.", completionMode: string(config.WorkflowCompletionModeTool)},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "reviewer", prompt: "Review the work."},
	)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)
	approval := f.waitForPendingApproval(t, task.ID)
	f.waitForTaskQuiescence(t, approval.Source.TaskID)
	source := lazyCompactionSourceMeta(t, f, approval.Source)
	requireWorkflowCatalogStatus(t, f, source.SessionID, projectpb.SessionStatus_SESSION_STATUS_IDLE)
	if calls := client.CompactionCalls(); len(calls) != 1 {
		t.Fatalf("pre-Approval compaction calls = %d, want one", len(calls))
	}
	if _, err := f.controller.ApplyPendingApproval(context.Background(), approval.ID); err != nil {
		t.Fatalf("apply CAC target Approval: %v", err)
	}
	var targetCtx context.Context
	select {
	case targetCtx = <-targetStarted:
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("actual target request never reached provider")
	}
	requests := f.waitForModelRequests(t, 3)
	if requests[2].SessionID == nil || *requests[2].SessionID != source.SessionID {
		t.Fatalf("target request did not reuse Session %s", source.SessionID)
	}
	requireWorkflowCatalogStatus(t, f, *requests[2].SessionID, projectpb.SessionStatus_SESSION_STATUS_WORKING)

	requireToolCompletionRequests(t, requests[1:2])
	if requests[2].StructuredOutput == nil {
		t.Fatal("explicit compact-and-continue retained the outgoing completion mode")
	}
	compactions := client.CompactionCalls()
	if len(compactions) != 1 {
		t.Fatalf("post-completion compactions = %d, want one", len(compactions))
	}
	checkpoints := 0
	for _, item := range requests[2].Items {
		if item.Type == llm.ResponseItemTypeCompaction {
			checkpoints++
		}
	}
	if checkpoints != 1 {
		t.Fatalf("target request compaction checkpoints = %d, want one", checkpoints)
	}
	if requests[1].PromptCacheKey == "" || requests[2].PromptCacheKey == "" ||
		requests[1].PromptCacheKey != requests[2].PromptCacheKey {
		t.Fatalf("source/target cache keys = %q/%q, want the same non-empty Session key", requests[1].PromptCacheKey, requests[2].PromptCacheKey)
	}
	want := projectpb.SessionStatus_SESSION_STATUS_IDLE
	if interrupt {
		if err := f.controller.Interrupt(t.Context(), workflowexecution.InterruptSelector{TaskID: task.ID}); err != nil {
			t.Fatalf("interrupt running Workflow target: %v", err)
		}
		select {
		case <-targetCtx.Done():
		case <-time.After(currentNodeRunnerWait):
			t.Fatal("Workflow Interrupt did not cancel held target request")
		}
		want = projectpb.SessionStatus_SESSION_STATUS_STOPPED
	} else {
		release()
	}
	f.waitForTaskQuiescence(t, task.ID)
	if interrupt {
		nodes, err := f.store.ListCurrentNodes(t.Context(), task.ID)
		if err != nil || len(nodes) != 1 || nodes[0].Scheduling == nil || nodes[0].Scheduling.Interruption == nil {
			t.Fatalf("target not durably interrupted: %v, %v", nodes, err)
		}
	} else {
		requireCatalogWorkflowTerminal(t, f, workflowID, task.ID)
	}
	requireWorkflowCatalogStatus(t, f, source.SessionID, want)
	if interrupt {
		sessionID, err := runtimeids.ParseSessionID(source.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.authority.WithCurrentRuntime(t.Context(), sessionID, func(_ context.Context, engine *agentruntime.Engine) error {
			if engine.WorkflowContinuationCompactionRequired() {
				t.Fatal("interrupted target consumed the committed compaction boundary")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if len(approval.Branches) != 1 || approval.Branches[0].Target == nil {
			t.Fatal("CAC Approval does not identify a single continuation")
		}
		targetRef := approval.Branches[0].Target.Reference
		input, err := f.store.ResolveCurrentNodeStartContext(t.Context(), targetRef)
		if err != nil {
			t.Fatal(err)
		}
		if input.ContextMode != workflow.ContextModeCompactAndContinueSession ||
			input.CurrentNode.SessionID == nil || *input.CurrentNode.SessionID != sessionID {
			t.Fatal("target is not an existing CAC continuation of the interrupted Session")
		}
		preparation, err := f.starter.PrepareCurrentNode(t.Context(), input, workflowruntime.TaskPromptDeliveryAssignment)
		if err != nil {
			t.Fatal(err)
		}
		if preparation.Session == nil || preparation.Session.SessionID != sessionID {
			t.Fatal("CAC preparation did not retain the interrupted Session identity")
		}
		// Materialize the assignment without launching another model turn.
		if _, err := preparation.Assignment(t.Context()); err != nil {
			t.Fatal(err)
		}
		if calls := client.CompactionCalls(); len(calls) != 1 {
			t.Fatalf("CAC short-circuit made a second compaction request: %d calls", len(calls))
		}
		if requests := client.Requests(); len(requests) != 3 {
			t.Fatalf("CAC preparation unexpectedly started a new model turn: %d requests", len(requests))
		}
		if _, active := f.authority.SessionExecution(sessionID); active {
			t.Fatal("CAC preparation left an active Session execution")
		}
		requireWorkflowCatalogStatus(t, f, source.SessionID, projectpb.SessionStatus_SESSION_STATUS_STOPPED)
	}
}

func TestPostCommitDiagnosticPreservesApprovalAndCACBoundary(t *testing.T) {
	client := NewCompactingScriptedClient(
		llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true, SupportsResponsesCompact: true, SupportsPromptCacheKey: true},
		[]llm.CompactionResponse{workflowPostCompletionCompactionResponse("source")},
		ScriptedToolBatch("first", llm.ToolCall{ID: "first", Name: string(toolspec.ToolCompleteNode), Input: json.RawMessage(`{"transition":"next_1","commentary":"done"}`)}),
		ScriptedToolBatch("second", llm.ToolCall{ID: "second", Name: string(toolspec.ToolCompleteNode), Input: json.RawMessage(`{"transition":"next_2","commentary":"done"}`)}),
		ScriptedFinalAnswer(`{"commentary":"target"}`),
	)
	f := newCurrentNodeRunnerFixtureWithPersistenceGate(t, client)
	f.cfg.Settings.CompactionMode = config.CompactionModeNative
	f.changeConfig(t, f.cfg)
	threshold := 1
	f.cfg.Settings.Workflow.PreCompactionTokens = &threshold
	f.changeConfig(t, f.cfg)
	var observed atomic.Bool
	f.persistenceGate.FailAfterCommitWhen(func(session.PersistedStoreSnapshot) bool {
		return len(client.CompactionCalls()) > 0 && observed.Swap(true)
	}, errors.New("post-commit diagnostic"))
	task := f.createTask(t, createCurrentNodeThreeStepWorkflow(
		t, f.store, "Post-commit diagnostic",
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "First."},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "Second."},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "reviewer", prompt: "Review."},
	))
	f.startTask(t, task)
	approval := f.waitForPendingApproval(t, task.ID)
	f.waitForTaskQuiescence(t, task.ID)
	if !observed.Load() {
		t.Fatal("post-commit persistence diagnostic was not injected")
	}
	if pending, err := f.store.ListPendingApprovals(context.Background(), task.ID); err != nil ||
		len(pending) != 1 || pending[0].ID != approval.ID {
		t.Fatalf("pending Approval after diagnostic = %+v, err = %v", pending, err)
	}
	if _, err := f.controller.ApplyPendingApproval(context.Background(), approval.ID); err != nil {
		t.Fatalf("apply Approval after diagnostic: %v", err)
	}
	requests := f.waitForModelRequests(t, 3)
	checkpoints := 0
	for _, item := range requests[2].Items {
		if item.Type == llm.ResponseItemTypeCompaction {
			checkpoints++
		}
	}
	if len(client.CompactionCalls()) != 1 || checkpoints != 1 {
		t.Fatalf("CAC boundary = %d compactions, %d checkpoints; want 1, 1", len(client.CompactionCalls()), checkpoints)
	}
}

func TestDisabledCACRetriesExistingTargetOnResumeAfterConfigurationChange(t *testing.T) {
	runDisabledCACResumeAfterConfigurationChange(t, false)
}

func TestDisabledCACRetriesExistingTargetOnResumeAfterConfigurationChangeWithOpenRuntime(t *testing.T) {
	runDisabledCACResumeAfterConfigurationChange(t, true)
}

func runDisabledCACResumeAfterConfigurationChange(t *testing.T, keepRuntimeOpen bool) {
	client := NewCompactingScriptedClient(
		llm.ProviderCapabilities{
			ProviderID:               "test",
			SupportsResponsesAPI:     true,
			SupportsResponsesCompact: true,
			SupportsPromptCacheKey:   true,
		},
		[]llm.CompactionResponse{{
			OutputItems: []llm.ResponseItem{llm.ResponseItem{
				Type:             llm.ResponseItemTypeCompaction,
				ID:               textutil.Value("target-time-cac"),
				EncryptedContent: textutil.Value("encrypted"),
			}},
			Usage: llm.Usage{InputTokens: textutil.Value(1_000), OutputTokens: textutil.Value(100), WindowTokens: 200_000, ContextUsage: &llm.ContextUsage{Tokens: 1_000, MeasurementPoint: llm.ContextMeasurementInput}},
		}},
		ScriptedToolBatch(
			"complete first node",
			llm.ToolCall{
				ID:    "complete-first",
				Name:  string(toolspec.ToolCompleteNode),
				Input: json.RawMessage(`{"transition":"next_1","commentary":"first done"}`),
			},
		),
		ScriptedToolBatch(
			"complete second node",
			llm.ToolCall{
				ID:    "complete-second",
				Name:  string(toolspec.ToolCompleteNode),
				Input: json.RawMessage(`{"transition":"next_2","commentary":"second done"}`),
			},
		),
		ScriptedFinalAnswer(`{"commentary":"resumed target done"}`),
	)
	f := newCurrentNodeRunnerFixtureWithClient(t, client)
	f.cfg.Settings.CompactionMode = config.CompactionModeNone
	f.changeConfig(t, f.cfg)
	workflowID := createCurrentNodeThreeStepWorkflow(
		t,
		f.store,
		"Resume disabled CAC",
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "Complete the first node."},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "Complete the second node."},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "reviewer", prompt: "Review the work."},
	)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)
	approval := f.waitForPendingApproval(t, task.ID)
	f.waitForTaskQuiescence(t, approval.Source.TaskID)
	if _, err := f.controller.ApplyPendingApproval(context.Background(), approval.ID); err == nil {
		t.Fatal("disabled lazy compaction did not surface its preparation failure")
	}
	interrupted := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			nodes[0].Scheduling != nil &&
			nodes[0].Scheduling.Interruption != nil
	})[0]
	if interrupted.SessionID == nil {
		t.Fatal("disabled CAC target lost its assigned Session")
	}
	f.waitForTaskQuiescence(t, interrupted.Reference.TaskID)
	if keepRuntimeOpen {
		f.openRetainedRuntime(t, *interrupted.SessionID)
	}
	f.cfg.Settings.CompactionMode = config.CompactionModeNative
	f.changeConfig(t, f.cfg)
	if _, err := f.controller.ResumeTask(context.Background(), task.ID, nil); err != nil {
		t.Fatalf("resume disabled CAC target: %v", err)
	}
	requests := f.waitForModelRequests(t, 3)
	if len(client.CompactionCalls()) != 1 {
		t.Fatalf("resumed target-time compactions = %d, want one", len(client.CompactionCalls()))
	}
	if requests[2].SessionID == nil || *requests[2].SessionID != interrupted.SessionID.String() {
		t.Fatalf("resumed target Session = %v, want assigned Session %v", requests[2].SessionID, interrupted.SessionID)
	}
	if len(requests) != 3 {
		t.Fatalf("resumed model requests = %d, want source, source, target", len(requests))
	}
	record, err := f.metadata.ResolvePersistedSession(context.Background(), interrupted.SessionID.String())
	if err != nil {
		t.Fatalf("resolve resumed target Session: %v", err)
	}
	if record.Meta == nil ||
		record.Meta.Continuation == nil ||
		record.Meta.Continuation.AgentRole == nil ||
		*record.Meta.Continuation.AgentRole != "reviewer" {
		t.Fatalf("resumed target Session role = %+v, want reviewer", record.Meta)
	}
}

func TestWorkflowPostCompletionCompactionPreservesOrdinaryContinueReplacementKey(t *testing.T) {
	client := NewCompactingScriptedClient(
		llm.ProviderCapabilities{
			ProviderID:               "test",
			SupportsResponsesAPI:     true,
			SupportsResponsesCompact: true,
			SupportsPromptCacheKey:   true,
		},
		[]llm.CompactionResponse{workflowPostCompletionCompactionResponse("ordinary continuation")},
		ScriptedToolBatch(
			"complete first node",
			llm.ToolCall{
				ID:    "complete-first",
				Name:  string(toolspec.ToolCompleteNode),
				Input: json.RawMessage(`{"transition":"next_1","commentary":"first done"}`),
			},
		),
		ScriptedToolBatch(
			"complete second node",
			llm.ToolCall{
				ID:    "complete-second",
				Name:  string(toolspec.ToolCompleteNode),
				Input: json.RawMessage(`{"transition":"next_2","commentary":"second done"}`),
			},
		),
		ScriptedRuntimeError(ErrScriptedRuntime),
	)
	f := newCurrentNodeRunnerFixtureWithClient(t, client)
	f.cfg.Settings.CompactionMode = config.CompactionModeNative
	f.changeConfig(t, f.cfg)
	threshold := 1
	f.cfg.Settings.Workflow.PreCompactionTokens = &threshold
	f.changeConfig(t, f.cfg)
	workflowID := createCurrentNodeThreeStepWorkflowWithTransition(
		t,
		f.store,
		"Ordinary post-turn continuation",
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "Complete the first node."},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "Complete the second node.", completionMode: string(config.WorkflowCompletionModeTool)},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "Continue the work."},
		currentNodeLinearTransition{
			id:               "next_2",
			mode:             workflow.ContextModeContinueSession,
			requiresApproval: true,
			contextSource:    workflow.ContextSource{Kind: workflow.ContextSourceImmediateSource},
		},
	)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)
	approval := f.waitForPendingApproval(t, task.ID)
	f.waitForTaskQuiescence(t, approval.Source.TaskID)
	if _, err := f.controller.ApplyPendingApproval(context.Background(), approval.ID); err != nil {
		t.Fatalf("apply ordinary continuation Approval: %v", err)
	}
	requests := f.waitForModelRequests(t, 3)
	requireToolCompletionRequests(t, requests[1:])
	if len(client.CompactionCalls()) != 1 {
		t.Fatalf("ordinary continuation post-completions = %d, want one", len(client.CompactionCalls()))
	}
	if requests[1].PromptCacheKey == "" || requests[2].PromptCacheKey == "" ||
		requests[1].PromptCacheKey != requests[2].PromptCacheKey {
		t.Fatalf("ordinary continuation cache keys = %q/%q, want the same non-empty Session key", requests[1].PromptCacheKey, requests[2].PromptCacheKey)
	}
}

func TestPostTurnCompactionDiagnosticReleasesAssignedSuccessor(t *testing.T) {
	f := newCurrentNodeRunnerFixture(
		t,
		ScriptedToolBatch(
			"complete first node",
			llm.ToolCall{
				ID:    "complete-first",
				Name:  string(toolspec.ToolCompleteNode),
				Input: json.RawMessage(`{"transition":"next","commentary":"first done"}`),
			},
		),
		ScriptedRuntimeError(ErrScriptedRuntime),
	)
	workflowID := createCurrentNodeTwoStepWorkflow(
		t,
		f.store,
		"Post-turn diagnostic successor",
		workflow.ContextModeCompactAndContinueSession,
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "Complete the first node."},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "reviewer", prompt: "Review the work."},
	)
	task := f.createTask(t, workflowID)
	source := f.startTask(t, task)

	target := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			!nodes[0].Reference.Equal(source)
	})[0].Reference
	f.waitForTaskQuiescence(t, source.TaskID)
	if target.NodeID == source.NodeID {
		t.Fatalf("successor reference = %v, want a distinct target", target)
	}
}

func TestCompletedReplacementSynchronizesRetainedResidentSessionTools(t *testing.T) {
	for _, managed := range []bool{false, true} {
		t.Run(fmt.Sprintf("managed=%t", managed), func(t *testing.T) {
			ctx := context.Background()
			f := newCurrentNodeRunnerFixture(t, ScriptedCancellation(),
				ScriptedToolBatch("relative operations", llm.ToolCall{
					ID: "relative-operations", Name: string(toolspec.ToolExecCommand),
					Input: json.RawMessage(`{"cmd":"pwd > actual-cwd; cat relative-input > relative-output; printf reopened > relative-input"}`),
				}), ScriptedCancellation())
			workflowID := createCurrentNodeAgentWorkflowWithCompletionMode(t, f.store, string(config.WorkflowCompletionModeTool))
			workflowfixture.SaveStoreGraph(t, ctx, f.store, workflowID, func(definition workflow.Definition, request *workflowstore.WorkflowGraphSaveRequest) {
				agentID := workflow.NodeIDOf(nodeByKindRunnerTest(t, definition, workflow.NodeKindAgent))
				groupID := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
				request.TransitionGroups = append(request.TransitionGroups, workflow.TransitionGroup{
					ID: groupID, WorkflowID: workflowID, SourceNodeID: agentID, TransitionID: "reopen", DisplayName: "Reopen",
				})
				request.Edges = append(request.Edges, workflow.Edge{
					ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: workflowID,
					TransitionGroupID: groupID, Key: "reopen", TargetNodeID: agentID,
					AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured,
					ContextMode: workflow.ContextModeContinueSession, ContextSource: workflow.ContextSource{Kind: workflow.ContextSourcePreviousTargetOrNew},
					PromptTemplate: "Reopen the task.",
				})
			})
			task := f.createTask(t, workflowID)
			initial, worktrees := prepareMissingWorktreeCompletion(t, f, task, testsetup.NewGitEmulator())
			original := *initial.Root.Managed
			source := f.startTaskWithExecutionTarget(t, task, &initial)
			initialNodes := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
				return len(nodes) == 1 && nodes[0].Scheduling != nil && nodes[0].Scheduling.Interruption != nil
			})
			if len(f.client.Requests()) == 0 {
				t.Fatalf("initial execution failed: %+v", initialNodes[0].Scheduling.Interruption)
			}
			f.waitForModelRequests(t, 1)
			f.waitForTaskQuiescence(t, task.ID)
			meta := f.onlyProjectSessionMeta(t)
			if _, err := f.commitCurrentNode(ctx, workflowstore.CurrentNodeCompletionRequest{Source: source, TransitionID: "done"}); err != nil {
				t.Fatal(err)
			}
			sessionID, err := runtimeids.ParseSessionID(meta.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			attachment := f.openPreparedRuntime(t, ctx, sessionID, original.Root, f.runtimeRequests()[0])

			replacement := &workflowstore.ExecutionTargetCandidate{
				Snapshot: workflowstore.ExecutionTargetSnapshot{Mode: workflowcontract.ExecutionTargetModeNone, Provenance: workflowstore.ExecutionTargetProvenanceResolved},
				Root:     workflowstore.ExecutionRoot{SourceWorkspaceID: f.workspaceID, SourceWorkspaceRoot: f.workspace},
			}
			if managed {
				replacement.Snapshot = initial.Snapshot
				created, err := worktrees.CreateWorktree(ctx, &worktreepb.CreateRequest{
					SetupOperationId: worktreecontract.NewSetupOperationID().String(),
					Scope:            worktreecontract.WorkspaceManagementScope(f.projectID, f.workspaceID, nil),
					Spec:             &worktreepb.CreateSpec{BaseRef: textutil.Value("HEAD"), CreateBranch: true, BranchName: textutil.Value("replacement")},
				})
				if err != nil {
					t.Fatal(err)
				}
				facts := created.Worktree.Topology.GetRegistered()
				replacement.Root.Managed = &workflowstore.ManagedExecutionRoot{WorktreeID: facts.Kent.WorktreeId, Root: facts.Git.CanonicalRoot}
			}
			for _, root := range []string{original.Root, replacement.Root.EffectiveRoot()} {
				if err := os.WriteFile(filepath.Join(root, "relative-input"), []byte("preserved"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			prepared, err := f.store.PrepareManualMove(ctx, workflowstore.ManualMoveRequest{
				TaskID: task.ID, TargetNodeID: source.NodeID, TransitionKey: textutil.Value(workflow.TransitionID("reopen")),
			})
			if err != nil {
				t.Fatal(err)
			}
			moved, err := f.controller.ManualMove(ctx, prepared, func(context.Context) (*workflowstore.ExecutionTargetCandidate, error) {
				return replacement, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if moved.Outcome != workflowstore.ManualMoveResultOutcomeApplied ||
				len(moved.Mutation.Created) != 1 ||
				moved.Mutation.Created[0].SessionID == nil ||
				*moved.Mutation.Created[0].SessionID != sessionID {
				t.Fatalf("reopening replaced retained Session: %+v", moved)
			}
			f.waitForModelRequests(t, 3)
			f.waitForTaskQuiescence(t, task.ID)
			root := replacement.Root.EffectiveRoot()
			for path, want := range map[string]string{
				filepath.Join(original.Root, "relative-input"): "preserved",
				filepath.Join(root, "relative-input"):          "reopened",
				filepath.Join(root, "relative-output"):         "preserved",
				filepath.Join(root, "actual-cwd"):              root + "\n",
			} {
				if got, err := os.ReadFile(path); err != nil || string(got) != want {
					t.Fatalf("tool effect %s = %q, want %q: %v", path, got, want, err)
				}
			}
			if count := f.workflowAssignmentRecordCount(t, sessionID); count != 2 {
				t.Fatalf("retained assignment history count = %d", count)
			}
			if err := f.authority.WithRuntime(ctx, attachment, func(context.Context, *agentruntime.Engine) error { return nil }); err != nil {
				t.Fatalf("original resident resource was replaced: %v", err)
			}
		})
	}
}

func TestResumeRetainsEstablishedSessionContractAndAttachedRuntime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCurrentNodeRunnerFixture(
			t,
			ScriptedCancellation(),
			ScriptedCancellation(),
		)
		workflowID := createCurrentNodeAgentWorkflowWithCompletionMode(
			t,
			f.store,
			string(config.WorkflowCompletionModeTool),
		)
		task := f.createTask(t, workflowID)
		currentNode := f.startTask(t, task)
		f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
			return len(nodes) == 1 &&
				nodes[0].Reference.Equal(currentNode) &&
				nodes[0].Scheduling != nil &&
				nodes[0].Scheduling.Interruption != nil &&
				len(f.client.Requests()) == 1
		})
		f.waitForTaskQuiescence(t, currentNode.TaskID)

		meta := f.onlyProjectSessionMeta(t)
		sessionID, err := runtimeids.ParseSessionID(meta.SessionID)
		if err != nil {
			t.Fatalf("parse workflow Session id: %v", err)
		}
		descriptor, err := session.NewOpenSessionDescriptor(sessionID)
		if err != nil {
			t.Fatalf("open workflow Session descriptor: %v", err)
		}
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		deadline := time.Now().Add(currentNodeRunnerWait)
		for {
			admission, clearErr := f.authority.WithDormantSessionStore(context.Background(), descriptor, func(_ context.Context, store *session.Store) error {
				return store.SetContinuationContext(session.ContinuationContext{})
			})
			if clearErr != nil {
				t.Fatalf("clear legacy workflow Session role: %v", clearErr)
			}
			if !admission.RuntimeAvailable {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("workflow Session runtime remained available after execution finalized")
			}
			time.Sleep(10 * time.Millisecond)
		}
		initialRuntime := f.runtimeRequests()[0]
		siblingWorkspace := t.TempDir()
		canonicalSiblingWorkspace, err := config.CanonicalWorkspaceRoot(siblingWorkspace)
		if err != nil {
			t.Fatalf("CanonicalWorkspaceRoot sibling: %v", err)
		}
		if _, err := f.metadata.AttachWorkspaceToProject(context.Background(), f.projectID, canonicalSiblingWorkspace); err != nil {
			t.Fatalf("AttachWorkspaceToProject sibling: %v", err)
		}
		f.openPreparedRuntime(t, context.Background(), sessionID, f.workspace, initialRuntime)

		subscription, err := f.runtimes.SubscribeSessionTranscript(
			context.Background(),
			&transcriptpb.SubscribeRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: sessionID.String()}}},
		)
		if err != nil {
			t.Fatalf("subscribe attached Session transcript: %v", err)
		}
		t.Cleanup(func() { _ = subscription.Close() })
		hydrationCtx, cancelHydration := context.WithTimeout(context.Background(), currentNodeRunnerWait)
		if _, err := subscription.Next(hydrationCtx); err != nil {
			cancelHydration()
			t.Fatalf("hydrate attached Session transcript: %v", err)
		}
		cancelHydration()

		workflowfixture.SaveStoreGraph(t, context.Background(), f.store, workflowID, func(_ workflow.Definition, request *workflowstore.WorkflowGraphSaveRequest) {
			for index := range request.Nodes {
				if request.Nodes[index].ID == currentNode.NodeID {
					request.Nodes[index].CompletionMode = string(config.WorkflowCompletionModeStructuredOutput)
					return
				}
			}
			t.Fatalf("current Node %q missing from Workflow graph", currentNode.NodeID)
		})
		if _, err := f.controller.ResumeTask(context.Background(), task.ID, nil); err != nil {
			t.Fatalf("resume task: %v", err)
		}
		eventCtx, cancelEvent := context.WithTimeout(context.Background(), currentNodeRunnerWait)
		event, err := subscription.Next(eventCtx)
		cancelEvent()
		if err != nil {
			t.Fatalf("attached transcript subscription did not receive resumed runtime event: %v", err)
		}
		if event.Sequence <= 1 {
			t.Fatalf("resumed runtime event sequence = %d, want post-hydration delivery", event.Sequence)
		}

		requests := f.waitForModelRequests(t, 2)
		requireToolCompletionRequests(t, requests)
		initialAssignments := workflowAssignments(requests[0])
		resumedAssignments := workflowAssignments(requests[1])
		if len(initialAssignments) != 1 || len(resumedAssignments) != 1 {
			t.Fatalf(
				"workflow assignments before/after Resume = %+v / %+v, want one unchanged assignment",
				initialAssignments,
				resumedAssignments,
			)
		}
		if resumedAssignments[0].sourcePath != initialAssignments[0].sourcePath {
			t.Fatalf("resumed assignment = %+v, want %+v", resumedAssignments[0], initialAssignments[0])
		}
		f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
			return len(nodes) == 1 &&
				nodes[0].Reference.Equal(currentNode) &&
				nodes[0].Scheduling != nil &&
				nodes[0].Scheduling.Interruption != nil &&
				len(f.client.Requests()) == 2
		})
		f.waitForTaskQuiescence(t, currentNode.TaskID)
	})
}

func TestResumeRestoresAssignmentAfterDormantHistoryReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCurrentNodeRunnerFixtureWithClient(
			t,
			NewScriptedClient(
				llm.ProviderCapabilities{
					ProviderID:             "test",
					SupportsResponsesAPI:   true,
					SupportsPromptCacheKey: true,
				},
				ScriptedCancellation(),
				ScriptedCancellation(),
			),
		)
		workflowID := createCurrentNodeAgentWorkflow(t, f.store)
		task := f.createTask(t, workflowID)
		currentNode := f.startTask(t, task)
		f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
			return len(nodes) == 1 &&
				nodes[0].Reference.Equal(currentNode) &&
				nodes[0].Scheduling != nil &&
				nodes[0].Scheduling.Interruption != nil &&
				len(f.client.Requests()) == 1
		})
		f.waitForTaskQuiescence(t, task.ID)
		beforeMeta := f.onlyProjectSessionMeta(t)
		beforeTarget, err := f.metadata.ResolveSessionExecutionTarget(context.Background(), beforeMeta.SessionID)
		if err != nil {
			t.Fatalf("resolve retained Session execution target before recovery: %v", err)
		}

		sessionID, descriptor := f.waitForDormantRetainedSession(t, task.ID)
		f.appendManualCompactionReplacement(t, descriptor)

		if _, err := f.controller.ResumeTask(context.Background(), task.ID, nil); err != nil {
			t.Fatalf("resume compacted retained Session: %v", err)
		}
		requests := f.waitForModelRequests(t, 2)
		assignments := workflowAssignments(requests[1])
		if len(assignments) != 1 ||
			assignments[0].sourcePath != workflowruntime.CurrentNodePromptIdentity(currentNode) {
			t.Fatalf("resumed compacted workflow assignments = %+v, want one exact Current Node assignment", assignments)
		}
		if requests[1].SessionID == nil || *requests[1].SessionID != sessionID.String() {
			t.Fatalf("resumed Session = %v, want retained Session %s", requests[1].SessionID, sessionID)
		}
		afterMeta := f.onlyProjectSessionMeta(t)
		afterNodes, err := f.store.ListCurrentNodes(context.Background(), task.ID)
		if err != nil {
			t.Fatalf("list Current Nodes after recovery: %v", err)
		}
		if len(afterNodes) != 1 ||
			!afterNodes[0].Reference.Equal(currentNode) ||
			afterNodes[0].SessionID == nil ||
			*afterNodes[0].SessionID != sessionID {
			t.Fatalf("Current Nodes after recovery = %+v, want retained %v/%s", afterNodes, currentNode, sessionID)
		}
		afterTarget, err := f.metadata.ResolveSessionExecutionTarget(context.Background(), afterMeta.SessionID)
		if err != nil {
			t.Fatalf("resolve retained Session execution target after recovery: %v", err)
		}
		if !proto.Equal(beforeTarget, afterTarget) {
			t.Fatalf("retained Session execution target changed across recovery: before=%+v after=%+v", beforeTarget, afterTarget)
		}
		var beforeRole, afterRole *string
		if beforeMeta.Continuation != nil && beforeMeta.Continuation.AgentRole != nil {
			beforeRole = beforeMeta.Continuation.AgentRole
		}
		if afterMeta.Continuation != nil && afterMeta.Continuation.AgentRole != nil {
			afterRole = afterMeta.Continuation.AgentRole
		}
		lockedDifferences := lockedContractDifferences(beforeMeta.Locked, afterMeta.Locked)
		if beforeMeta.SessionID != afterMeta.SessionID ||
			!optionalStringPointersEqual(beforeRole, afterRole) ||
			len(lockedDifferences) != 0 {
			t.Fatalf(
				"retained Session identity/contract changed across restoration: session=%q/%q role=%v/%v locked differences=%v",
				beforeMeta.SessionID,
				afterMeta.SessionID,
				beforeRole,
				afterRole,
				lockedDifferences,
			)
		}
		if (requests[0].StructuredOutput == nil) != (requests[1].StructuredOutput == nil) {
			t.Fatalf("completion mode changed across restoration: first=%v second=%v", requests[0].StructuredOutput != nil, requests[1].StructuredOutput != nil)
		}
		if requests[0].PromptCacheKey == "" || requests[1].PromptCacheKey != requests[0].PromptCacheKey {
			t.Fatalf("provider cache lineage changed across restoration: %q -> %q", requests[0].PromptCacheKey, requests[1].PromptCacheKey)
		}
	})
}

func optionalStringPointersEqual(left, right *string) bool {
	return left == nil && right == nil ||
		left != nil && right != nil && *left == *right
}

func lockedContractDifferences(left, right *session.LockedContract) []string {
	// History replacement clears the dispatch lock and the resumed request
	// establishes a new lock timestamp; the contract facts must remain exact.
	if left == nil || right == nil {
		if left == nil && right == nil {
			return nil
		}
		return []string{"presence"}
	}
	differences := make([]string, 0)
	if left.Model != right.Model {
		differences = append(differences, "model")
	}
	if left.Temperature != right.Temperature {
		differences = append(differences, "temperature")
	}
	if left.MaxOutputToken != right.MaxOutputToken {
		differences = append(differences, "max_output_token")
	}
	if left.SystemPrompt != right.SystemPrompt {
		differences = append(differences, "system_prompt")
	}
	if left.HasSystemPrompt != right.HasSystemPrompt {
		differences = append(differences, "has_system_prompt")
	}
	if left.ReviewerPrompt != right.ReviewerPrompt {
		differences = append(differences, "reviewer_prompt")
	}
	if left.HasReviewerPrompt != right.HasReviewerPrompt {
		differences = append(differences, "has_reviewer_prompt")
	}
	if !reflect.DeepEqual(left.EnabledTools, right.EnabledTools) {
		differences = append(differences, "enabled_tools")
	}
	if left.HasEnabledTools != right.HasEnabledTools {
		differences = append(differences, "has_enabled_tools")
	}
	if left.WebSearchMode != right.WebSearchMode {
		differences = append(differences, "web_search_mode")
	}
	if !reflect.DeepEqual(left.ToolPreambles, right.ToolPreambles) {
		differences = append(differences, "tool_preambles")
	}
	if !reflect.DeepEqual(left.ModelCapabilities, right.ModelCapabilities) {
		differences = append(differences, "model_capabilities")
	}
	if !reflect.DeepEqual(left.ProviderContract, right.ProviderContract) {
		differences = append(differences, "provider_contract")
	}
	return differences
}

func TestInteractivePreparedGenerationRestoresWorkflowAssignment(t *testing.T) {
	initial, reassignment, continuing := prompts.WorkflowTaskInstructionsPrompt,
		prompts.WorkflowTaskReassignmentPrompt, prompts.WorkflowTaskCompactionReminderPrompt
	prompts.WorkflowTaskInstructionsPrompt = "{{.TaskShortId}}"
	prompts.WorkflowTaskReassignmentPrompt = "{{.TaskShortId}}"
	prompts.WorkflowTaskCompactionReminderPrompt = "{{.TransitionPrompt}}"
	t.Cleanup(func() {
		prompts.WorkflowTaskInstructionsPrompt, prompts.WorkflowTaskReassignmentPrompt,
			prompts.WorkflowTaskCompactionReminderPrompt = initial, reassignment, continuing
	})
	for _, approvalCase := range []bool{false, true} {
		t.Run(fmt.Sprint("approval=", approvalCase), func(t *testing.T) {
			first := ScriptedFinalAnswer(`{"transition":"next","commentary":"ready"}`)
			gate := newActualManualCompactionResponseGate()
			if !approvalCase {
				first = ScriptedFinalAnswer("unfinished")
				first.BeforeResponse = gate.beforeResponse
			}
			t.Cleanup(gate.releaseResponse)
			firstReactivationResponse := testsetup.NewStartBarrier()
			messageResponse := testsetup.NewStartBarrier()
			resumedResponse := testsetup.NewStartBarrier()
			t.Cleanup(firstReactivationResponse.Unblock)
			t.Cleanup(messageResponse.Unblock)
			t.Cleanup(resumedResponse.Unblock)
			steps := []ScriptedRuntimeStep{first, ScriptedFinalAnswer("ordinary answer"), ScriptedFinalAnswer(`{"commentary":"finished"}`)}
			if !approvalCase {
				firstReactivation := ScriptedRuntimeStep{Response: llm.Response{Assistant: llm.Message{
					Role: llm.RoleAssistant, Phase: textutil.Value(llm.MessagePhaseCommentary), Content: textutil.Value("progress"),
				}}}
				firstReactivation.BeforeResponse = firstReactivationResponse.ArriveAndWait
				secondReactivation := ScriptedRuntimeStep{Response: llm.Response{Assistant: llm.Message{
					Role: llm.RoleAssistant, Phase: textutil.Value(llm.MessagePhaseCommentary), Content: textutil.Value("continuing"),
				}}}
				secondReactivation.BeforeResponse = messageResponse.ArriveAndWait
				resumed := ScriptedFinalAnswer(`{"commentary":"resumed"}`)
				resumed.BeforeResponse = resumedResponse.ArriveAndWait
				steps = []ScriptedRuntimeStep{
					{Response: llm.Response{Assistant: llm.Message{
						Role: llm.RoleAssistant, Phase: textutil.Value(llm.MessagePhaseCommentary), Content: textutil.Value("progress"),
					}}},
					first,
					firstReactivation,
					secondReactivation,
					resumed,
				}
			}
			client := NewCompactingScriptedClient(llm.ProviderCapabilities{
				ProviderID: "test", SupportsResponsesAPI: true, SupportsResponsesCompact: true,
			}, []llm.CompactionResponse{workflowPostCompletionCompactionResponse("interactive summary")},
				steps...)
			f := newCurrentNodeRunnerFixtureWithClient(t, client)
			f.cfg.Settings.CompactionMode = config.CompactionModeNative
			f.changeConfig(t, f.cfg)
			workflowID := createCurrentNodeLinearWorkflow(t, f.store, "Interactive takeover",
				[]currentNodeWorkflowStep{
					{kind: workflow.NodeKindAgent, role: "coder", prompt: "Source assignment."},
					{kind: workflow.NodeKindAgent, role: "coder", prompt: "Target assignment."},
				}, []currentNodeLinearTransition{{
					id: "next", mode: workflow.ContextModeContinueSession, requiresApproval: approvalCase,
				}})
			task := f.createTask(t, workflowID)
			source := f.startTask(t, task)
			var approval workflow.PendingApproval
			if approvalCase {
				approval = f.waitForPendingApproval(t, task.ID)
			} else {
				gate.wait(t)
				if err := f.controller.Interrupt(t.Context(), workflowexecution.InterruptSelector{TaskID: task.ID}); err != nil {
					t.Fatal(err)
				}
			}
			f.waitForTaskQuiescence(t, task.ID)
			association, err := f.store.LatestTaskSessionForNode(t.Context(), source)
			if err != nil {
				t.Fatal(err)
			}
			sessionID := association.SessionID
			f.openRetainedRuntime(t, sessionID)
			if err := f.authority.WithCurrentRuntime(t.Context(), sessionID, func(ctx context.Context, engine *agentruntime.Engine) error {
				return engine.CompactContextAdmissionWithAcceptance(ctx, runtimeinput.ManualCompactionAdmission{Guidance: textutil.Value("interactive")}, nil)
			}); err != nil {
				t.Fatal(err)
			}
			f.waitForManualCompaction(t, sessionID, client)
			service := runtimecontrol.NewService(f.authority, f.metadata).
				WithPromptHistoryStore(f.metadata)
			message := "ordinary conversation"
			submission, err := service.SubmitUserTurn(t.Context(), &runtimepb.SubmitUserTurnRequest{QueueItemId: runtimeids.NewQueueItemID().String(), SessionId: sessionID.String(), Input: &runtimepb.UserTurnInput{
				Input: &runtimepb.UserTurnInput_Text{Text: message}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if submission.GetQueued() == nil || submission.GetQueued().GetQueueItemId() == "" {
				t.Fatalf("message submission = %+v, want accepted input", submission)
			}
			waitForBarrier := func(barrier *testsetup.StartBarrier) {
				t.Helper()
				select {
				case <-barrier.Entered():
				case <-time.After(currentNodeRunnerWait):
					t.Fatal("scripted model response did not reach its barrier")
				}
			}
			if approvalCase {
				f.waitForAssistantFinal(t, sessionID, "ordinary answer")
				f.waitForSessionExecutionQuiescence(t, sessionID)
				if _, err := f.controller.ApplyPendingApproval(t.Context(), approval.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				waitForBarrier(firstReactivationResponse)
				requests := client.Requests()
				if len(requests) < 3 {
					t.Fatalf("message-triggered request count = %d, want at least three", len(requests))
				}
				containsUserMessage := func(request llm.Request) bool {
					for _, item := range request.Items {
						if item.Role != nil && *item.Role == llm.RoleUser && item.Content != nil && *item.Content == message {
							return true
						}
					}
					return false
				}
				messageRequestCount := 3
				if !containsUserMessage(requests[2]) {
					firstReactivationResponse.Unblock()
					waitForBarrier(messageResponse)
					requests = client.Requests()
					if len(requests) < 4 || !containsUserMessage(requests[3]) {
						t.Fatal("message-triggered Workflow did not deliver input to a later model request")
					}
					messageRequestCount = 4
				}
				messageRequest := requests[messageRequestCount-1]
				if messageRequest.SessionID == nil || *messageRequest.SessionID != sessionID.String() {
					t.Fatal("message was delivered in a different Session")
				}
				messageAssignments := workflowAssignments(messageRequest)
				if len(messageAssignments) != 1 {
					t.Fatalf("message-request assignments = %+v, want exactly one", messageAssignments)
				}
				messageAssignment := messageRequest.Items[messageAssignments[0].index].Content
				if messageAssignment == nil || *messageAssignment != "Source assignment." {
					t.Fatalf("message-request assignment = %v, want source assignment", messageAssignment)
				}
				reactivationRequest := requests[2]
				if reactivationRequest.SessionID == nil || *reactivationRequest.SessionID != sessionID.String() {
					t.Fatal("message-triggered Workflow changed Session")
				}
				assignments := workflowAssignments(reactivationRequest)
				if len(assignments) != 1 {
					t.Fatalf("message-triggered assignments = %+v, want exactly one", assignments)
				}
				assignmentContent := reactivationRequest.Items[assignments[0].index].Content
				if assignmentContent == nil || *assignmentContent != "Source assignment." {
					t.Fatalf("message-triggered assignment = %v, want source assignment", assignmentContent)
				}
				liveResume, err := f.controller.ResumeTask(t.Context(), task.ID, nil)
				if err != nil || liveResume.Outcome != workflowexecution.TaskResumeNoOp {
					t.Fatalf("Resume while message-triggered execution is live = %+v, %v; want no-op", liveResume, err)
				}
				if got := len(client.Requests()); got != messageRequestCount {
					t.Fatalf("live Resume changed provider request count from %d to %d", messageRequestCount, got)
				}
				if err := f.controller.Interrupt(t.Context(), workflowexecution.InterruptSelector{TaskID: task.ID}); err != nil {
					t.Fatal(err)
				}
				f.waitForTaskQuiescence(t, task.ID)
				f.waitForSessionExecutionQuiescence(t, sessionID)
				resumed, err := f.controller.ResumeTask(t.Context(), task.ID, nil)
				if err != nil || resumed.Outcome != workflowexecution.TaskResumeApplied {
					t.Fatalf("Resume interrupted message-triggered execution = %+v, %v; want applied", resumed, err)
				}
				resumeGate := resumedResponse
				if messageRequestCount == 3 {
					resumeGate = messageResponse
				}
				waitForBarrier(resumeGate)
				requests = f.waitForModelRequests(t, messageRequestCount+1)
				request := requests[len(requests)-1]
				assignments = workflowAssignments(request)
				if len(assignments) != 1 {
					t.Fatalf("resumed assignments = %+v, want exactly one", assignments)
				}
				content := request.Items[assignments[0].index].Content
				if content == nil || *content != "Source assignment." {
					t.Fatalf("resumed assignment = %v, want source assignment", content)
				}
				if request.SessionID == nil || *request.SessionID != sessionID.String() {
					t.Fatal("manual Resume changed Session")
				}
				if err := f.controller.Interrupt(t.Context(), workflowexecution.InterruptSelector{TaskID: task.ID}); err != nil {
					t.Fatal(err)
				}
				f.waitForTaskQuiescence(t, task.ID)
			}
			if approvalCase {
				requests := f.waitForModelRequests(t, 3)
				f.waitForTaskQuiescence(t, task.ID)
				request := requests[2]
				assignments := workflowAssignments(request)
				if len(assignments) != 1 {
					t.Fatalf("restored assignments = %+v, want exactly one", assignments)
				}
				content := request.Items[assignments[0].index].Content
				if content == nil || *content != task.ShortID {
					t.Fatalf("assignment content = %v, want domain value %q", content, task.ShortID)
				}
				if request.SessionID == nil || *request.SessionID != sessionID.String() {
					t.Fatal("interactive takeover changed Session")
				}
			}
			if len(client.CompactionCalls()) != 1 {
				t.Fatal("workflow dispatch compacted prepared interactive generation")
			}
		})
	}
}

func TestResumeRestoresAssignmentAfterActualManualCompactionWithOpenRuntime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recovery := newActualManualCompactionRecovery(t)
		f := recovery.fixture
		if _, err := f.controller.ResumeTask(context.Background(), recovery.task.ID, nil); err != nil {
			t.Fatalf("resume manually compacted retained Session: %v", err)
		}
		requests := f.waitForModelRequests(t, len(recovery.initialRequests)+1)
		assignments := workflowAssignments(requests[len(requests)-1])
		if len(assignments) != 1 ||
			assignments[0].sourcePath != workflowruntime.CurrentNodePromptIdentity(recovery.currentNode) {
			t.Fatalf("resumed manually compacted assignments = %+v, want one exact Current Node assignment", assignments)
		}
		if requests[len(requests)-1].SessionID == nil ||
			*requests[len(requests)-1].SessionID != recovery.sessionID.String() {
			t.Fatalf(
				"resumed Session = %v, want retained Session %s",
				requests[len(requests)-1].SessionID,
				recovery.sessionID,
			)
		}
		if recovery.initialRequests[0].PromptCacheKey == "" ||
			requests[len(requests)-1].PromptCacheKey != recovery.initialRequests[0].PromptCacheKey {
			t.Fatalf(
				"manual recovery cache keys = %q/%q, want the same non-empty key",
				recovery.initialRequests[0].PromptCacheKey,
				requests[len(requests)-1].PromptCacheKey,
			)
		}
	})
}

func TestResumeRestoresAssignmentAfterActualManualCompactionWithDormantRuntime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recovery := newActualManualCompactionRecovery(t)
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if _, err := recovery.fixture.controller.ResumeTask(context.Background(), recovery.task.ID, nil); err != nil {
			t.Fatalf("resume manually compacted dormant Session: %v", err)
		}
		requests := recovery.fixture.waitForModelRequests(t, len(recovery.initialRequests)+1)
		assignments := workflowAssignments(requests[len(requests)-1])
		if len(assignments) != 1 ||
			assignments[0].sourcePath != workflowruntime.CurrentNodePromptIdentity(recovery.currentNode) {
			t.Fatalf("resumed dormant assignments = %+v, want one exact Current Node assignment", assignments)
		}
		if requests[len(requests)-1].SessionID == nil ||
			*requests[len(requests)-1].SessionID != recovery.sessionID.String() {
			t.Fatalf(
				"resumed dormant Session = %v, want retained Session %s",
				requests[len(requests)-1].SessionID,
				recovery.sessionID,
			)
		}
	})
}

type actualManualCompactionRecovery struct {
	fixture         *currentNodeRunnerFixture
	task            workflowstore.TaskRecord
	currentNode     workflow.CurrentNodeReference
	sessionID       runtimeids.SessionID
	client          *compactingScriptedClient
	initialRequests []llm.Request
	responseGate    *actualManualCompactionResponseGate
}

type actualManualCompactionResponseGate struct {
	started      chan struct{}
	release      chan struct{}
	startedOnce  sync.Once
	releasedOnce sync.Once
}

func newActualManualCompactionResponseGate() *actualManualCompactionResponseGate {
	return &actualManualCompactionResponseGate{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (g *actualManualCompactionResponseGate) beforeResponse(ctx context.Context) error {
	g.startedOnce.Do(func() { close(g.started) })
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (g *actualManualCompactionResponseGate) wait(t *testing.T) {
	t.Helper()
	select {
	case <-g.started:
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("resumed model response did not reach its scripted gate")
	}
}

func (g *actualManualCompactionResponseGate) releaseResponse() {
	if g == nil {
		return
	}
	g.releasedOnce.Do(func() { close(g.release) })
}

func newActualManualCompactionRecovery(t *testing.T) actualManualCompactionRecovery {
	return newActualManualCompactionRecoveryWithOptions(t, false, nil)
}

func newActualManualCompactionRecoveryWithPersistenceGate(
	t *testing.T,
	withPersistenceGate bool,
) actualManualCompactionRecovery {
	return newActualManualCompactionRecoveryWithOptions(t, withPersistenceGate, nil)
}

func newActualManualCompactionRecoveryWithResponseGate(
	t *testing.T,
	withPersistenceGate bool,
) actualManualCompactionRecovery {
	return newActualManualCompactionRecoveryWithOptions(
		t,
		withPersistenceGate,
		newActualManualCompactionResponseGate(),
	)
}

func newActualManualCompactionRecoveryWithOptions(
	t *testing.T,
	withPersistenceGate bool,
	responseGate *actualManualCompactionResponseGate,
) actualManualCompactionRecovery {
	resumedResponse := ScriptedFinalAnswer(`{"commentary":"resumed"}`)
	if responseGate != nil {
		resumedResponse.BeforeResponse = responseGate.beforeResponse
	}
	client := NewCompactingScriptedClient(
		llm.ProviderCapabilities{
			ProviderID:               "test",
			SupportsResponsesAPI:     true,
			SupportsResponsesCompact: true,
			SupportsPromptCacheKey:   true,
		},
		[]llm.CompactionResponse{workflowPostCompletionCompactionResponse("manual recovery")},
		ScriptedRuntimeStep{
			Response: llm.Response{
				Assistant: llm.Message{
					Role:    llm.RoleAssistant,
					Phase:   textutil.Value(llm.MessagePhaseCommentary),
					Content: textutil.Value("progress"),
				},
			},
		},
		ScriptedCancellation(),
		resumedResponse,
	)
	var f *currentNodeRunnerFixture
	if withPersistenceGate {
		f = newCurrentNodeRunnerFixtureWithPersistenceGate(t, client)
	} else {
		f = newCurrentNodeRunnerFixtureWithClient(t, client)
	}
	f.cfg.Settings.CompactionMode = config.CompactionModeNative
	f.changeConfig(t, f.cfg)
	workflowID := createCurrentNodeAgentWorkflow(t, f.store)
	task := f.createTask(t, workflowID)
	currentNode := f.startTask(t, task)
	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			nodes[0].Reference.Equal(currentNode) &&
			nodes[0].Scheduling != nil &&
			nodes[0].Scheduling.Interruption != nil &&
			len(client.Requests()) >= 1
	})
	f.waitForTaskQuiescence(t, task.ID)
	initialRequests := f.waitForModelRequests(t, 2)
	sessionID, _ := f.waitForDormantRetainedSession(t, task.ID)
	f.openRetainedRuntime(t, sessionID)

	if err := f.authority.WithCurrentRuntime(
		context.Background(),
		sessionID,
		func(ctx context.Context, engine *agentruntime.Engine) error {
			return engine.CompactContextAdmissionWithAcceptance(ctx, runtimeinput.ManualCompactionAdmission{Guidance: textutil.Value("manual recovery")}, nil)
		},
	); err != nil {
		t.Fatalf("schedule actual manual compaction: %v", err)
	}
	f.waitForManualCompaction(t, sessionID, client)

	return actualManualCompactionRecovery{
		fixture:         f,
		task:            task,
		currentNode:     currentNode,
		sessionID:       sessionID,
		client:          client,
		initialRequests: initialRequests,
		responseGate:    responseGate,
	}
}

func TestResumeRestoresAssignmentBeforeOpenRuntimeReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recovery := newActualManualCompactionRecoveryWithResponseGate(t, false)
		t.Cleanup(recovery.responseGate.releaseResponse)
		f := recovery.fixture
		if got := f.retainedRuntimeCompactionMode(t, recovery.sessionID); got != string(config.CompactionModeNative) {
			t.Fatalf("retained runtime compaction mode before replacement = %q, want native", got)
		}
		f.cfg.Settings.CompactionMode = config.CompactionModeLocal
		f.changeConfig(t, f.cfg)

		if _, err := f.controller.ResumeTask(context.Background(), recovery.task.ID, nil); err != nil {
			t.Fatalf("resume retained Session with replacement: %v", err)
		}
		requests := f.waitForModelRequests(t, len(recovery.initialRequests)+1)
		recovery.responseGate.wait(t)
		assignments := workflowAssignments(requests[len(requests)-1])
		if len(assignments) != 1 ||
			assignments[0].sourcePath != workflowruntime.CurrentNodePromptIdentity(recovery.currentNode) {
			t.Fatalf("replacement resumed assignments = %+v, want one exact Current Node assignment", assignments)
		}
		if got := f.retainedRuntimeCompactionMode(t, recovery.sessionID); got != string(config.CompactionModeLocal) {
			t.Fatalf("retained runtime compaction mode after replacement = %q, want local", got)
		}
	})
}

func TestResumeAssignmentFailurePreventsOpenRuntimeReplacementAndRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cause := errors.New("replacement assignment persistence failed")
		recovery := newActualManualCompactionRecoveryWithResponseGate(t, true)
		t.Cleanup(recovery.responseGate.releaseResponse)
		f := recovery.fixture
		f.cfg.Settings.CompactionMode = config.CompactionModeLocal
		f.changeConfig(t, f.cfg)
		identity := workflowruntime.CurrentNodePromptIdentity(recovery.currentNode)
		failureMatched := f.failWhenWorkflowAssignmentPersists(t, identity, cause)

		if _, err := f.controller.ResumeTask(context.Background(), recovery.task.ID, nil); err != nil {
			t.Fatalf("first Resume with replacement failure: %v", err)
		}
		f.waitForTaskQuiescence(t, recovery.task.ID)
		f.waitForCurrentNode(t, recovery.task.ID, func(nodes []workflow.CurrentNode) bool {
			return len(nodes) == 1 &&
				nodes[0].Scheduling != nil &&
				nodes[0].Scheduling.Interruption != nil &&
				nodes[0].Scheduling.Interruption.Reason == workflow.CurrentNodeInterruptionReason("workflow_runtime_start_failed")
		})
		if !failureMatched.Load() {
			t.Fatal("replacement assignment persistence failure predicate was not reached")
		}
		if got := len(recovery.client.Requests()); got != len(recovery.initialRequests) {
			t.Fatalf("provider requests after replacement failure = %d, want %d", got, len(recovery.initialRequests))
		}
		if got := f.retainedRuntimeCompactionMode(t, recovery.sessionID); got != string(config.CompactionModeNative) {
			t.Fatalf("retained runtime compaction mode after failed replacement = %q, want native", got)
		}
		assignmentRecords := f.workflowAssignmentRecordCount(t, recovery.sessionID)

		if _, err := f.controller.ResumeTask(context.Background(), recovery.task.ID, nil); err != nil {
			t.Fatalf("retry Resume after replacement failure: %v", err)
		}
		requests := f.waitForModelRequests(t, len(recovery.initialRequests)+1)
		recovery.responseGate.wait(t)
		assignments := workflowAssignments(requests[len(requests)-1])
		if len(assignments) != 1 || assignments[0].sourcePath != identity {
			t.Fatalf("retried replacement assignments = %+v, want one exact Current Node assignment", assignments)
		}
		if got := f.workflowAssignmentRecordCount(t, recovery.sessionID); got != assignmentRecords+1 {
			t.Fatalf("retried replacement assignment records = %d, want one newly committed assignment after rejected publication", got)
		}
		if got := f.retainedRuntimeCompactionMode(t, recovery.sessionID); got != string(config.CompactionModeLocal) {
			t.Fatalf("retained runtime compaction mode after retry = %q, want local", got)
		}
	})
}

func TestCompactAndContinueResumeRestoresAssignmentAfterPreActivationCompaction(t *testing.T) {
	cause := errors.New("target assignment persistence failed before activation")
	client := NewCompactingScriptedClient(
		llm.ProviderCapabilities{
			ProviderID:               "test",
			SupportsResponsesAPI:     true,
			SupportsResponsesCompact: true,
			SupportsPromptCacheKey:   true,
		},
		[]llm.CompactionResponse{workflowPostCompletionCompactionResponse("pre-activation")},
		ScriptedToolBatch(
			"complete source",
			llm.ToolCall{
				ID:    "complete-source",
				Name:  string(toolspec.ToolCompleteNode),
				Input: json.RawMessage(`{"transition":"next","commentary":"source done"}`),
			},
		),
		ScriptedFinalAnswer(`{"commentary":"resumed target"}`),
	)
	f := newCurrentNodeRunnerFixtureWithPersistenceGate(t, client)
	f.cfg.Settings.CompactionMode = config.CompactionModeNative
	f.changeConfig(t, f.cfg)
	workflowID := createCurrentNodeTwoStepWorkflow(
		t,
		f.store,
		"Pre-activation compaction recovery",
		workflow.ContextModeCompactAndContinueSession,
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "Complete the source.", completionMode: string(config.WorkflowCompletionModeTool)},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "reviewer", prompt: "Continue the target."},
	)
	definition, _, err := f.store.GetDefinition(context.Background(), workflowID)
	if err != nil {
		t.Fatalf("load pre-activation Workflow definition: %v", err)
	}
	var targetNodeID *workflow.NodeID
	agentNodeCount := 0
	for _, node := range definition.Nodes {
		if node.Kind() == workflow.NodeKindAgent {
			agentNodeCount++
			if agentNodeCount == 2 {
				value := workflow.NodeIDOf(node)
				targetNodeID = &value
				break
			}
		}
	}
	if targetNodeID == nil {
		t.Fatal("pre-activation Workflow target Agent Node is missing")
	}
	task := f.createTask(t, workflowID)
	targetReference, err := workflow.NewCurrentNodeReference(task.ID, *targetNodeID, nil)
	if err != nil {
		t.Fatalf("create target Current Node reference: %v", err)
	}
	identity := workflowruntime.CurrentNodePromptIdentity(targetReference)
	failureMatched := f.failWhenWorkflowAssignmentPersists(t, identity, cause)
	f.startTask(t, task)

	target := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			nodes[0].Reference.Equal(targetReference) &&
			nodes[0].SessionID != nil &&
			nodes[0].Scheduling != nil &&
			nodes[0].Scheduling.Interruption != nil &&
			len(client.Requests()) == 1
	})[0]
	f.waitForTaskQuiescence(t, task.ID)
	if !failureMatched.Load() {
		t.Fatal("target assignment persistence failure was not reached")
	}
	if got := len(client.CompactionCalls()); got != 1 {
		t.Fatalf("pre-activation compaction calls = %d, want one", got)
	}
	if target.SessionID == nil {
		t.Fatal("pre-activation target lost retained Session")
	}
	if _, err := f.controller.ResumeTask(context.Background(), task.ID, nil); err != nil {
		t.Fatalf("resume pre-activation target: %v", err)
	}
	requests := f.waitForModelRequests(t, 2)
	requireToolCompletionRequests(t, requests[:1])
	if requests[1].StructuredOutput == nil {
		t.Fatal("resumed compact-and-continue target lost its refreshed completion mode")
	}
	assignments := workflowAssignments(requests[1])
	if len(assignments) != 1 || assignments[0].sourcePath != identity {
		t.Fatalf("pre-activation resumed assignments = %+v, want one exact target assignment", assignments)
	}
	if requests[1].SessionID == nil || *requests[1].SessionID != target.SessionID.String() {
		t.Fatalf("pre-activation resumed Session = %v, want %s", requests[1].SessionID, *target.SessionID)
	}
	f.waitForTaskQuiescence(t, task.ID)
	f.waitForSessionExecutionQuiescence(t, *target.SessionID)
	if got := f.workflowAssignmentRecordCount(t, *target.SessionID); got != 2 {
		t.Fatalf("pre-activation Workflow assignment records = %d, want source and target assignments", got)
	}
}

func TestTaskResumeRetriesDormantAssignmentFailureThroughWorkflowOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cause := errors.New("workflow assignment persistence failed")
		f := newCurrentNodeRunnerFixtureWithPersistenceGate(
			t,
			NewScriptedClient(
				llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true},
				ScriptedCancellation(),
				ScriptedCancellation(),
			),
		)
		workflowID := createCurrentNodeAgentWorkflow(t, f.store)
		task := f.createTask(t, workflowID)
		currentNode := f.startTask(t, task)
		f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
			return len(nodes) == 1 &&
				nodes[0].Reference.Equal(currentNode) &&
				nodes[0].Scheduling != nil &&
				nodes[0].Scheduling.Interruption != nil &&
				len(f.client.Requests()) == 1
		})
		f.waitForTaskQuiescence(t, task.ID)
		sessionID, descriptor := f.waitForDormantRetainedSession(t, task.ID)
		f.appendManualCompactionReplacement(t, descriptor)
		identity := workflowruntime.CurrentNodePromptIdentity(currentNode)
		failureMatched := f.failWhenWorkflowAssignmentPersists(t, identity, cause)

		if _, err := f.controller.ResumeTask(context.Background(), task.ID, nil); err != nil {
			t.Fatalf("first Task Resume: %v", err)
		}
		f.waitForTaskQuiescence(t, task.ID)
		nodes := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
			return len(nodes) == 1 &&
				nodes[0].Scheduling != nil &&
				nodes[0].Scheduling.Interruption != nil &&
				nodes[0].Scheduling.Interruption.Reason == workflow.CurrentNodeInterruptionReason("workflow_runtime_start_failed")
		})
		if !failureMatched.Load() {
			t.Fatal("assignment persistence failure predicate was not reached")
		}
		if got := len(f.client.Requests()); got != 1 {
			t.Fatalf("provider requests after failed Task Resume = %d, want 1", got)
		}
		if nodes[0].Scheduling.Interruption.Detail.Code != "workflow_runtime_start_failed" {
			t.Fatalf("failed Task Resume interruption detail = %+v, want Workflow runtime failure", nodes[0].Scheduling.Interruption.Detail)
		}
		afterFailureAssignments := f.workflowAssignmentRecordCount(t, sessionID)
		var afterFailureProjection *string
		_, err := f.authority.WithDormantSessionStore(
			context.Background(),
			descriptor,
			func(_ context.Context, store *session.Store) error {
				var projectionErr error
				afterFailureProjection, projectionErr = store.ActiveWorkflowAssignmentIdentity()
				return projectionErr
			},
		)
		if err != nil {
			t.Fatalf("load assignment after failed Task Resume: %v", err)
		}

		if _, err := f.controller.ResumeTask(context.Background(), task.ID, nil); err != nil {
			t.Fatalf("retry Task Resume: %v", err)
		}
		requests := f.waitForModelRequests(t, 2)
		assignments := workflowAssignments(requests[1])
		if len(assignments) != 1 ||
			assignments[0].sourcePath != workflowruntime.CurrentNodePromptIdentity(currentNode) {
			t.Fatalf("retried workflow assignments = %+v, want one exact Current Node assignment", assignments)
		}
		if requests[1].SessionID == nil || *requests[1].SessionID != sessionID.String() {
			t.Fatalf("retried Session = %v, want retained Session %s", requests[1].SessionID, sessionID)
		}
		wantAssignments := afterFailureAssignments
		if afterFailureProjection == nil {
			wantAssignments++
		}
		if got := f.workflowAssignmentRecordCount(t, sessionID); got != wantAssignments {
			t.Fatalf("retried Workflow assignment records = %d, want %d", got, wantAssignments)
		}
	})
}

func requestAdvertisesTool(request llm.Request, id toolspec.ID) bool {
	for _, tool := range request.Tools {
		if tool.Name == string(id) {
			return true
		}
	}
	return false
}

func TestCurrentNodeAgentUsesDurableCommentCountWithoutReadingCommentBodies(t *testing.T) {
	f := newMemoryCurrentNodeRunnerFixture(t, ScriptedFinalAnswer(`{"commentary":"done"}`))
	workflowID := createCurrentNodeAgentWorkflow(t, f.store)
	task := f.createTask(t, workflowID)
	if _, err := f.store.AddComment(context.Background(), task.ID, "first confidential comment", "user", "user-1"); err != nil {
		t.Fatalf("add first comment: %v", err)
	}
	if _, err := f.store.AddComment(context.Background(), task.ID, "second confidential comment", "user", "user-1"); err != nil {
		t.Fatalf("add second comment: %v", err)
	}
	f.startTask(t, task)
	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].Scheduling == nil
	})
	if requests := f.client.Requests(); len(requests) != 1 {
		t.Fatalf("model requests = %d, want one", len(requests))
	}
}

func TestCurrentNodeTaskAwarenessFollowsTerminalChanges(t *testing.T) {
	f := newMemoryCurrentNodeRunnerFixture(t)
	workflowID := createCurrentNodeAgentWorkflow(t, f.store)
	blocker := f.createTask(t, workflowID)
	blocked := f.createTask(t, workflowID)
	if _, err := f.store.AddTaskDependency(context.Background(), workflowstore.TaskDependencyAddRequest{
		BlockerTaskID: blocker.ID,
		BlockedTaskID: blocked.ID,
	}); err != nil {
		t.Fatalf("add Task dependency: %v", err)
	}
	assertAwareness := func(want int64) {
		t.Helper()
		awareness, err := f.starter.taskAwarenessSource.TaskAwareness(context.Background(), blocked.ID)
		if err != nil {
			t.Fatalf("TaskAwareness: %v", err)
		}
		if awareness.UnsatisfiedDependencyCount != int64(want) {
			t.Fatalf("awareness unsatisfied count = %d, want %d", awareness.UnsatisfiedDependencyCount, want)
		}
	}
	assertAwareness(1)

	definition, _, err := f.store.GetDefinition(context.Background(), workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	for index, kind := range []workflow.NodeKind{workflow.NodeKindTerminal, workflow.NodeKindStart} {
		preflight, err := f.store.PrepareManualMove(context.Background(), workflowstore.ManualMoveRequest{
			TaskID: blocker.ID, TargetNodeID: currentNodeKindID(t, definition, kind),
		})
		if err != nil {
			t.Fatal(err)
		}
		plan, err := f.store.PlanManualMove(context.Background(), preflight, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.CommitManualMove(context.Background(), plan, nil); err != nil {
			t.Fatal(err)
		}
		assertAwareness(int64(index))
	}

	started, err := f.commitTaskStart(context.Background(), blocker.ID)
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	if len(started.Mutation.Created) != 1 {
		t.Fatalf("started Current Nodes = %+v, want one", started.Mutation.Created)
	}
	if _, err := f.commitCurrentNode(context.Background(), workflowstore.CurrentNodeCompletionRequest{
		Source: started.Mutation.Created[0].Reference, TransitionID: "done",
	}); err != nil {
		t.Fatalf("complete blocker to ordinary terminal: %v", err)
	}
	assertAwareness(0)
}

func currentNodeKindID(t *testing.T, definition workflow.Definition, kind workflow.NodeKind) workflow.NodeID {
	t.Helper()
	for _, node := range definition.Nodes {
		if node.Kind() == kind {
			return workflow.NodeIDOf(node)
		}
	}
	t.Fatalf("workflow definition has no %s node", kind)
	return ""
}

func TestCurrentNodeRuntimePreparationFailureLeavesTaskUnstarted(t *testing.T) {
	f := newMemoryCurrentNodeRunnerFixture(t)
	workflowID := createCurrentNodeAgentWorkflow(t, f.store)
	task := f.createTask(t, workflowID)
	definition := f.cfg.Settings.Connections[(*f.cfg.Settings.Connection)[0]]
	definition.Capabilities = config.ProviderCapabilitiesOverride{
		ProviderID:           "test",
		SupportsResponsesAPI: true,
	}
	f.cfg.Settings.Connections[(*f.cfg.Settings.Connection)[0]] = definition
	f.changeConfig(t, f.cfg)
	f.mu.Lock()
	f.clientErr = errors.New("provider unavailable")
	f.mu.Unlock()

	started, err := f.controller.StartTask(
		context.Background(),
		task.ID,
		&workflowstore.ExecutionTargetCandidate{
			Snapshot: workflowstore.ExecutionTargetSnapshot{Mode: workflowcontract.ExecutionTargetModeNone, Provenance: workflowstore.ExecutionTargetProvenanceResolved},
			Root:     workflowstore.ExecutionRoot{SourceWorkspaceID: f.workspaceID, SourceWorkspaceRoot: f.workspace},
		},
	)
	if !errors.Is(err, f.clientErr) || len(started.Mutation.Created) != 0 {
		t.Fatalf("StartTask = %+v, %v; want unapplied provider failure", started, err)
	}
	if count, err := f.store.CountTaskSessions(context.Background(), task.ID); err != nil || count != 0 {
		t.Fatalf("Session count after preparation failure = %d, %v; want none", count, err)
	}
	nodes, err := f.store.ListCurrentNodes(context.Background(), task.ID)
	if err != nil || len(nodes) != 1 || nodes[0].SessionID != nil || nodes[0].Scheduling != nil {
		t.Fatalf("Current Nodes after preparation failure = %+v, %v; want Start", nodes, err)
	}
	target, err := f.store.GetTaskExecutionTargetContext(context.Background(), task.ID)
	if err != nil || target.Task.ExecutionTarget != nil {
		t.Fatalf("target after preparation failure = %+v, %v; want unlocked", target, err)
	}
}

func TestCurrentNodeContinuationModesReuseTheRetainedSession(t *testing.T) {
	f := newCurrentNodeRunnerFixture(
		t,
		ScriptedFinalAnswer(`{"transition":"next","commentary":"first"}`),
		ScriptedFinalAnswer(`{"commentary":"second"}`),
	)
	workflowID := createCurrentNodeChainedWorkflow(t, f.store, workflow.ContextModeContinueSession)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)
	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].Scheduling == nil
	})
	if count, err := f.store.CountTaskSessions(context.Background(), task.ID); err != nil || count != 1 {
		t.Fatalf("retained Session count = %d, %v; want one reused Session", count, err)
	}
	if requests := f.client.Requests(); len(requests) != 2 {
		t.Fatalf("model requests = %d, want one turn for each Current Node", len(requests))
	}
}

func TestInitialStartCommittedAssignmentDiagnosticInterruptsWithoutStartingRuntime(t *testing.T) {
	diagnostic := errors.New("initial assignment observer diagnostic")
	var diagnosticMatched atomic.Bool
	f := newCurrentNodeRunnerFixtureWithPersistenceGate(t, NewScriptedClient(
		llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true},
	))
	f.persistenceGate.FailWhen(func(snapshot session.PersistedStoreSnapshot) bool {
		state := snapshot.Meta.ActiveWorkflowAssignmentState
		if state == nil || state.Identity == nil {
			return false
		}
		return !diagnosticMatched.Swap(true)
	}, diagnostic)
	workflowID := createCurrentNodeAgentWorkflow(t, f.store)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)

	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			nodes[0].Scheduling != nil &&
			nodes[0].Scheduling.State == workflow.CurrentNodeSchedulingInterrupted
	})
	if !diagnosticMatched.Load() {
		t.Fatal("initial assignment observer diagnostic was not exercised")
	}
	if requests := f.client.Requests(); len(requests) != 0 {
		t.Fatalf("model requests = %d, want no Runtime start", len(requests))
	}
}

func TestFanoutContinuationFreshBranchSettingsAndOriginalSourceResume(t *testing.T) {
	f := newCurrentNodeRunnerFixture(t,
		ScriptedToolBatch("source completed", llm.ToolCall{
			ID: "source-split", Name: string(toolspec.ToolCompleteNode),
			Input: json.RawMessage(`{"transition":"split"}`),
		}),
		ScriptedFinalAnswer(`{"commentary":"branch completed"}`),
		ScriptedFinalAnswer(`{"commentary":"branch completed"}`),
		ScriptedToolBatch("original source resumed", llm.ToolCall{
			ID: "source-done", Name: string(toolspec.ToolCompleteNode),
			Input: json.RawMessage(`{"transition":"finish_source"}`),
		}),
	)
	f.cfg.Settings.CompactionMode = config.CompactionModeNone
	f.changeConfig(t, f.cfg)
	workflowID, branches := createCurrentNodeFanoutContinuationWorkflow(t, f.store, false)
	resumeID := workflow.NodeID(runtimeids.NewGraphEntityID())
	resumeGroup := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	workflowfixture.SaveStoreGraph(t, t.Context(), f.store, workflowID, func(definition workflow.Definition, request *workflowstore.WorkflowGraphSaveRequest) {
		done := currentNodeKindID(t, definition, workflow.NodeKindTerminal)
		join := currentNodeKindID(t, definition, workflow.NodeKindJoin)
		for index := range request.Nodes {
			switch request.Nodes[index].Key {
			case "source":
				request.Nodes[index].CompletionMode = string(config.WorkflowCompletionModeTool)
			case "branch_a":
				request.Nodes[index].CompletionMode = string(config.WorkflowCompletionModeStructuredOutput)
			case "branch_b":
				request.Nodes[index].SubagentRole = "reviewer"
				request.Nodes[index].CompletionMode = string(config.WorkflowCompletionModeStructuredOutput)
			}
		}
		request.Nodes = append(request.Nodes, workflowstore.NodeRecord{
			ID: resumeID, WorkflowID: workflowID, Key: "resume_source", Kind: workflow.NodeKindAgent,
			DisplayName: "Resume source", SubagentRole: "coder", CompletionMode: string(config.WorkflowCompletionModeTool),
		})
		var joinGroup workflow.TransitionGroupID
		for _, group := range request.TransitionGroups {
			if group.SourceNodeID == join {
				joinGroup = group.ID
			}
		}
		for index := range request.Edges {
			edge := &request.Edges[index]
			if edge.TransitionGroupID == joinGroup {
				edge.TargetNodeID = resumeID
				edge.ContextMode = workflow.ContextModeContinueSession
				edge.ContextSource = workflow.ContextSource{Kind: workflow.ContextSourceSelectedNode, NodeKey: "source"}
				edge.PromptTemplate = "Resume the original source."
			}
		}
		request.TransitionGroups = append(request.TransitionGroups, workflow.TransitionGroup{
			ID: resumeGroup, WorkflowID: workflowID, SourceNodeID: resumeID, TransitionID: "finish_source", DisplayName: "Done",
		})
		request.Edges = append(request.Edges, workflow.Edge{
			ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: workflowID,
			TransitionGroupID: resumeGroup, Key: "done", TargetNodeID: done,
			ContextMode: workflow.ContextModeNewSession, AssigneeSelection: workflow.AssigneeSelectionConfigured,
			ThinkingSelection: workflow.ThinkingSelectionConfigured,
		})
	})
	task := f.createTask(t, workflowID)
	source := f.startTask(t, task)
	requests := f.waitForModelRequests(t, 3)
	sourceAssociation, err := f.store.LatestTaskSessionForNode(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[runtimeids.SessionID]bool{sourceAssociation.SessionID: true}
	for key, node := range branches {
		reference, err := workflow.NewCurrentNodeReference(task.ID, node, &key)
		if err != nil {
			t.Fatal(err)
		}
		association, err := f.store.LatestTaskSessionForNode(t.Context(), reference)
		if err != nil {
			t.Fatal(err)
		}
		if ids[association.SessionID] {
			t.Fatal("fanout branch did not receive a distinct new Session")
		}
		ids[association.SessionID] = true
		matched := false
		for _, request := range requests {
			if request.SessionID == nil || *request.SessionID != association.SessionID.String() {
				continue
			}
			matched = true
			if request.StructuredOutput == nil {
				t.Fatal("new branch Session retained the source tool-completion snapshot")
			}
			if key == "branch_b" && request.Model != "workflow-reviewer" {
				t.Fatal("new branch Session retained the source Assignee")
			}
			if len(request.Items) < len(requests[0].Items) ||
				!reflect.DeepEqual(request.Items[:len(requests[0].Items)], requests[0].Items) {
				t.Fatal("fanout branch did not preserve the exact source request context")
			}
			assignment := workflowruntime.CurrentNodePromptIdentity(source)
			inherited := false
			for _, item := range request.Items {
				inherited = inherited || (item.MessageType != nil && *item.MessageType == llm.MessageTypeWorkflowMode &&
					item.SourcePath != nil && *item.SourcePath == assignment)
				if item.Type == llm.ResponseItemTypeCompaction {
					t.Fatal("continue_session fanout compacted source history")
				}
			}
			if !inherited {
				t.Fatal("fanout branch lost the copied source context")
			}
		}
		if !matched {
			t.Fatal("branch never executed")
		}
	}
	requests = f.waitForModelRequests(t, 4)
	f.waitForTaskQuiescence(t, task.ID)
	resumed, err := workflow.NewCurrentNodeReference(task.ID, resumeID, nil)
	if err != nil {
		t.Fatal(err)
	}
	association, err := f.store.LatestTaskSessionForNode(t.Context(), resumed)
	if err != nil || association.SessionID != sourceAssociation.SessionID {
		t.Fatalf("join successor did not resume original source: %+v, %v", association, err)
	}
	if requests[0].SessionID == nil || requests[3].SessionID == nil ||
		*requests[0].SessionID != *requests[3].SessionID || requests[0].PromptCacheKey != requests[3].PromptCacheKey ||
		requests[3].StructuredOutput != nil || requests[3].Model != requests[0].Model {
		t.Fatal("resuming original source replaced its identity, cache binding, or retained settings")
	}
}

func TestCurrentNodeFanoutContinuationClonesAndBindsEachBranchSession(t *testing.T) {
	f := newCurrentNodeRunnerFixture(
		t,
		ScriptedFinalAnswer(`{"transition":"split","commentary":"source"}`),
		ScriptedFinalAnswer(`{"commentary":"branch"}`),
		ScriptedFinalAnswer(`{"commentary":"branch"}`),
	)
	workflowID, branchNodeIDs := createCurrentNodeFanoutContinuationWorkflow(t, f.store, false)
	task := f.createTask(t, workflowID)
	source := f.startTask(t, task)

	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && !nodes[0].Reference.IsBranchScoped() && nodes[0].Scheduling == nil
	})
	sourceAssociation, err := f.store.LatestTaskSessionForNode(context.Background(), source)
	if err != nil {
		t.Fatalf("resolve source Session association: %v", err)
	}
	branchAssociations := make([]workflowstore.TaskSessionAssociation, 0, len(branchNodeIDs))
	for branchKey, nodeID := range branchNodeIDs {
		reference, err := workflow.NewCurrentNodeReference(task.ID, nodeID, &branchKey)
		if err != nil {
			t.Fatalf("create branch %q Current Node reference: %v", branchKey, err)
		}
		association, err := f.store.LatestTaskSessionForNode(context.Background(), reference)
		if err != nil {
			t.Fatalf("resolve branch %q Session association: %v", branchKey, err)
		}
		if association.SessionID == sourceAssociation.SessionID {
			t.Fatalf("branch %q reused source Session %q, want fan-out clone", branchKey, association.SessionID)
		}
		branchAssociations = append(branchAssociations, association)
	}
	if len(branchAssociations) != 2 || branchAssociations[0].SessionID == branchAssociations[1].SessionID {
		t.Fatalf("branch Session associations = %+v, want two distinct clones", branchAssociations)
	}
	if count, err := f.store.CountTaskSessions(context.Background(), task.ID); err != nil || count != 3 {
		t.Fatalf("retained Session count = %d, %v; want source plus two fan-out clones", count, err)
	}
}

func TestCurrentNodeDirectStartFanoutWaitsForEveryBranchAtJoin(t *testing.T) {
	f := newMemoryCurrentNodeRunnerFixture(t)
	workflowID, branchNodes := createCurrentNodeDirectStartFanoutWorkflow(t, f.store)
	task := f.createTask(t, workflowID)
	started, err := f.commitTaskStart(context.Background(), task.ID)
	if err != nil || len(started.Mutation.Created) != 2 {
		t.Fatalf("direct Start result = %+v, %v; want both branches placed", started.Mutation, err)
	}
	branchA, branchB := branchNodes["branch_a"], branchNodes["branch_b"]
	startedByNode := make(map[workflow.NodeID]workflow.CurrentNode, len(started.Mutation.Created))
	for _, currentNode := range started.Mutation.Created {
		startedByNode[currentNode.Reference.NodeID] = currentNode
	}
	first, firstExists := startedByNode[branchA]
	second, secondExists := startedByNode[branchB]
	if !firstExists || !secondExists {
		t.Fatalf("direct Start branches = %+v, want both graph targets", started.Mutation.Created)
	}
	if _, err := f.commitCurrentNode(context.Background(), workflowstore.CurrentNodeCompletionRequest{
		Source: first.Reference, TransitionID: "join_a",
	}); err != nil {
		t.Fatalf("complete first Start branch: %v", err)
	}
	waiting, err := f.store.ListCurrentNodes(context.Background(), task.ID)
	if err != nil || len(waiting) != 1 || !waiting[0].Reference.Equal(second.Reference) {
		t.Fatalf("Join advanced before every Start branch arrived: %+v, %v", waiting, err)
	}

	if _, err := f.commitCurrentNode(context.Background(), workflowstore.CurrentNodeCompletionRequest{
		Source: second.Reference, TransitionID: "join_b",
	}); err != nil {
		t.Fatalf("complete second Start branch: %v", err)
	}
	definition, _, err := f.store.GetDefinition(context.Background(), workflowID)
	if err != nil {
		t.Fatalf("load direct Start workflow: %v", err)
	}
	terminalID := currentNodeKindID(t, definition, workflow.NodeKindTerminal)
	completed, err := f.store.ListCurrentNodes(context.Background(), task.ID)
	if err != nil || len(completed) != 1 || completed[0].Reference.NodeID != terminalID {
		t.Fatalf("Join did not release its successor after every branch arrived: %+v, %v", completed, err)
	}
	if completed[0].Reference.IsBranchScoped() {
		t.Fatalf("Join successor remained branch-scoped: %+v", completed[0].Reference)
	}
	if requests := f.client.Requests(); len(requests) != 0 {
		t.Fatalf("model requests during Start placement and Join progression = %d, want none", len(requests))
	}
}

func TestCurrentNodeFanoutCompactResumeReusesEstablishedBranchSessions(t *testing.T) {
	f := newCurrentNodeRunnerFixture(
		t,
		ScriptedFinalAnswer(`{"transition":"split","commentary":"source"}`),
		ScriptedCancellation(),
		ScriptedCancellation(),
		ScriptedFinalAnswer(`{"commentary":"branch resumed"}`),
		ScriptedFinalAnswer(`{"commentary":"branch resumed"}`),
	)
	workflowID, branchNodeIDs := createCurrentNodeFanoutContinuationWorkflow(t, f.store, false)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)
	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == len(branchNodeIDs) &&
			len(nodes) > 0 &&
			nodes[0].Reference.IsBranchScoped() &&
			nodes[0].Scheduling != nil &&
			nodes[0].Scheduling.Interruption != nil
	})
	f.waitForTaskQuiescence(t, task.ID)
	workflowfixture.SaveStoreGraph(t, context.Background(), f.store, workflowID, func(_ workflow.Definition, request *workflowstore.WorkflowGraphSaveRequest) {
		for index := range request.Edges {
			if request.Edges[index].TargetNodeID == branchNodeIDs["branch_a"] ||
				request.Edges[index].TargetNodeID == branchNodeIDs["branch_b"] {
				request.Edges[index].ContextMode = workflow.ContextModeCompactAndContinueSession
			}
		}
	})

	before := make(map[workflow.CurrentNodeReference]runtimeids.SessionID, len(branchNodeIDs))
	for branchKey, nodeID := range branchNodeIDs {
		reference, err := workflow.NewCurrentNodeReference(task.ID, nodeID, &branchKey)
		if err != nil {
			t.Fatalf("create branch %q Current Node reference: %v", branchKey, err)
		}
		association, err := f.store.LatestTaskSessionForNode(context.Background(), reference)
		if err != nil {
			t.Fatalf("resolve branch %q Session association: %v", branchKey, err)
		}
		before[reference] = association.SessionID
	}
	if count, err := f.store.CountTaskSessions(context.Background(), task.ID); err != nil || count != int64(len(branchNodeIDs)+1) {
		t.Fatalf("retained Session count before branch Resume = %d, %v; want source plus branches", count, err)
	}

	if _, err := f.controller.ResumeTask(context.Background(), task.ID, nil); err != nil {
		t.Fatalf("resume interrupted compact-and-continue branches: %v", err)
	}
	requests := f.waitForModelRequests(t, len(branchNodeIDs)+1+len(branchNodeIDs))
	for reference, sessionID := range before {
		foundAssignment := false
		wantIdentity := workflowruntime.CurrentNodePromptIdentity(reference)
		for _, request := range requests[len(branchNodeIDs)+1:] {
			if request.SessionID == nil || *request.SessionID != sessionID.String() {
				continue
			}
			for _, assignment := range workflowAssignments(request) {
				if assignment.sourcePath == wantIdentity {
					foundAssignment = true
					break
				}
			}
		}
		if !foundAssignment {
			t.Fatalf("resumed branch %v did not receive assignment %q", reference, wantIdentity)
		}
		association, err := f.store.LatestTaskSessionForNode(context.Background(), reference)
		if err != nil {
			t.Fatalf("resolve resumed branch %v Session association: %v", reference, err)
		}
		if association.SessionID != sessionID {
			t.Fatalf("resumed branch %v Session = %s, want retained %s", reference, association.SessionID, sessionID)
		}
	}
	if count, err := f.store.CountTaskSessions(context.Background(), task.ID); err != nil || count != int64(len(branchNodeIDs)+1) {
		t.Fatalf("retained Session count after branch Resume = %d, %v; want unchanged source plus branches", count, err)
	}
}

func TestWorkflowPostCompletionCompactsFanoutSourceBeforeBranchClones(t *testing.T) {
	for _, committed := range []bool{true, false} {
		t.Run(fmt.Sprintf("source-boundary-committed=%t", committed), func(t *testing.T) {
			responses := []llm.CompactionResponse{workflowPostCompletionCompactionResponse("completed fan-out source")}
			if !committed {
				responses = append(responses, workflowPostCompletionCompactionResponse("second lazy branch"))
			}
			client := NewCompactingScriptedClient(
				llm.ProviderCapabilities{
					ProviderID:               "test",
					SupportsResponsesAPI:     true,
					SupportsResponsesCompact: true,
					SupportsPromptCacheKey:   true,
				},
				responses,
				ScriptedFinalAnswer(`{"transition":"split","commentary":"source"}`),
				ScriptedFinalAnswer(`{"commentary":"branch a"}`),
				ScriptedFinalAnswer(`{"commentary":"branch b"}`),
			)
			f := newCurrentNodeRunnerFixtureForConfig(t, client, false, config.LoadOptions{Tools: "patch"}, true, testsetup.OpenStore, nil)
			f.cfg.Settings.CompactionMode = config.CompactionModeNative
			f.changeConfig(t, f.cfg)
			threshold := 1
			f.cfg.Settings.Workflow.PreCompactionTokens = &threshold
			f.changeConfig(t, f.cfg)
			incoming := f.cfg
			var file strings.Builder
			file.WriteString("model = \"workflow-base\"\ncompaction_mode = \"native\"\n[workflow]\ncompletion_mode = \"structured_output\"\npre_compaction_tokens = 1\n[reviewer]\nfrequency = \"off\"\n")
			for name, tool := range map[string]toolspec.ID{"coder": toolspec.ToolExecCommand, "reviewer": toolspec.ToolWriteStdin} {
				fmt.Fprintf(&file, "[subagents.%s]\nmodel = %q\n[subagents.%s.tools]\n", name, "workflow-"+name, name)
				for _, id := range toolspec.CatalogIDs() {
					if _, configurable := toolspec.ParseConfigID(toolspec.ConfigName(id)); !configurable {
						continue
					}
					fmt.Fprintf(&file, "%s = %t\n", toolspec.ConfigName(id), id == tool)
				}
			}
			if err := os.WriteFile(filepath.Join(incoming.PersistenceRoot, "config.toml"), []byte(file.String()), 0o600); err != nil {
				t.Fatal(err)
			}
			testsetup.WriteProviderSettings(t, incoming.PersistenceRoot, incoming.Settings)
			var err error
			incoming, err = config.Load(f.workspace, f.workspace, config.LoadOptions{ConfigRoot: incoming.PersistenceRoot})
			if err != nil {
				t.Fatal(err)
			}
			f.cfg, err = config.ApplyLoadOptionsToSnapshot(incoming, config.LoadOptions{Tools: "patch"})
			if err != nil {
				t.Fatal(err)
			}
			if !committed {
				f.cfg.Settings.CompactionMode = config.CompactionModeNone
				f.changeConfig(t, f.cfg)
			}
			workflowID, branchNodeIDs := createCurrentNodeFanoutWorkflow(t, f.store, true, workflow.ContextModeCompactAndContinueSession)
			workflowfixture.SaveStoreGraph(t, t.Context(), f.store, workflowID, func(_ workflow.Definition, request *workflowstore.WorkflowGraphSaveRequest) {
				for index := range request.Nodes {
					if request.Nodes[index].ID == branchNodeIDs["branch_b"] {
						request.Nodes[index].SubagentRole = "reviewer"
					}
				}
			})
			task := f.createTask(t, workflowID)
			source := f.startTask(t, task)

			approval := f.waitForPendingApproval(t, task.ID)
			f.waitForTaskQuiescence(t, source.TaskID)
			sourceCalls := 0
			if committed {
				sourceCalls = 1
			}
			if len(client.CompactionCalls()) != sourceCalls {
				t.Fatalf("fan-out source post-completion compactions = %d, want %d", len(client.CompactionCalls()), sourceCalls)
			}
			f.cfg = incoming
			f.changeConfig(t, incoming)
			f.restartRuntime(t)
			if _, err := f.controller.ApplyPendingApproval(context.Background(), approval.ID); err != nil {
				t.Fatalf("apply fan-out Approval: %v", err)
			}
			requests := f.waitForModelRequests(t, 3)
			f.waitForTaskQuiescence(t, task.ID)
			wantCompactions := 1
			if !committed {
				wantCompactions = 2
			}
			if got := len(client.CompactionCalls()); got != wantCompactions {
				t.Fatalf("compactions = %d, want %d", got, wantCompactions)
			}
			for _, request := range client.CompactionCalls() {
				if request.Model != requests[0].Model || !reflect.DeepEqual(request.Tools, requests[0].Tools) {
					t.Fatalf("compaction did not preserve outgoing configuration: model=%s tools=%v", request.Model, request.Tools)
				}
			}
			for _, request := range requests[1:] {
				want := toolspec.ToolExecCommand
				if request.Model == "workflow-reviewer" {
					want = toolspec.ToolWriteStdin
				}
				seen := false
				for _, tool := range request.Tools {
					if tool.Name == string(toolspec.ToolPatch) || (tool.Name == string(toolspec.ToolExecCommand) && want != toolspec.ToolExecCommand) ||
						(tool.Name == string(toolspec.ToolWriteStdin) && want != toolspec.ToolWriteStdin) {
						t.Fatalf("branch %s received unwanted tool %s", request.Model, tool.Name)
					}
					seen = seen || tool.Name == string(want)
				}
				if !seen {
					t.Fatalf("branch %s did not receive its own tool %s", request.Model, want)
				}
			}
			for index, request := range requests[1:] {
				checkpoints := 0
				for _, item := range request.Items {
					if item.Type == llm.ResponseItemTypeCompaction {
						checkpoints++
					}
				}
				if checkpoints != 1 {
					t.Fatalf("branch request %d compaction checkpoints = %d, want one", index+2, checkpoints)
				}
			}
			if requests[1].PromptCacheKey == "" ||
				requests[2].PromptCacheKey == "" ||
				requests[1].PromptCacheKey == requests[2].PromptCacheKey ||
				requests[0].PromptCacheKey == requests[1].PromptCacheKey ||
				requests[0].PromptCacheKey == requests[2].PromptCacheKey {
				t.Fatalf(
					"fan-out cache lineage keys = %q/%q/%q, want three distinct non-empty keys",
					requests[0].PromptCacheKey,
					requests[1].PromptCacheKey,
					requests[2].PromptCacheKey,
				)
			}
			sourceAssociation, err := f.store.LatestTaskSessionForNode(context.Background(), source)
			if err != nil {
				t.Fatalf("resolve source Session association: %v", err)
			}
			sourceRecord, err := f.metadata.ResolvePersistedSession(t.Context(), sourceAssociation.SessionID.String())
			if err != nil {
				t.Fatal(err)
			}
			if sourceRecord.Meta.RetainedToolSelection == nil || !reflect.DeepEqual(sourceRecord.Meta.RetainedToolSelection.Tools, []toolspec.ID{toolspec.ToolPatch}) {
				t.Fatal("fan-out changed the source's retained list")
			}
			branchSessionIDs := make(map[runtimeids.SessionID]struct{}, len(branchNodeIDs))
			for branchKey, nodeID := range branchNodeIDs {
				reference, err := workflow.NewCurrentNodeReference(task.ID, nodeID, &branchKey)
				if err != nil {
					t.Fatalf("create branch %q Current Node reference: %v", branchKey, err)
				}
				association, err := f.store.LatestTaskSessionForNode(context.Background(), reference)
				if err != nil {
					t.Fatalf("resolve branch %q Session association: %v", branchKey, err)
				}
				if association.SessionID == sourceAssociation.SessionID {
					t.Fatalf("branch %q reused source Session %q after pre-compaction", branchKey, association.SessionID)
				}
				branchSessionIDs[association.SessionID] = struct{}{}
				record, err := f.metadata.ResolvePersistedSession(t.Context(), association.SessionID.String())
				if err != nil {
					t.Fatal(err)
				}
				if record.Meta.RetainedToolSelection != nil {
					t.Fatal("continuation copy inherited or re-adopted the source list")
				}
			}
			if len(branchSessionIDs) != len(branchNodeIDs) {
				t.Fatalf("fan-out branch Session lineages = %+v, want one distinct clone per branch", branchSessionIDs)
			}
		})
	}
}

func TestCurrentNodeFanoutExecutionFailureKeepsAssignedBranchesResumable(t *testing.T) {
	sourceResponseStarted := make(chan struct{})
	sourceResponseRelease := make(chan struct{})
	var releaseSource sync.Once
	t.Cleanup(func() {
		releaseSource.Do(func() { close(sourceResponseRelease) })
	})
	f := newCurrentNodeRunnerFixture(
		t,
		ScriptedRuntimeStep{
			BeforeResponse: func(ctx context.Context) error {
				close(sourceResponseStarted)
				select {
				case <-sourceResponseRelease:
					return nil
				case <-ctx.Done():
					return context.Cause(ctx)
				}
			},
			Response: ScriptedFinalAnswer(`{"transition":"split","commentary":"source"}`).Response,
		},
		ScriptedCancellation(),
		ScriptedCancellation(),
	)
	workflowID, branchNodeIDs := createCurrentNodeFanoutContinuationWorkflow(t, f.store, false)
	task := f.createTask(t, workflowID)
	source := f.startTask(t, task)
	select {
	case <-sourceResponseStarted:
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("source Current Node did not start")
	}
	sourceNodes := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			nodes[0].Reference.Equal(source) &&
			nodes[0].SessionID != nil
	})
	sourceSessionID := *sourceNodes[0].SessionID

	releaseSource.Do(func() { close(sourceResponseRelease) })
	branches := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		if len(nodes) != len(branchNodeIDs) {
			return false
		}
		for _, node := range nodes {
			if node.Scheduling == nil ||
				node.Scheduling.State != workflow.CurrentNodeSchedulingInterrupted {
				return false
			}
		}
		return true
	})
	branchSessionIDs := map[runtimeids.SessionID]struct{}{}
	for _, branch := range branches {
		if branch.SessionID == nil {
			t.Fatalf("branch %v has no resumable Session", branch.Reference)
		}
		if *branch.SessionID == sourceSessionID {
			t.Fatalf("branch %v reused source Session %q instead of its assigned clone", branch.Reference, sourceSessionID)
		}
		branchSessionIDs[*branch.SessionID] = struct{}{}
		if err := f.store.ValidateCurrentNodeSessionBinding(
			context.Background(),
			*branch.SessionID,
			branch.Reference,
		); err != nil {
			t.Fatalf("validate resumable branch Session binding %v: %v", branch.Reference, err)
		}
	}
	if len(branchSessionIDs) != len(branchNodeIDs) {
		t.Fatalf("retained clone Sessions = %d, want one per branch", len(branchSessionIDs))
	}
	if count, err := f.store.CountTaskSessions(context.Background(), task.ID); err != nil || count != 3 {
		t.Fatalf("retained Session count after branch runtime failures = %d, %v; want source plus branch clones", count, err)
	}
}

func TestCurrentNodeContinuationWithActiveTranscriptSubscriberDoesNotBlockLaterAutomaticScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses POSIX shell scripts")
	}
	sourceResponseStarted := make(chan struct{})
	sourceResponseRelease := make(chan struct{})
	successorResponseStarted := make(chan struct{})
	successorResponseRelease := make(chan struct{})
	var releaseSource sync.Once
	var releaseSuccessor sync.Once
	t.Cleanup(func() {
		releaseSource.Do(func() { close(sourceResponseRelease) })
		releaseSuccessor.Do(func() { close(successorResponseRelease) })
	})
	f := newMemoryCurrentNodeRunnerFixture(
		t,
		ScriptedRuntimeStep{
			BeforeResponse: func(ctx context.Context) error {
				close(sourceResponseStarted)
				select {
				case <-sourceResponseRelease:
					return nil
				case <-ctx.Done():
					return context.Cause(ctx)
				}
			},
			Response: ScriptedFinalAnswer(`{"transition":"next","commentary":"source done"}`).Response,
		},
		ScriptedRuntimeStep{
			BeforeResponse: func(ctx context.Context) error {
				close(successorResponseStarted)
				select {
				case <-successorResponseRelease:
					return nil
				case <-ctx.Done():
					return context.Cause(ctx)
				}
			},
			Response: ScriptedFinalAnswer(`{"commentary":"successor done"}`).Response,
		},
	)
	continuedWorkflowID := createCurrentNodeChainedWorkflow(t, f.store, workflow.ContextModeContinueSession)
	continuedTask := f.createTask(t, continuedWorkflowID)
	source := f.startTask(t, continuedTask)
	select {
	case <-sourceResponseStarted:
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("source Current Node did not start")
	}
	sourceNodes := f.waitForCurrentNode(t, continuedTask.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].Reference.Equal(source) && nodes[0].SessionID != nil
	})
	sessionID := *sourceNodes[0].SessionID
	sourceExecution, live := f.authority.SessionExecution(sessionID)
	if !live {
		t.Fatal("source Current Node reached its provider without an Exact Execution Scope")
	}
	_, hasResource := sourceExecution.Scope().Resource()
	if !hasResource {
		t.Fatal("source Exact Execution Scope has no Active Session Runtime")
	}
	transcript, err := f.runtimes.SubscribeSessionTranscript(context.Background(), &transcriptpb.SubscribeRequest{
		SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: sessionID.String()}},
	})
	if err != nil {
		t.Fatalf("subscribe source transcript: %v", err)
	}
	t.Cleanup(func() { _ = transcript.Close() })
	hydrationCtx, cancelHydration := context.WithTimeout(t.Context(), currentNodeRunnerWait)
	_, err = transcript.Next(hydrationCtx)
	cancelHydration()
	if err != nil {
		t.Fatalf("hydrate source transcript: %v", err)
	}

	releaseSource.Do(func() { close(sourceResponseRelease) })
	select {
	case <-successorResponseStarted:
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("continued Session successor did not reach its model turn")
	}
	successorNodes := f.waitForCurrentNode(t, continuedTask.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && !nodes[0].Reference.Equal(source)
	})
	successor := successorNodes[0].Reference
	owned, err := f.workflowExecutionOwned(successor)
	if err != nil || !owned {
		t.Fatalf("successor Current Node Workflow execution authority = %t, %v", owned, err)
	}
	successorExecution, live := f.authority.SessionExecution(sessionID)
	if !live {
		t.Fatal("successor Current Node reached its provider without an Exact Execution Scope")
	}
	if _, hasResource := successorExecution.Scope().Resource(); !hasResource {
		t.Fatal("successor Exact Execution Scope has no Active Session Runtime")
	}

	sourceScriptPath := filepath.Join(f.workspace, "source-script.sh")
	laterScriptPath := filepath.Join(f.workspace, "later-automatic-script.sh")
	laterScriptMarker := filepath.Join(f.workspace, "later-automatic-script.started")
	if err := os.WriteFile(
		sourceScriptPath,
		[]byte("#!/bin/sh\nprintf '%s' '{\"transition\":\"next\",\"commentary\":\"source script done\"}'\n"),
		0o755,
	); err != nil {
		t.Fatalf("write source script: %v", err)
	}
	if err := os.WriteFile(
		laterScriptPath,
		[]byte("#!/bin/sh\n: > "+workflowRunnerShellQuote(laterScriptMarker)+"\nprintf '%s' '{\"commentary\":\"later script done\"}'\n"),
		0o755,
	); err != nil {
		t.Fatalf("write later automatic script: %v", err)
	}
	scriptWorkflowID := createCurrentNodeScriptChainWorkflow(t, f.store, sourceScriptPath, laterScriptPath)
	scriptTask := f.createTask(t, scriptWorkflowID)
	scriptSource := f.startTask(t, scriptTask)
	f.waitForCurrentNode(t, scriptTask.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && !nodes[0].Reference.Equal(scriptSource)
	})

	releaseSuccessor.Do(func() { close(successorResponseRelease) })
	f.waitForCurrentNode(t, continuedTask.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].Scheduling == nil
	})
	f.waitForCurrentNode(t, scriptTask.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].Scheduling == nil
	})
	if _, err := os.Stat(laterScriptMarker); err != nil {
		t.Fatalf("later automatic Script did not create marker: %v", err)
	}
}

func TestCurrentNodeScriptReceivesStructuredInputAndCompletes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a POSIX shell script")
	}
	f := newMemoryCurrentNodeRunnerFixture(t)
	stdinPath := filepath.Join(f.workspace, "script-input.json")
	scriptPath := filepath.Join(f.workspace, "complete.sh")
	script := "#!/bin/sh\ncat > " + workflowRunnerShellQuote(stdinPath) + "\nprintf '%s' '{\"commentary\":\"done\"}'\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	workflowID := createCurrentNodeScriptWorkflow(t, f.store, scriptPath)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)
	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].Scheduling == nil
	})
	stdin, err := os.ReadFile(stdinPath)
	if err != nil {
		t.Fatalf("read script stdin: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(stdin, &decoded); err != nil {
		t.Fatalf("decode script stdin: %v", err)
	}
	kent, ok := decoded["_kent"].(map[string]any)
	if !ok || kent["task_id"] != task.ID.String() {
		t.Fatalf("script _kent identity = %#v", decoded["_kent"])
	}
}

func TestCurrentNodeScriptInvalidCompletionInterruptsTheNode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a POSIX shell script")
	}
	f := newMemoryCurrentNodeRunnerFixture(t)
	scriptPath := filepath.Join(f.workspace, "invalid-completion.sh")
	script := "#!/bin/sh\nprintf '%s' 'not-json'\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	workflowID := createCurrentNodeScriptWorkflow(t, f.store, scriptPath)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)
	nodes := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			nodes[0].Scheduling != nil &&
			nodes[0].Scheduling.Interruption != nil
	})
	if got := nodes[0].Scheduling.Interruption.Reason; got != ReasonScriptCompletionFailed {
		t.Fatalf("script completion interruption reason = %q, want %q", got, ReasonScriptCompletionFailed)
	}
}

func TestCurrentNodeScriptFailureSurfacesStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a POSIX shell script")
	}
	f := newMemoryCurrentNodeRunnerFixture(t)
	scriptPath := filepath.Join(f.workspace, "fail.sh")
	script := "#!/bin/sh\nprintf '%s\\n' 'merge command rejected' >&2\nexit 23\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	workflowID := createCurrentNodeScriptWorkflow(t, f.store, scriptPath)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)
	nodes := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 &&
			nodes[0].Scheduling != nil &&
			nodes[0].Scheduling.Interruption != nil
	})
	got := nodes[0].Scheduling.Interruption.Detail.Fields["error"]
	want := "exit status 23\nscript stderr: merge command rejected"
	if got != want {
		t.Fatalf("script failure detail = %q, want %q", got, want)
	}
}

func createCurrentNodeAgentWorkflow(t *testing.T, store *workflowstore.Store) runtimeids.WorkflowID {
	t.Helper()
	return createCurrentNodeAgentWorkflowWithCompletionMode(t, store, "")
}

func createCurrentNodeAgentWorkflowWithCompletionMode(t *testing.T, store *workflowstore.Store, completionMode string) runtimeids.WorkflowID {
	t.Helper()
	return createCurrentNodeWorkflow(t, store, workflow.NodeKindAgent, "coder", "", completionMode)
}

func createCurrentNodeScriptWorkflow(t *testing.T, store *workflowstore.Store, scriptPath string) runtimeids.WorkflowID {
	t.Helper()
	return createCurrentNodeWorkflow(t, store, workflow.NodeKindScript, "", scriptPath, "")
}

func createCurrentNodeChainedWorkflow(t *testing.T, store *workflowstore.Store, mode workflow.ContextMode) runtimeids.WorkflowID {
	t.Helper()
	return createCurrentNodeTwoStepWorkflow(
		t,
		store,
		"Current Node continuation",
		mode,
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "First."},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "Second."},
	)
}

func TestWorkflowHandoffDeliversBackgroundNoticeToSuccessorQuestion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell command")
	}
	releaseShell := filepath.Join(t.TempDir(), "release-background-shell")
	shellCommand := fmt.Sprintf(
		"while [ ! -e %s ]; do sleep 0.01; done; printf 'background completion payload'",
		workflowRunnerShellQuote(releaseShell),
	)
	shellInput, err := json.Marshal(map[string]any{
		"cmd": shellCommand, "shell": "/bin/sh", "login": false, "yield_time_ms": 1,
	})
	if err != nil {
		t.Fatalf("encode shell tool input: %v", err)
	}
	manager, err := shell.NewManager(
		t.TempDir(),
		shell.WithMinimumExecToBgTime(15*time.Millisecond),
		shell.WithCloseTimeouts(20*time.Millisecond, 200*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("new background shell manager: %v", err)
	}
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Errorf("close background shell manager: %v", err)
		}
	})

	questionCallID := runtimeids.ToolCallID("successor-question")
	compactionClient := &gatedWorkflowCompactionClient{
		compactingScriptedClient: NewCompactingScriptedClient(
			llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true, SupportsResponsesCompact: true},
			[]llm.CompactionResponse{workflowPostCompletionCompactionResponse("prepared Workflow summary")},
			ScriptedToolBatch("start background shell", llm.ToolCall{
				ID: "start-background-shell", Name: string(toolspec.ToolExecCommand), Input: shellInput,
			}),
			ScriptedToolBatch("complete source Node", llm.ToolCall{
				ID: "complete-source", Name: string(toolspec.ToolCompleteNode),
				Input: json.RawMessage(`{"transition":"next","commentary":"source complete"}`),
			}),
			ScriptedToolBatch("ask successor Question", llm.ToolCall{
				ID: questionCallID, Name: string(toolspec.ToolAskQuestion),
				Input: json.RawMessage(`{"question":"Should the successor continue?"}`),
			}),
			ScriptedToolBatch("complete successor Node", llm.ToolCall{
				ID: "complete-successor", Name: string(toolspec.ToolCompleteNode),
				Input: json.RawMessage(`{"transition":"done","commentary":"successor complete"}`),
			}),
		),
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	t.Cleanup(compactionClient.releaseCompaction)
	f := newCurrentNodeRunnerFixtureWithBackground(t, compactionClient, manager)
	f.cfg.Settings.CompactionMode = config.CompactionModeNative
	f.changeConfig(t, f.cfg)
	configureCompactionThinking(t, f)

	workflowID := createCurrentNodeLinearWorkflow(t, f.store, "Background notice handoff",
		[]currentNodeWorkflowStep{
			{kind: workflow.NodeKindAgent, role: "coder", prompt: "Start a shell and complete this Node.", completionMode: string(config.WorkflowCompletionModeTool)},
			{kind: workflow.NodeKindAgent, role: "coder", prompt: "Ask a Question and continue.", completionMode: string(config.WorkflowCompletionModeTool)},
		},
		[]currentNodeLinearTransition{{id: "next", mode: workflow.ContextModeCompactAndContinueSession}},
	)
	task := f.createTask(t, workflowID)
	source := f.startTask(t, task)
	sourceNodes := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].Reference.Equal(source) && nodes[0].SessionID != nil
	})
	sessionID := *sourceNodes[0].SessionID

	select {
	case <-compactionClient.entered:
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("source completion did not reach Workflow post-completion compaction")
	}
	if manager.Count() != 1 {
		t.Fatalf("background shell count during compaction = %d, want one running shell", manager.Count())
	}
	if err := os.WriteFile(releaseShell, []byte("release"), 0o600); err != nil {
		t.Fatalf("release background shell: %v", err)
	}

	select {
	case <-f.backgroundNotice:
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("background notice did not commit while Workflow compaction was gated")
	}
	if err := f.authority.WithCurrentRuntime(t.Context(), sessionID, func(ctx context.Context, engine *agentruntime.Engine) error {
		_, err := engine.ApplyGoal(ctx, agentruntime.CurrentGoalSet{
			Objective: "preserve notice order through compaction",
			Actor:     session.GoalActorUser,
		}, agentruntime.GoalPreserveRuntime)
		return err
	}); err != nil {
		t.Fatalf("set Goal after background completion during compaction: %v", err)
	}
	compactionClient.releaseCompaction()

	successorNodes := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && !nodes[0].Reference.Equal(source) && nodes[0].SessionID != nil
	})
	successor := successorNodes[0].Reference
	if *successorNodes[0].SessionID != sessionID {
		t.Fatalf("successor Session = %s, want source Session %s", *successorNodes[0].SessionID, sessionID)
	}
	f.waitForModelRequests(t, 3)

	var backgroundNoticeRows int
	if err := f.authority.WithCurrentRuntime(t.Context(), sessionID, func(_ context.Context, engine *agentruntime.Engine) error {
		page, err := engine.TranscriptNewestSegmentPage()
		if err != nil {
			return err
		}
		for {
			for _, entry := range page.Snapshot.Entries {
				if entry.MessageType == llm.MessageTypeBackgroundNotice {
					backgroundNoticeRows++
				}
			}
			if !page.HasMoreAbove {
				return nil
			}
			page, err = engine.TranscriptSegmentPage(page.OlderCursor)
			if err != nil {
				return err
			}
		}
	}); err != nil {
		t.Fatalf("read transcript after compacted Workflow handoff: %v", err)
	}
	if backgroundNoticeRows != 1 {
		t.Fatalf("background completion rows after compaction = %d, want one chronological notice", backgroundNoticeRows)
	}

	transcript, err := f.runtimes.SubscribeSessionTranscript(t.Context(), &transcriptpb.SubscribeRequest{
		SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: sessionID.String()}},
	})
	if err != nil {
		t.Fatalf("subscribe successor Session transcript: %v", err)
	}
	t.Cleanup(func() { _ = transcript.Close() })
	hydrationCtx, cancelHydration := context.WithTimeout(t.Context(), currentNodeRunnerWait)
	hydrationMessage, err := transcript.Next(hydrationCtx)
	cancelHydration()
	if err != nil || hydrationMessage.Event.GetHydration() == nil {
		t.Fatalf("hydrate successor Session transcript: event=%+v error=%v", hydrationMessage, err)
	}

	var pendingPrompt *transcriptpb.Prompt
	for _, prompt := range hydrationMessage.Event.GetHydration().PendingPrompts {
		if prompt.GetQuestion() != nil && prompt.GetQuestion().GetToolCallId() == string(questionCallID) {
			pendingPrompt = prompt
			break
		}
	}
	questionCtx, cancelQuestion := context.WithTimeout(t.Context(), currentNodeRunnerWait)
	defer cancelQuestion()
	for pendingPrompt == nil {
		message, err := transcript.Next(questionCtx)
		if err != nil {
			t.Fatalf("successor's first Question was not published: %v", err)
		}
		prompt := message.Event.GetPrompt()
		if prompt != nil && prompt.Status == transcriptpb.PromptStatus_PROMPT_STATUS_PENDING &&
			prompt.GetQuestion() != nil && prompt.GetQuestion().GetToolCallId() == string(questionCallID) {
			pendingPrompt = prompt
		}
	}
	pendingStepID, err := runtimeids.ParseStepID(pendingPrompt.GetQuestion().GetStepId())
	if err != nil {
		t.Fatalf("parse pending Question Step ID: %v", err)
	}

	var pendingScopeID runtimeids.ExecutionScopeID
	taskExecutions, err := f.authority.CurrentWorkflowTaskExecutionSnapshots()
	if err != nil {
		t.Fatalf("read successor execution prompt state: %v", err)
	}
	foundPendingQuestion := false
	for _, taskExecution := range taskExecutions[task.ID] {
		if !taskExecution.Ref.CurrentNode.Equal(successor) || taskExecution.Agent == nil {
			continue
		}
		pending, ok := taskExecution.PendingPrompts[questionCallID]
		if !ok || pending.Kind != sessionruntime.PendingPromptKindQuestion || pending.StepID != pendingPrompt.GetQuestion().GetStepId() {
			continue
		}
		if len(taskExecution.PendingPrompts) != 1 {
			t.Fatalf("successor pending prompts = %+v, want the first Question only", taskExecution.PendingPrompts)
		}
		pendingScopeID = taskExecution.Agent.ScopeID
		foundPendingQuestion = true
		break
	}
	if !foundPendingQuestion {
		t.Fatalf("published Question %q does not belong to the successor's Exact Execution Scope", questionCallID)
	}
	execution, live := f.authority.SessionExecution(sessionID)
	if !live || execution.Scope().ID() != pendingScopeID {
		t.Fatalf("pending Question scope %s is not the live successor execution", pendingScopeID)
	}
	workflowRef, workflowScoped := execution.Scope().Workflow()
	if !workflowScoped || !workflowRef.CurrentNode.Equal(successor) {
		t.Fatalf("pending Question belongs to Workflow execution %+v, want successor %+v", workflowRef, successor)
	}

	requests := compactionClient.Requests()
	if len(requests) != 3 {
		t.Fatalf("provider request count before answering = %d, want source shell, source completion, and successor's first Question", len(requests))
	}
	successorRequest := requests[2]
	backgroundNotices := 0
	hasCompactionSummary := false
	for _, item := range successorRequest.Items {
		if item.Type == llm.ResponseItemTypeMessage && item.MessageType != nil &&
			*item.MessageType == llm.MessageTypeBackgroundNotice {
			backgroundNotices++
		}
		hasCompactionSummary = hasCompactionSummary ||
			item.Type == llm.ResponseItemTypeCompaction ||
			(item.Type == llm.ResponseItemTypeMessage &&
				item.MessageType != nil &&
				*item.MessageType == llm.MessageTypeCompactionSummary)
	}
	if backgroundNotices != 1 || !hasCompactionSummary {
		t.Fatalf(
			"successor's first request has background notices=%d, prepared compaction summary=%t",
			backgroundNotices,
			hasCompactionSummary,
		)
	}
	if got := len(compactionClient.CompactionCalls()); got != 1 {
		t.Fatalf("Workflow compaction calls = %d, want the one prepared summary reused by the successor", got)
	}
	answer := "accepted successor answer"
	results, err := f.authority.ResolvePromptBatch(t.Context(), sessionID, pendingStepID, []sessionruntime.PromptAnswerCommand{{
		ToolCallID: questionCallID,
		Payload:    askquestion.AskQuestionAnswer{Freeform: textutil.Value(answer)},
	}})
	if err != nil || len(results) != 1 || results[0].Outcome != sessionruntime.PromptAnswerOutcomeResolved {
		t.Fatalf("resolve successor Question = (%+v, %v)", results, err)
	}
	f.waitForTaskQuiescence(t, task.ID)

	requests = compactionClient.Requests()
	if len(requests) != 4 {
		t.Fatalf("provider request count after answering = %d, want one successor follow-up request", len(requests))
	}
	var dispatchedQuestionResult json.RawMessage
	dispatchedQuestionResultPresent := false
	for _, item := range requests[3].Items {
		if item.Type == llm.ResponseItemTypeFunctionCallOutput &&
			item.CallID != nil &&
			*item.CallID == string(questionCallID) {
			if dispatchedQuestionResultPresent {
				t.Fatalf("successor follow-up contains duplicate results for Question %s", questionCallID)
			}
			dispatchedQuestionResult = append(json.RawMessage(nil), item.Output...)
			dispatchedQuestionResultPresent = true
		}
	}
	if !dispatchedQuestionResultPresent {
		t.Fatalf("successor's follow-up request did not include the typed result for Question %s", questionCallID)
	}

	persistedSession, err := session.OpenByID(
		f.cfg.PersistenceRoot,
		sessionID.String(),
		session.WithPersistedSessionResolver(f.metadata),
	)
	if err != nil {
		t.Fatalf("open persisted successor Session: %v", err)
	}
	persistedLog, err := persistedSession.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize successor Session event log: %v", err)
	}
	recentRecords, err := persistedLog.ReadRecentRecords(64)
	if err != nil {
		t.Fatalf("read recent successor Session records: %v", err)
	}
	var committedQuestionResult json.RawMessage
	committedQuestionResultPresent := false
	var committedAnswer *string
	var backgroundNoticeSequence int64
	var goalNoticeSequence int64
	for _, record := range recentRecords.Records {
		payload, err := record.Payload()
		if err != nil {
			t.Fatalf("decode recent Session record: %v", err)
		}
		if message, ok := payload.(session.MessageRecord); ok && message.MessageType != nil {
			switch *message.MessageType {
			case session.MessageTypeBackgroundNotice:
				backgroundNoticeSequence = record.Seq()
			case session.MessageTypeGoal:
				goalNoticeSequence = record.Seq()
			}
		}
		if completion, ok := payload.(session.ToolCompletionRecord); ok &&
			completion.CallID == string(questionCallID) {
			if committedQuestionResultPresent {
				t.Fatalf("Session contains duplicate completions for Question %s", questionCallID)
			}
			committedQuestionResult = append(json.RawMessage(nil), completion.Output...)
			committedQuestionResultPresent = true
			if completion.QuestionAnswer != nil {
				committedAnswer = completion.QuestionAnswer.Freeform
			}
		}
	}
	if !committedQuestionResultPresent || !bytes.Equal(dispatchedQuestionResult, committedQuestionResult) {
		t.Fatalf(
			"successor dispatched result for Question %s differs from committed result: dispatched=%s committed=%s",
			questionCallID,
			dispatchedQuestionResult,
			committedQuestionResult,
		)
	}
	if committedAnswer == nil || *committedAnswer != answer {
		t.Fatalf("committed result for Question %s = %v, want exact typed answer", questionCallID, committedAnswer)
	}
	if backgroundNoticeSequence == 0 || goalNoticeSequence == 0 || backgroundNoticeSequence >= goalNoticeSequence {
		t.Fatalf(
			"Session notice sequence = background %d, Goal %d; want the earlier shell completion before the later Goal notice",
			backgroundNoticeSequence,
			goalNoticeSequence,
		)
	}
}

type gatedWorkflowCompactionClient struct {
	*compactingScriptedClient
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *gatedWorkflowCompactionClient) Compact(
	ctx context.Context,
	request llm.CompactionRequest,
) (llm.CompactionResponse, error) {
	select {
	case c.entered <- struct{}{}:
	default:
	}
	select {
	case <-c.release:
	case <-ctx.Done():
		return llm.CompactionResponse{}, context.Cause(ctx)
	}
	return c.compactingScriptedClient.Compact(ctx, request)
}

func (c *gatedWorkflowCompactionClient) releaseCompaction() {
	c.once.Do(func() { close(c.release) })
}

func createCurrentNodeApprovalLoopWorkflow(
	t *testing.T,
	store *workflowstore.Store,
	retainReviewTarget bool,
) runtimeids.WorkflowID {
	t.Helper()
	ctx := context.Background()
	created, err := store.CreateWorkflow(ctx, workflowstore.CreateWorkflowRequest{Name: "Approval previous-target loop"})
	if err != nil {
		t.Fatalf("create workflow: %v", err)
	}
	implementationID := workflow.NodeID(runtimeids.NewGraphEntityID())
	reviewID := workflow.NodeID(runtimeids.NewGraphEntityID())
	startGroup := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	reviewGroup := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	doneGroup := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	reworkGroup := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	workflowfixture.SaveStoreGraph(t, ctx, store, created.ID, func(definition workflow.Definition, request *workflowstore.WorkflowGraphSaveRequest) {
		startID := workflow.NodeIDOf(nodeByKindRunnerTest(t, definition, workflow.NodeKindStart))
		doneID := workflow.NodeIDOf(nodeByKindRunnerTest(t, definition, workflow.NodeKindTerminal))
		reviewRole := "coder"
		if retainReviewTarget {
			reviewRole = "reviewer"
		}
		request.Nodes = append(request.Nodes,
			workflowstore.NodeRecord{
				ID: implementationID, WorkflowID: created.ID, Key: "implementation",
				Kind: workflow.NodeKindAgent, DisplayName: "Implementation", SubagentRole: "coder",
			},
			workflowstore.NodeRecord{
				ID: reviewID, WorkflowID: created.ID, Key: "review",
				Kind: workflow.NodeKindAgent, DisplayName: "Review", SubagentRole: reviewRole,
			},
		)
		request.TransitionGroups = append(request.TransitionGroups,
			workflow.TransitionGroup{ID: startGroup, WorkflowID: created.ID, SourceNodeID: startID, TransitionID: "start", DisplayName: "Start"},
			workflow.TransitionGroup{ID: reviewGroup, WorkflowID: created.ID, SourceNodeID: implementationID, TransitionID: "review", DisplayName: "Review"},
			workflow.TransitionGroup{ID: doneGroup, WorkflowID: created.ID, SourceNodeID: implementationID, TransitionID: "done", DisplayName: "Done"},
			workflow.TransitionGroup{ID: reworkGroup, WorkflowID: created.ID, SourceNodeID: reviewID, TransitionID: "rework", DisplayName: "Rework"},
		)
		reviewMode := workflow.ContextModeContinueSession
		reviewSource := workflow.ContextSource{Kind: workflow.ContextSourceImmediateSource}
		if retainReviewTarget {
			reviewSource = workflow.ContextSource{Kind: workflow.ContextSourcePreviousTargetOrNew}
		}
		request.Edges = append(request.Edges,
			workflow.Edge{
				ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: created.ID,
				TransitionGroupID: startGroup, Key: "start", TargetNodeID: implementationID,
				ContextMode: workflow.ContextModeNewSession, PromptTemplate: "Implement the task.", AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured,
			},
			workflow.Edge{
				ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: created.ID,
				TransitionGroupID: reviewGroup, Key: "review", TargetNodeID: reviewID,
				ContextMode: reviewMode, ContextSource: reviewSource, PromptTemplate: "Review the implementation.", AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured,
			},
			workflow.Edge{
				ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: created.ID,
				TransitionGroupID: doneGroup, Key: "done", TargetNodeID: doneID,
				ContextMode: workflow.ContextModeNewSession, AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured,
			},
			workflow.Edge{
				ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: created.ID,
				TransitionGroupID: reworkGroup, Key: "rework", TargetNodeID: implementationID,
				RequiresApproval: true,
				ContextMode:      workflow.ContextModeContinueSession,
				ContextSource:    workflow.ContextSource{Kind: workflow.ContextSourcePreviousTarget},
				PromptTemplate:   "Address the review findings.", AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured,
			},
		)
	})
	return created.ID
}

func createCurrentNodeFanoutContinuationWorkflow(
	t *testing.T,
	store *workflowstore.Store,
	requiresApproval bool,
) (runtimeids.WorkflowID, map[workflow.TransitionBranchKey]workflow.NodeID) {
	return createCurrentNodeFanoutWorkflow(
		t,
		store,
		requiresApproval,
		workflow.ContextModeContinueSession,
	)
}

func createCurrentNodeFanoutWorkflow(
	t *testing.T,
	store *workflowstore.Store,
	requiresApproval bool,
	contextMode workflow.ContextMode,
) (runtimeids.WorkflowID, map[workflow.TransitionBranchKey]workflow.NodeID) {
	return createCurrentNodeFanoutWorkflowWithStart(
		t,
		store,
		requiresApproval,
		contextMode,
		false,
	)
}

func createCurrentNodeDirectStartFanoutWorkflow(
	t *testing.T,
	store *workflowstore.Store,
) (runtimeids.WorkflowID, map[workflow.TransitionBranchKey]workflow.NodeID) {
	return createCurrentNodeFanoutWorkflowWithStart(
		t,
		store,
		false,
		workflow.ContextModeNewSession,
		true,
	)
}

func createCurrentNodeFanoutWorkflowWithStart(
	t *testing.T,
	store *workflowstore.Store,
	requiresApproval bool,
	contextMode workflow.ContextMode,
	directStart bool,
) (runtimeids.WorkflowID, map[workflow.TransitionBranchKey]workflow.NodeID) {
	t.Helper()
	ctx := context.Background()
	created, err := store.CreateWorkflow(ctx, workflowstore.CreateWorkflowRequest{Name: "Current Node fan-out continuation"})
	if err != nil {
		t.Fatalf("create workflow: %v", err)
	}
	var sourceID workflow.NodeID
	if !directStart {
		sourceID = workflow.NodeID(runtimeids.NewGraphEntityID())
	}
	branchNodeIDs := map[workflow.TransitionBranchKey]workflow.NodeID{
		"branch_a": workflow.NodeID(runtimeids.NewGraphEntityID()),
		"branch_b": workflow.NodeID(runtimeids.NewGraphEntityID()),
	}
	joinID := workflow.NodeID(runtimeids.NewGraphEntityID())
	startGroup := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	splitGroup := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	branchAGroup := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	branchBGroup := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	doneGroup := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	workflowfixture.SaveStoreGraph(t, ctx, store, created.ID, func(definition workflow.Definition, request *workflowstore.WorkflowGraphSaveRequest) {
		startID := workflow.NodeIDOf(nodeByKindRunnerTest(t, definition, workflow.NodeKindStart))
		doneID := workflow.NodeIDOf(nodeByKindRunnerTest(t, definition, workflow.NodeKindTerminal))
		if !directStart {
			request.Nodes = append(request.Nodes,
				workflowstore.NodeRecord{ID: sourceID, WorkflowID: created.ID, Key: "source", Kind: workflow.NodeKindAgent, DisplayName: "Source", SubagentRole: "coder"},
			)
		}
		request.Nodes = append(request.Nodes,
			workflowstore.NodeRecord{ID: branchNodeIDs["branch_a"], WorkflowID: created.ID, Key: "branch_a", Kind: workflow.NodeKindAgent, DisplayName: "Branch A", SubagentRole: "coder"},
			workflowstore.NodeRecord{ID: branchNodeIDs["branch_b"], WorkflowID: created.ID, Key: "branch_b", Kind: workflow.NodeKindAgent, DisplayName: "Branch B", SubagentRole: "coder"},
			workflowstore.NodeRecord{ID: joinID, WorkflowID: created.ID, Key: "join", Kind: workflow.NodeKindJoin, DisplayName: "Join"},
		)
		request.TransitionGroups = append(request.TransitionGroups,
			workflow.TransitionGroup{ID: startGroup, WorkflowID: created.ID, SourceNodeID: startID, TransitionID: "start", DisplayName: "Start"},
		)
		if !directStart {
			request.TransitionGroups = append(request.TransitionGroups,
				workflow.TransitionGroup{ID: splitGroup, WorkflowID: created.ID, SourceNodeID: sourceID, TransitionID: "split", DisplayName: "Split"},
			)
		} else {
			splitGroup = startGroup
		}
		request.TransitionGroups = append(request.TransitionGroups,
			workflow.TransitionGroup{ID: branchAGroup, WorkflowID: created.ID, SourceNodeID: branchNodeIDs["branch_a"], TransitionID: "join_a", DisplayName: "Join"},
			workflow.TransitionGroup{ID: branchBGroup, WorkflowID: created.ID, SourceNodeID: branchNodeIDs["branch_b"], TransitionID: "join_b", DisplayName: "Join"},
			workflow.TransitionGroup{ID: doneGroup, WorkflowID: created.ID, SourceNodeID: joinID, TransitionID: "done", DisplayName: "Done"},
		)
		if !directStart {
			request.Edges = append(request.Edges,
				workflow.Edge{ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: created.ID, TransitionGroupID: startGroup, Key: "start", TargetNodeID: sourceID, AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured, ContextMode: workflow.ContextModeNewSession, PromptTemplate: "Source."},
			)
		}
		request.Edges = append(request.Edges,
			workflow.Edge{ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: created.ID, TransitionGroupID: splitGroup, Key: "branch_a", TargetNodeID: branchNodeIDs["branch_a"], AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured, ContextMode: contextMode, RequiresApproval: requiresApproval, PromptTemplate: "Branch A."},
			workflow.Edge{ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: created.ID, TransitionGroupID: splitGroup, Key: "branch_b", TargetNodeID: branchNodeIDs["branch_b"], AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured, ContextMode: contextMode, RequiresApproval: requiresApproval, PromptTemplate: "Branch B."},
			workflow.Edge{ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: created.ID, TransitionGroupID: branchAGroup, Key: "join_a", TargetNodeID: joinID, AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured, ContextMode: workflow.ContextModeNewSession},
			workflow.Edge{ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: created.ID, TransitionGroupID: branchBGroup, Key: "join_b", TargetNodeID: joinID, AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured, ContextMode: workflow.ContextModeNewSession},
			workflow.Edge{ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: created.ID, TransitionGroupID: doneGroup, Key: "done", TargetNodeID: doneID, AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured, ContextMode: workflow.ContextModeNewSession},
		)
	})
	return created.ID, branchNodeIDs
}

func createCurrentNodeScriptChainWorkflow(t *testing.T, store *workflowstore.Store, sourcePath, successorPath string) runtimeids.WorkflowID {
	t.Helper()
	return createCurrentNodeTwoStepWorkflow(
		t,
		store,
		"Current Node automatic script chain",
		workflow.ContextModeNewSession,
		currentNodeWorkflowStep{kind: workflow.NodeKindScript, scriptPath: sourcePath},
		currentNodeWorkflowStep{kind: workflow.NodeKindScript, scriptPath: successorPath},
	)
}

type currentNodeWorkflowStep struct {
	kind           workflow.NodeKind
	role           string
	scriptPath     string
	prompt         string
	completionMode string
}

type currentNodeLinearTransition struct {
	id               string
	mode             workflow.ContextMode
	requiresApproval bool
	contextSource    workflow.ContextSource
}

func createCurrentNodeTwoStepWorkflow(
	t *testing.T,
	store *workflowstore.Store,
	name string,
	mode workflow.ContextMode,
	first currentNodeWorkflowStep,
	second currentNodeWorkflowStep,
) runtimeids.WorkflowID {
	return createCurrentNodeTwoStepWorkflowWithTransition(
		t,
		store,
		name,
		first,
		second,
		currentNodeLinearTransition{id: "next", mode: mode},
	)
}

func createCurrentNodeTwoStepWorkflowWithTransition(
	t *testing.T,
	store *workflowstore.Store,
	name string,
	first, second currentNodeWorkflowStep,
	transition currentNodeLinearTransition,
) runtimeids.WorkflowID {
	return createCurrentNodeLinearWorkflow(
		t,
		store,
		name,
		[]currentNodeWorkflowStep{first, second},
		[]currentNodeLinearTransition{transition},
	)
}

func createCurrentNodeThreeStepWorkflow(
	t *testing.T,
	store *workflowstore.Store,
	name string,
	first, second, third currentNodeWorkflowStep,
) runtimeids.WorkflowID {
	return createCurrentNodeThreeStepWorkflowWithTransition(
		t,
		store,
		name,
		first,
		second,
		third,
		currentNodeLinearTransition{
			id:               "next_2",
			mode:             workflow.ContextModeCompactAndContinueSession,
			requiresApproval: true,
			contextSource:    workflow.ContextSource{Kind: workflow.ContextSourceImmediateSource},
		},
	)
}

func createCurrentNodeThreeStepWorkflowWithTransition(
	t *testing.T,
	store *workflowstore.Store,
	name string,
	first, second, third currentNodeWorkflowStep,
	finalTransition currentNodeLinearTransition,
) runtimeids.WorkflowID {
	return createCurrentNodeLinearWorkflow(
		t,
		store,
		name,
		[]currentNodeWorkflowStep{first, second, third},
		[]currentNodeLinearTransition{
			{id: "next_1", mode: workflow.ContextModeNewSession},
			finalTransition,
		},
	)
}

func createCurrentNodeLinearWorkflow(
	t *testing.T,
	store *workflowstore.Store,
	name string,
	steps []currentNodeWorkflowStep,
	transitions []currentNodeLinearTransition,
) runtimeids.WorkflowID {
	t.Helper()
	if len(steps) < 2 || len(transitions) != len(steps)-1 {
		t.Fatalf("linear workflow needs at least two steps and one transition per edge: steps=%d transitions=%d", len(steps), len(transitions))
	}
	ctx := context.Background()
	created, err := store.CreateWorkflow(ctx, workflowstore.CreateWorkflowRequest{Name: name})
	if err != nil {
		t.Fatalf("create workflow: %v", err)
	}
	nodeIDs := make([]workflow.NodeID, len(steps))
	for index := range steps {
		nodeIDs[index] = workflow.NodeID(runtimeids.NewGraphEntityID())
	}
	groupIDs := make([]workflow.TransitionGroupID, len(steps)+1)
	groupIDs[0] = workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	for index := range transitions {
		groupIDs[index+1] = workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	}
	groupIDs[len(steps)] = workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	workflowfixture.SaveStoreGraph(t, ctx, store, created.ID, func(definition workflow.Definition, request *workflowstore.WorkflowGraphSaveRequest) {
		startID := workflow.NodeIDOf(nodeByKindRunnerTest(t, definition, workflow.NodeKindStart))
		doneID := workflow.NodeIDOf(nodeByKindRunnerTest(t, definition, workflow.NodeKindTerminal))
		for index, step := range steps {
			request.Nodes = append(request.Nodes, workflowstore.NodeRecord{
				ID: nodeIDs[index], WorkflowID: created.ID,
				Key:  workflow.ModelKey(fmt.Sprintf("step_%d", index+1)),
				Kind: step.kind, DisplayName: fmt.Sprintf("Step %d", index+1),
				SubagentRole: step.role, ScriptPath: step.scriptPath,
				CompletionMode: step.completionMode,
			})
		}
		for index, groupID := range groupIDs {
			sourceID := startID
			transitionID := "start"
			displayName := "Start"
			if index > 0 && index <= len(transitions) {
				sourceID = nodeIDs[index-1]
				transitionID = transitions[index-1].id
				displayName = transitionID
			} else if index == len(groupIDs)-1 {
				sourceID = nodeIDs[len(nodeIDs)-1]
				transitionID = "done"
				displayName = "Done"
			}
			request.TransitionGroups = append(request.TransitionGroups, workflow.TransitionGroup{
				ID: groupID, WorkflowID: created.ID, SourceNodeID: sourceID,
				TransitionID: workflow.TransitionID(transitionID), DisplayName: displayName,
			})
		}
		request.Edges = append(request.Edges, workflow.Edge{
			ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: created.ID,
			TransitionGroupID: groupIDs[0], Key: "start", TargetNodeID: nodeIDs[0],
			ContextMode: workflow.ContextModeNewSession, PromptTemplate: steps[0].prompt, AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured,
		})
		for index, transition := range transitions {
			request.Edges = append(request.Edges, workflow.Edge{
				ID:         workflow.EdgeID(runtimeids.NewGraphEntityID()),
				WorkflowID: created.ID, TransitionGroupID: groupIDs[index+1],
				Key: workflow.ModelKey(transition.id), TargetNodeID: nodeIDs[index+1],
				ContextMode: transition.mode, RequiresApproval: transition.requiresApproval,
				ContextSource: transition.contextSource, PromptTemplate: steps[index+1].prompt, AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured,
			})
		}
		request.Edges = append(request.Edges, workflow.Edge{
			ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: created.ID,
			TransitionGroupID: groupIDs[len(groupIDs)-1], Key: "done",
			TargetNodeID: doneID, ContextMode: workflow.ContextModeNewSession, AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured,
		})
	})
	return created.ID
}

func createCurrentNodeWorkflow(t *testing.T, store *workflowstore.Store, kind workflow.NodeKind, role, scriptPath, completionMode string) runtimeids.WorkflowID {
	t.Helper()
	ctx := context.Background()
	created, err := store.CreateWorkflow(ctx, workflowstore.CreateWorkflowRequest{Name: "Current Node runner"})
	if err != nil {
		t.Fatalf("create workflow: %v", err)
	}
	nodeID := workflow.NodeID(runtimeids.NewGraphEntityID())
	startGroup := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	doneGroup := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	workflowfixture.SaveStoreGraph(t, ctx, store, created.ID, func(definition workflow.Definition, request *workflowstore.WorkflowGraphSaveRequest) {
		startID := workflow.NodeIDOf(nodeByKindRunnerTest(t, definition, workflow.NodeKindStart))
		doneID := workflow.NodeIDOf(nodeByKindRunnerTest(t, definition, workflow.NodeKindTerminal))
		request.Nodes = append(request.Nodes, workflowstore.NodeRecord{
			ID: nodeID, WorkflowID: created.ID, Key: "execute", Kind: kind, DisplayName: "Execute",
			SubagentRole: role, ScriptPath: scriptPath, CompletionMode: completionMode,
		})
		request.TransitionGroups = append(request.TransitionGroups,
			workflow.TransitionGroup{ID: startGroup, WorkflowID: created.ID, SourceNodeID: startID, TransitionID: "start", DisplayName: "Start"},
			workflow.TransitionGroup{ID: doneGroup, WorkflowID: created.ID, SourceNodeID: nodeID, TransitionID: "done", DisplayName: "Done"},
		)
		request.Edges = append(request.Edges,
			workflow.Edge{ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: created.ID, TransitionGroupID: startGroup, Key: "start", TargetNodeID: nodeID, AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured, ContextMode: workflow.ContextModeNewSession, PromptTemplate: func() string {
				if kind == workflow.NodeKindAgent {
					return "Do the work."
				}
				return ""
			}()},
			workflow.Edge{ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: created.ID, TransitionGroupID: doneGroup, Key: "done", TargetNodeID: doneID, AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured, ContextMode: workflow.ContextModeNewSession},
		)
	})
	return created.ID
}

func workflowRunnerShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
