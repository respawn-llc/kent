package sessionservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"core/internal/testharness/scriptedllm"
	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/authservice"
	"core/server/llm"
	"core/server/metadata"
	"core/server/runtimewire"
	sessionruntime "core/server/sessionruntime"
	"core/server/sessionstore"
	"core/server/tools"
	shelltool "core/server/tools/shell"
	"core/shared/config"
	"core/shared/protoapi"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/worktreecontract"

	"github.com/google/uuid"
)

type retargetProcessSource []shelltool.Snapshot

func TestSessionWorkspaceRetargeterRejectsInvalidDestinationBeforeScheduling(t *testing.T) {
	for _, scheduled := range []bool{false, true} {
		t.Run(fmt.Sprint(scheduled), func(t *testing.T) {
			f := newRealSessionRetargetFixture(t, false)
			identity, err := f.metadata.SessionIdentity(t.Context(), f.childID)
			if err != nil || identity.ShortID == nil {
				t.Fatalf("numbered fixture: %v", err)
			}
			client := &selfRetargetRuntimeClient{}
			engine := f.openRuntimeWithClient(t, client)
			workflowID := uuid.New()
			linkID, taskID := uuid.NewString(), uuid.NewString()
			for _, seed := range []struct {
				query string
				args  []any
			}{
				{`INSERT INTO workflows (id, name, description, version, created_at_unix_ms, updated_at_unix_ms) VALUES (?, 'Move', '', 1, 1, 1)`, []any{workflowID[:]}},
				{`INSERT INTO project_workflow_links (id, project_id, workflow_id, created_at_unix_ms, updated_at_unix_ms) VALUES (?, ?, ?, 1, 1)`, []any{linkID, f.sourceBinding.ProjectID, workflowID[:]}},
				{`INSERT INTO tasks (id, project_workflow_link_id, workflow_revision_seen, task_seq, short_id, title, body, created_at_unix_ms, updated_at_unix_ms, metadata_json) VALUES (?, ?, 1, 1, 'MOV-1', 'Move', '', 1, 1, '{}')`, []any{taskID, linkID}},
				{`UPDATE sessions SET task_id = ? WHERE id = ?`, []any{taskID, f.childID.String()}},
			} {
				if _, err := f.metadata.DB().ExecContext(t.Context(), seed.query, seed.args...); err != nil {
					t.Fatal(err)
				}
			}
			retargeter := f.retargeter(f.metadata, retargetProcessSource{})
			req := metadata.SessionWorkspaceRetargetRequest{
				SessionID: f.childID.String(), WorkspaceRoot: f.targetWorkspaceRoot, ProjectID: &f.targetProject.ProjectID,
			}
			client.run = func() error {
				var err error
				if scheduled {
					active := engine.ActiveRun()
					_, err = retargeter.scheduleWorkspaceRetarget(t, t.Context(), req, &sessionlaunchpb.RuntimeStepOrigin{StepId: active.StepID}, worktreecontract.NewOperationID())
				} else {
					_, err = retargeter.retargetWorkspace(t, t.Context(), req)
				}
				var failure *serverapi.SessionRetargetError
				if !errors.As(err, &failure) || failure.Reason != serverapi.SessionRetargetWorkflowOwned ||
					failure.ShortID == nil || *failure.ShortID != *identity.ShortID {
					t.Errorf("invalid destination acknowledged: %v", err)
				}
				return nil
			}
			if _, err := engine.SubmitUserMessage(t.Context(), "move"); err != nil {
				t.Fatal(err)
			}
			if projectID, err := f.metadata.ResolveSessionProjectID(t.Context(), f.childID.String()); err != nil || projectID != f.sourceBinding.ProjectID {
				t.Fatalf("Workflow Session ownership changed: %q, %v", projectID, err)
			}
		})
	}
}

func (s retargetProcessSource) List() []shelltool.Snapshot {
	return append([]shelltool.Snapshot(nil), s...)
}

type retargetIdentityPublisher map[string]int

func (p retargetIdentityPublisher) PublishSessionIdentity(sessionID string) error {
	p[sessionID]++
	return nil
}

type retargetIdentityPublisherFunc func(string) error

func (f retargetIdentityPublisherFunc) PublishSessionIdentity(sessionID string) error {
	return f(sessionID)
}

type blockingSessionMetadataObserver struct {
	store   *metadata.Store
	mu      sync.Mutex
	block   bool
	started chan struct{}
	release chan struct{}
}

func newBlockingSessionMetadataObserver(store *metadata.Store) *blockingSessionMetadataObserver {
	return &blockingSessionMetadataObserver{
		store:   store,
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (o *blockingSessionMetadataObserver) Arm() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.block = true
}

func (o *blockingSessionMetadataObserver) ObservePersistedStore(ctx context.Context, snapshot session.PersistedStoreSnapshot) (session.CommitReceipt, error) {
	o.mu.Lock()
	block := o.block
	o.block = false
	o.mu.Unlock()
	if block {
		close(o.started)
		select {
		case <-o.release:
		case <-ctx.Done():
			return session.CommitReceipt{}, session.DefinitelyUncommittedMutation(ctx.Err())
		}
	}
	if err := o.store.ImportSessionSnapshot(ctx, snapshot); err != nil {
		return session.CommitReceipt{}, err
	}
	return session.CommitReceipt{Committed: true}, nil
}

func (o *blockingSessionMetadataObserver) ObserveEventLogReconciliation(context.Context, session.PersistedEventLogReconciliation) error {
	return nil
}

type realSessionRetargetFixture struct {
	metadata            *metadata.Store
	sourceBinding       metadata.Binding
	targetProject       metadata.Binding
	parent              *session.Store
	child               *session.Store
	childID             runtimeids.SessionID
	managedBase         string
	targetWorkspaceRoot string
	authority           *sessionruntime.Authority
	publisher           retargetIdentityPublisher
	storeOptions        []session.StoreOption
	observer            *blockingSessionMetadataObserver
}

func newRealSessionRetargetFixture(t *testing.T, useBlockingObserver bool, sourceRoots ...string) realSessionRetargetFixture {
	t.Helper()
	ctx := context.Background()
	persistenceRoot := t.TempDir()
	metadataStore := testsetup.OpenStore(t, persistenceRoot)
	managedBase := t.TempDir()
	sourceRoot := filepath.Join(managedBase, "source")
	if len(sourceRoots) != 0 {
		sourceRoot = sourceRoots[0]
	}
	targetRoot := filepath.Join(managedBase, "target")
	if err := os.MkdirAll(sourceRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll source: %v", err)
	}
	if err := os.MkdirAll(targetRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll target: %v", err)
	}
	retargetRoot := filepath.Join(managedBase, "retarget")
	if err := os.MkdirAll(retargetRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll retarget: %v", err)
	}
	sourceBinding, err := metadataStore.RegisterWorkspaceBinding(ctx, sourceRoot)
	if err != nil {
		t.Fatalf("RegisterWorkspaceBinding source: %v", err)
	}
	targetProject, err := metadataStore.CreateProjectForWorkspaceWithKey(ctx, targetRoot, "Target", "")
	if err != nil {
		t.Fatalf("CreateProjectForWorkspace target: %v", err)
	}
	storeOptions := metadataStore.AuthoritativeSessionStoreOptions()
	var observer *blockingSessionMetadataObserver
	if useBlockingObserver {
		observer = newBlockingSessionMetadataObserver(metadataStore)
		storeOptions[0] = session.WithPersistenceObserver(observer)
	}
	sourceContainer := filepath.Join(persistenceRoot, "projects", sourceBinding.ProjectID, "sessions")
	parent, err := session.Create(
		sourceContainer,
		sourceBinding.WorkspaceName,
		sourceBinding.CanonicalRoot,
		sessioncontract.SessionCategoryMain,
		storeOptions...,
	)
	if err != nil {
		t.Fatalf("session.Create parent: %v", err)
	}
	if err := parent.EnsureDurable(); err != nil {
		t.Fatalf("parent EnsureDurable: %v", err)
	}
	child, err := session.NewLazy(
		sourceContainer,
		sourceBinding.WorkspaceName,
		sourceBinding.CanonicalRoot,
		sessioncontract.SessionCategoryMain,
		storeOptions...,
	)
	if err != nil {
		t.Fatalf("session.NewLazy child: %v", err)
	}
	if err := session.InitializeCreationContext(child, parent, session.SessionCreationSourcePreviousSession, session.ChildContextOptions{}); err != nil {
		t.Fatalf("InitializeCreationContext: %v", err)
	}
	if err := child.EnsureDurable(); err != nil {
		t.Fatalf("child EnsureDurable: %v", err)
	}
	childID, err := runtimeids.ParseSessionID(child.Meta().SessionID)
	if err != nil {
		t.Fatalf("ParseSessionID child: %v", err)
	}
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{
		WorkspaceMembership:           metadataStore,
		ProjectWorkspaceContextReader: metadataStore,
		ConnectionResolver:            authservice.NewConnectionResolver(persistenceRoot, nil, nil, config.Loaders{}),
		PersistenceRoot:               persistenceRoot,
		StoreOptions:                  storeOptions,
	})
	t.Cleanup(func() {
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close runtime authority: %v", err)
		}
	})
	return realSessionRetargetFixture{
		metadata:            metadataStore,
		sourceBinding:       sourceBinding,
		targetProject:       targetProject,
		parent:              parent,
		child:               child,
		childID:             childID,
		managedBase:         managedBase,
		targetWorkspaceRoot: retargetRoot,
		authority:           authority,
		publisher:           make(retargetIdentityPublisher),
		storeOptions:        storeOptions,
		observer:            observer,
	}
}

func (f realSessionRetargetFixture) retargeter(metadataSource sessionRetargetMetadata, processes sessionProcessSource) *SessionWorkspaceRetargeter {
	return NewSessionWorkspaceRetargeter(metadataSource, f.authority, f.publisher, processes)
}

func completeWorkspaceRetarget(t *testing.T, retargeter *SessionWorkspaceRetargeter, req metadata.SessionWorkspaceRetargetRequest) error {
	t.Helper()
	completed := make(chan error, 1)
	_, err := retargeter.scheduleWorkspaceRetargetWithCompletion(t,
		t.Context(), req, nil, worktreecontract.NewOperationID(),
		func(context.Context) (metadata.SessionWorkspaceRetargetRequest, error) { return req, nil },
		func(err error) { completed <- err },
	)
	if err != nil {
		return err
	}
	select {
	case err := <-completed:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("scheduled retarget did not complete")
		return nil
	}
}

func (f realSessionRetargetFixture) openRuntime(t *testing.T) {
	f.openRuntimeWithClient(t, retargetRuntimeClient{})
}

func (f realSessionRetargetFixture) runtimePlan(t *testing.T, client llm.Client, enabled ...toolspec.ID) sessionruntime.AgentRuntimePlan {
	t.Helper()
	plan, err := sessionruntime.NewAgentRuntimePlan(sessionruntime.AgentRuntimePlanOptions{
		RuntimeInputs: runtimewire.RuntimeInputs{
			MainWorkspaceRoot: f.sourceBinding.CanonicalRoot,
			EnabledTools:      enabled,
			Settings: testsetup.WriteProviderSettings(t, f.metadata.PersistenceRoot(), config.Settings{
				Model:    "gpt-6-sol",
				Reviewer: config.ReviewerSettings{Frequency: "off"},
				Shell:    config.ShellSettings{PostprocessingMode: config.ShellPostprocessingModeBuiltin},
			}),
			QuestionsEnabled:      textutil.Value(true),
			AutoCompactionEnabled: textutil.Value(true),
			FilesystemContext: func() tools.FilesystemContext {
				context, err := runtimewire.NewFilesystemContext(f.sourceBinding.CanonicalRoot, f.sourceBinding.CanonicalRoot, f.sourceBinding.ProjectID)
				if err != nil {
					t.Fatalf("NewFilesystemContext: %v", err)
				}
				context.ManagedWorktree, err = tools.NewManagedWorktreePathContext(f.managedBase, nil, nil)
				if err != nil {
					t.Fatalf("NewManagedWorktreePathContext: %v", err)
				}
				return context
			}(),
			Client: client,
		},
	})
	if err != nil {
		t.Fatalf("NewAgentRuntimePlan: %v", err)
	}
	return plan
}

func (f realSessionRetargetFixture) openRuntimeWithClient(t *testing.T, client llm.Client, enabled ...toolspec.ID) *runtime.Engine {
	t.Helper()
	plan := f.runtimePlan(t, client, enabled...)
	_, err := f.authority.OpenRuntime(context.Background(), sessionruntime.RuntimeOpenRequest{
		SessionID: f.childID,

		Runtime: &plan,
	})
	if err != nil {
		t.Fatalf("OpenRuntime: %v", err)
	}
	var engine *runtime.Engine
	if err := f.authority.WithCurrentRuntime(context.Background(), f.childID, func(_ context.Context, current *runtime.Engine) error {
		engine = current
		return nil
	}); err != nil {
		t.Fatalf("capture runtime: %v", err)
	}
	return engine
}

func (f realSessionRetargetFixture) runtimeWorkdir(t *testing.T) string {
	t.Helper()
	var workdir string
	if err := f.authority.WithCurrentRuntime(context.Background(), f.childID, func(_ context.Context, engine *runtime.Engine) error {
		workdir = engine.TranscriptWorkingDir()
		return nil
	}); err != nil {
		t.Fatalf("WithCurrentRuntime: %v", err)
	}
	return workdir
}

func (f realSessionRetargetFixture) runtimeAvailable(t *testing.T) bool {
	t.Helper()
	err := f.authority.WithCurrentRuntime(t.Context(), f.childID, func(context.Context, *runtime.Engine) error {
		return nil
	})
	switch {
	case err == nil:
		return true
	case errors.Is(err, serverapi.ErrRuntimeUnavailable):
		return false
	default:
		t.Fatalf("inspect Runtime availability: %v", err)
		return false
	}
}

type retargetRuntimeClient struct{}

func TestSessionWorkspaceMoveRetainsFormerExecutionRoot(t *testing.T) {
	source := testsetup.NonTemporaryDirectory(t, "kent-retarget-source-", tools.IsPathInTemporaryDir)
	f := newRealSessionRetargetFixture(t, false, source)
	path := filepath.Join(source, "plan.txt")
	patch := "*** Begin Patch\n*** Add File: " + path + "\n+continued\n*** End Patch\n"
	client := scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{
		scriptedllm.ToolBatch("continue", llm.ToolCall{ID: "former-root", Name: string(toolspec.ToolPatch), Custom: true, CustomInput: &patch}),
		scriptedllm.FinalAnswer("done"),
	}})
	engine := f.openRuntimeWithClient(t, client, toolspec.ToolPatch)
	if err := completeWorkspaceRetarget(t, f.retargeter(f.metadata, retargetProcessSource{}), metadata.SessionWorkspaceRetargetRequest{
		SessionID: f.childID.String(), WorkspaceRoot: f.targetWorkspaceRoot, ProjectID: &f.targetProject.ProjectID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.SubmitUserMessage(t.Context(), "continue"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("former Execution Target access did not complete: %v", err)
	}
}

func TestSessionWorkspaceMoveKeepsLearnedRootsAndQueriesDestinationProject(t *testing.T) {
	f := newRealSessionRetargetFixture(t, false)
	learned := testsetup.NonTemporaryDirectory(t, "kent-retarget-learned-", tools.IsPathInTemporaryDir)
	destination := testsetup.NonTemporaryDirectory(t, "kent-retarget-destination-", tools.IsPathInTemporaryDir)
	for projectID, root := range map[string]string{f.sourceBinding.ProjectID: learned, f.targetProject.ProjectID: destination} {
		if _, err := f.metadata.AttachWorkspaceToProject(t.Context(), projectID, root); err != nil {
			t.Fatal(err)
		}
	}
	firstPath := filepath.Join(learned, "first.txt")
	learnedPath := filepath.Join(learned, "later.txt")
	destinationPath := filepath.Join(destination, "new.txt")
	first := "*** Begin Patch\n*** Add File: " + firstPath + "\n+learned\n*** End Patch\n"
	later := "*** Begin Patch\n*** Add File: " + learnedPath + "\n+retained\n*** Add File: " + destinationPath + "\n+destination\n*** End Patch\n"
	client := scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{
		scriptedllm.ToolBatch("learn", llm.ToolCall{ID: "learn", Name: string(toolspec.ToolPatch), Custom: true, CustomInput: &first}),
		scriptedllm.FinalAnswer("ready"),
		scriptedllm.ToolBatch("continue", llm.ToolCall{ID: "destination", Name: string(toolspec.ToolPatch), Custom: true, CustomInput: &later}),
		scriptedllm.FinalAnswer("done"),
	}})
	engine := f.openRuntimeWithClient(t, client, toolspec.ToolPatch)
	if _, err := engine.SubmitUserMessage(t.Context(), "learn"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(firstPath); err != nil {
		t.Fatal(err)
	}
	if err := completeWorkspaceRetarget(t, f.retargeter(f.metadata, retargetProcessSource{}), metadata.SessionWorkspaceRetargetRequest{
		SessionID: f.childID.String(), WorkspaceRoot: f.targetWorkspaceRoot, ProjectID: &f.targetProject.ProjectID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.SubmitUserMessage(t.Context(), "continue"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{learnedPath, destinationPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("access after move: %v", err)
		}
	}
}

func (retargetRuntimeClient) Generate(context.Context, llm.Request, llm.StreamCallbacks) (llm.Response, error) {
	return llm.Response{}, nil
}

func (retargetRuntimeClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.InferProviderCapabilities("openai")
}

type selfRetargetRuntimeClient struct {
	run      func() error
	mu       sync.Mutex
	requests []llm.Request
}

func (c *selfRetargetRuntimeClient) Generate(_ context.Context, request llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	c.mu.Lock()
	c.requests = append(c.requests, request)
	index := len(c.requests)
	c.mu.Unlock()
	if index == 1 {
		if err := c.run(); err != nil {
			return llm.Response{}, err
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
	return llm.Response{
		Assistant: llm.Message{
			Role:    llm.RoleAssistant,
			Content: textutil.Value("done"),
			Phase:   textutil.Value(llm.MessagePhaseFinal),
		},
		Usage: llm.Usage{WindowTokens: 200000},
	}, nil
}

func (c *selfRetargetRuntimeClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.InferProviderCapabilities("openai")
}

func (c *selfRetargetRuntimeClient) requestCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.requests)
}

type queuedFailureRetargetRuntimeClient struct {
	run           func() error
	scheduled     chan struct{}
	releaseFirst  chan struct{}
	secondStarted chan struct{}
	mu            sync.Mutex
	requests      []llm.Request
}

func (c *queuedFailureRetargetRuntimeClient) Generate(_ context.Context, request llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	c.mu.Lock()
	c.requests = append(c.requests, request)
	index := len(c.requests)
	c.mu.Unlock()
	if index == 1 {
		if err := c.run(); err != nil {
			return llm.Response{}, err
		}
		close(c.scheduled)
		<-c.releaseFirst
	} else if index == 2 {
		close(c.secondStarted)
	}
	return llm.Response{
		Assistant: llm.Message{
			Role:    llm.RoleAssistant,
			Content: textutil.Value("done"),
			Phase:   textutil.Value(llm.MessagePhaseFinal),
		},
		Usage: llm.Usage{WindowTokens: 200000},
	}, nil
}

func (c *queuedFailureRetargetRuntimeClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.InferProviderCapabilities("openai")
}

func (c *queuedFailureRetargetRuntimeClient) request(index int) llm.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.requests[index]
}

func TestSessionWorkspaceRetargeterSchedulesSelfRebindAtStepBoundary(t *testing.T) {
	fixture := newRealSessionRetargetFixture(t, false)
	targetProjectID := fixture.targetProject.ProjectID
	targetBinding, err := fixture.metadata.AttachWorkspaceToProject(
		t.Context(),
		targetProjectID,
		fixture.targetWorkspaceRoot,
	)
	if err != nil {
		t.Fatalf("AttachWorkspaceToProject target: %v", err)
	}
	targetWorktreeRoot := filepath.Join(fixture.managedBase, "scheduled-target-worktree")
	if err := os.MkdirAll(targetWorktreeRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll target worktree: %v", err)
	}
	targetWorktreeID := uuid.NewString()
	if err := fixture.metadata.UpsertWorktreeRecord(t.Context(), metadata.WorktreeRecord{
		ID:            targetWorktreeID,
		WorkspaceID:   targetBinding.WorkspaceID,
		CanonicalRoot: targetWorktreeRoot,
		DisplayName:   "scheduled-target",
		Managed:       true,
	}); err != nil {
		t.Fatalf("UpsertWorktreeRecord target: %v", err)
	}
	worktreeReminder := session.WorktreeReminderState{
		Mode: session.WorktreeReminderModeEnter,
		WorktreeContext: session.WorktreeContext{
			WorktreePath:  targetWorktreeRoot,
			WorkspaceRoot: fixture.targetWorkspaceRoot,
			EffectiveCwd:  targetWorktreeRoot,
		},
	}
	request := metadata.SessionWorkspaceRetargetRequest{
		SessionID:        fixture.child.Meta().SessionID,
		WorkspaceRoot:    fixture.targetWorkspaceRoot,
		ProjectID:        &targetProjectID,
		TargetWorktreeID: &targetWorktreeID,
		WorktreeReminder: &worktreeReminder,
	}
	processes := retargetProcessSource{{
		ID:             "still-running",
		OwnerSessionID: request.SessionID,
		Running:        true,
	}}
	retargeter := NewSessionWorkspaceRetargeter(
		fixture.metadata,
		fixture.authority,
		fixture.publisher,
		processes,
	)
	client := &selfRetargetRuntimeClient{}
	engine := fixture.openRuntimeWithClient(t, client)
	completed := make(chan error, 1)
	requestCanceled := make(chan struct{})
	client.run = func() error {
		active := engine.ActiveRun()
		if active == nil {
			return errors.New("active Agent Step is required")
		}
		requestCtx, cancelRequest := context.WithCancel(t.Context())
		_, err := retargeter.scheduleWorkspaceRetargetWithCompletion(t,
			requestCtx,
			request,
			&sessionlaunchpb.RuntimeStepOrigin{StepId: active.StepID},
			worktreecontract.NewOperationID(),
			func(resolveCtx context.Context) (metadata.SessionWorkspaceRetargetRequest, error) {
				select {
				case <-requestCanceled:
				default:
					return metadata.SessionWorkspaceRetargetRequest{}, errors.New("target resolved before scheduled acknowledgement returned")
				}
				if err := context.Cause(resolveCtx); err != nil {
					return metadata.SessionWorkspaceRetargetRequest{}, fmt.Errorf("scheduled target inherited caller cancellation: %w", err)
				}
				return request, nil
			},
			func(err error) { completed <- err },
		)
		cancelRequest()
		close(requestCanceled)
		return err
	}

	done := make(chan error, 1)
	go func() {
		_, err := engine.SubmitUserMessage(context.Background(), "move this Session")
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("originating Agent Step: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("self-rebind deadlocked its originating Agent Step")
	}
	if requestCount := client.requestCount(); requestCount != 1 {
		t.Fatalf("provider requests after rebind acknowledgement = %d, want no forced continuation", requestCount)
	}
	select {
	case err := <-completed:
		if err != nil {
			t.Fatalf("scheduled retarget completion: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("scheduled retarget completion was not published")
	}
	if err := fixture.authority.WithCurrentRuntime(t.Context(), fixture.childID, func(_ context.Context, current *runtime.Engine) error {
		if current != engine {
			t.Fatal("successful rebind replaced the Session runtime")
		}
		return nil
	}); err != nil {
		t.Fatalf("inspect rebound runtime: %v", err)
	}
	if err := fixture.authority.RunSessionMaintenance(t.Context(), fixture.childID.String(), func(_ context.Context, _ *session.Store, active *sessionruntime.ActiveRuntimeMaintenance) error {
		filesystem := active.PreviousFilesystemContext
		managed := filesystem.ManagedWorktree
		if filesystem.Access.ProjectID != targetProjectID || managed == nil ||
			managed.IsForeignManagedWorktreePath(canonicalRetargetTestPath(t, targetWorktreeRoot)) ||
			!managed.IsForeignManagedWorktreePath(filepath.Join(canonicalRetargetTestPath(t, fixture.managedBase), "sibling", "file.txt")) {
			t.Errorf("rebound runtime must permit only the selected Worktree under the managed base: %+v", filesystem)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reopened, err := session.OpenByID(
		fixture.metadata.PersistenceRoot(),
		fixture.childID.String(),
		fixture.metadata.AuthoritativeSessionStoreOptions()...,
	)
	if err != nil {
		t.Fatalf("open moved Session: %v", err)
	}
	reminder := reopened.Meta().RebindReminder
	if reminder == nil || reminder.Kind != session.SessionRebindReminderSucceeded {
		t.Fatalf("persisted Session rebind reminder = %+v", reminder)
	}
	if reminder.WorkingDirectory == nil ||
		canonicalRetargetTestPath(t, *reminder.WorkingDirectory) != canonicalRetargetTestPath(t, targetWorktreeRoot) {
		t.Fatalf("persisted Session rebind Working Directory = %v, want %q", reminder.WorkingDirectory, targetWorktreeRoot)
	}
	if reopened.Meta().WorktreeReminder == nil ||
		reopened.Meta().WorktreeReminder.WorktreePath != targetWorktreeRoot {
		t.Fatalf("persisted Worktree reminder = %+v, want %q", reopened.Meta().WorktreeReminder, targetWorktreeRoot)
	}
	target, err := fixture.metadata.ResolveSessionExecutionTarget(t.Context(), fixture.childID.String())
	if err != nil {
		t.Fatalf("ResolveSessionExecutionTarget: %v", err)
	}
	if target.Worktree == nil ||
		target.Worktree.Id != targetWorktreeID ||
		canonicalRetargetTestPath(t, target.EffectiveWorkdir) != canonicalRetargetTestPath(t, targetWorktreeRoot) {
		t.Fatalf("scheduled execution target = %+v, want Worktree %q at %q", target, targetWorktreeID, targetWorktreeRoot)
	}
}

func TestSessionWorkspaceRetargeterPublishesFailureBeforeQueuedModelWorkResumes(t *testing.T) {
	for _, test := range []struct {
		name          string
		metadata      func(*metadata.Store, error) sessionRetargetMetadata
		afterSchedule func(string) error
	}{
		{
			name: "apply failure",
			metadata: func(store *metadata.Store, failure error) sessionRetargetMetadata {
				return failingSessionRetargetCommit{Store: store, err: failure}
			},
		},
		{
			name: "planning failure",
			metadata: func(store *metadata.Store, failure error) sessionRetargetMetadata {
				return store
			},
			afterSchedule: func(root string) error { return os.Rename(root, root+"-moved") },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRealSessionRetargetFixture(t, false)
			targetProjectID := fixture.targetProject.ProjectID
			request := metadata.SessionWorkspaceRetargetRequest{
				SessionID:     fixture.child.Meta().SessionID,
				WorkspaceRoot: fixture.targetWorkspaceRoot,
				ProjectID:     &targetProjectID,
			}
			failure := errors.New("target unavailable")
			retargeter := fixture.retargeter(test.metadata(fixture.metadata, failure), retargetProcessSource{})
			client := &queuedFailureRetargetRuntimeClient{
				scheduled:     make(chan struct{}),
				releaseFirst:  make(chan struct{}),
				secondStarted: make(chan struct{}),
			}
			engine := fixture.openRuntimeWithClient(t, client)
			client.run = func() error {
				active := engine.ActiveRun()
				if active == nil {
					return errors.New("active Agent Step is required")
				}
				_, err := retargeter.scheduleWorkspaceRetarget(t,
					t.Context(),
					request, &sessionlaunchpb.RuntimeStepOrigin{StepId: active.StepID}, worktreecontract.NewOperationID(),
				)
				if err == nil && test.afterSchedule != nil {
					return test.afterSchedule(fixture.targetWorkspaceRoot)
				}
				return err
			}

			firstDone := make(chan error, 1)
			go func() {
				_, err := engine.SubmitUserMessage(context.Background(), "move this Session")
				firstDone <- err
			}()
			select {
			case <-client.scheduled:
			case <-time.After(3 * time.Second):
				t.Fatal("self-rebind was not scheduled")
			}
			_, _, accepted, err := engine.QueueUserMessageForActiveRun(
				context.Background(), runtimeids.NewQueueItemID().String(), "continue after the failed move",
				nil,
			)
			close(client.releaseFirst)
			if err != nil || !accepted {
				t.Fatalf("queue successor accepted=%t error=%v", accepted, err)
			}
			if err := <-firstDone; err != nil {
				t.Fatalf("originating Agent Step: %v", err)
			}
			select {
			case <-client.secondStarted:
			case <-time.After(3 * time.Second):
				t.Fatal("queued user work did not resume")
			}
			requestAfterFailure := client.request(1)
			for _, item := range requestAfterFailure.Items {
				if item.MessageType != nil && *item.MessageType == llm.MessageTypeErrorFeedback {
					return
				}
			}
			messageTypes := make([]string, 0, len(requestAfterFailure.Items))
			for _, item := range requestAfterFailure.Items {
				if item.MessageType == nil {
					messageTypes = append(messageTypes, "<none>")
				} else {
					messageTypes = append(messageTypes, string(*item.MessageType))
				}
			}
			t.Fatalf("queued request lacks rebind failure notice; message types: %v", messageTypes)
		})
	}
}

func projectContainsWorkspaceRoot(t *testing.T, store *metadata.Store, projectID string, workspaceRoot string) bool {
	t.Helper()
	selector := serverapi.NewProjectWorkspaceSelectorForRoot(canonicalRetargetTestPath(t, workspaceRoot))
	_, err := store.ResolveProjectWorkspaceSelector(context.Background(), projectID, selector)
	if errors.Is(err, serverapi.ErrWorkspaceNotRegistered) {
		return false
	}
	if err != nil {
		t.Fatalf("ResolveProjectWorkspaceSelector: %v", err)
	}
	return true
}

func canonicalRetargetTestPath(t *testing.T, path string) string {
	t.Helper()
	canonical, err := config.CanonicalWorkspaceRoot(path)
	if err != nil {
		t.Fatalf("CanonicalWorkspaceRoot %q: %v", path, err)
	}
	return canonical
}

func TestSessionWorkspaceRetargeterMovesRealArtifactAndMetadataAcrossProjects(t *testing.T) {
	fixture := newRealSessionRetargetFixture(t, false)
	targetProjectID := fixture.targetProject.ProjectID
	req := metadata.SessionWorkspaceRetargetRequest{
		SessionID:     fixture.child.Meta().SessionID,
		WorkspaceRoot: fixture.targetWorkspaceRoot,
		ProjectID:     &targetProjectID,
	}
	plan, err := fixture.metadata.PlanSessionWorkspaceRetarget(context.Background(), req)
	if err != nil {
		t.Fatalf("PlanSessionWorkspaceRetarget: %v", err)
	}

	result, err := fixture.retargeter(fixture.metadata, retargetProcessSource{}).retargetWorkspace(t, context.Background(), req)
	if err != nil {
		t.Fatalf("RetargetWorkspace: %v", err)
	}
	if !result.WorkspaceBindingCreated {
		t.Fatal("WorkspaceBindingCreated = false, want true")
	}
	if result.Binding.ProjectId != targetProjectID {
		t.Fatalf("target project = %q, want %q", result.Binding.ProjectId, targetProjectID)
	}
	if _, err := os.Stat(plan.SourceSessionDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source artifact still exists: %v", err)
	}
	if info, err := os.Stat(plan.TargetSessionDir); err != nil || !info.IsDir() {
		t.Fatalf("target artifact = %v, %v", info, err)
	}
	record, err := fixture.metadata.ResolvePersistedSession(context.Background(), fixture.child.Meta().SessionID)
	if err != nil {
		t.Fatalf("ResolvePersistedSession: %v", err)
	}
	if canonicalRetargetTestPath(t, record.SessionDir) != canonicalRetargetTestPath(t, plan.TargetSessionDir) {
		t.Fatalf("persisted session dir = %q, want %q", record.SessionDir, plan.TargetSessionDir)
	}
	reopened, err := session.OpenByID(
		fixture.metadata.PersistenceRoot(),
		fixture.child.Meta().SessionID,
		fixture.metadata.AuthoritativeSessionStoreOptions()...,
	)
	if err != nil {
		t.Fatalf("session.OpenByID: %v", err)
	}
	if reopened.Meta().WorkspaceRoot != result.Binding.CanonicalRoot {
		t.Fatalf("reopened workspace root = %q, want %q", reopened.Meta().WorkspaceRoot, result.Binding.CanonicalRoot)
	}
	parentID, err := runtimeids.ParseSessionID(fixture.parent.Meta().SessionID)
	if err != nil {
		t.Fatalf("ParseSessionID parent: %v", err)
	}
	if reopened.Meta().PreviousSessionID == nil || *reopened.Meta().PreviousSessionID != parentID {
		t.Fatalf("reopened previous session = %v, want %q", reopened.Meta().PreviousSessionID, fixture.parent.Meta().SessionID)
	}
	parentInSource, err := fixture.metadata.SessionBelongsToProject(context.Background(), fixture.parent.Meta().SessionID, fixture.sourceBinding.ProjectID)
	if err != nil {
		t.Fatalf("SessionBelongsToProject parent: %v", err)
	}
	childInTarget, err := fixture.metadata.SessionBelongsToProject(context.Background(), fixture.child.Meta().SessionID, targetProjectID)
	if err != nil {
		t.Fatalf("SessionBelongsToProject child: %v", err)
	}
	if !parentInSource || !childInTarget {
		t.Fatalf("cross-project lineage ownership = parent-source:%t child-target:%t", parentInSource, childInTarget)
	}
	if !projectContainsWorkspaceRoot(t, fixture.metadata, targetProjectID, result.Binding.CanonicalRoot) {
		t.Fatalf("target project does not contain auto-attached workspace %q", result.Binding.CanonicalRoot)
	}
	sourceAttached := projectContainsWorkspaceRoot(t, fixture.metadata, fixture.sourceBinding.ProjectID, result.Binding.CanonicalRoot)
	if sourceAttached {
		t.Fatalf("source project unexpectedly retained target workspace %q", result.Binding.CanonicalRoot)
	}
	if published := fixture.publisher[fixture.child.Meta().SessionID]; published != 1 {
		t.Fatalf("identity publication count = %d, want one", published)
	}
}

func TestSessionWorkspaceRetargeterTreatsCommittedIdentityPublicationFailureAsNotificationOnly(t *testing.T) {
	fixture := newRealSessionRetargetFixture(t, false)
	targetProjectID := fixture.targetProject.ProjectID
	req := metadata.SessionWorkspaceRetargetRequest{
		SessionID:     fixture.child.Meta().SessionID,
		WorkspaceRoot: fixture.targetWorkspaceRoot,
		ProjectID:     &targetProjectID,
	}
	publicationErr := errors.New("identity projection unavailable")
	retargeter := NewSessionWorkspaceRetargeter(
		fixture.metadata,
		fixture.authority,
		retargetIdentityPublisherFunc(func(string) error { return publicationErr }),
		retargetProcessSource{},
	)

	result, err := retargeter.retargetWorkspace(t, context.Background(), req)
	if err != nil {
		t.Fatalf("committed RetargetWorkspace reported notification failure: %v", err)
	}
	if result.Binding.ProjectId != targetProjectID {
		t.Fatalf("target project = %q, want %q", result.Binding.ProjectId, targetProjectID)
	}
}

func TestSessionWorkspaceRetargeterRejectsBackgroundProcessWithoutMovingArtifact(t *testing.T) {
	fixture := newRealSessionRetargetFixture(t, false)
	identity, err := fixture.metadata.SessionIdentity(t.Context(), fixture.childID)
	if err != nil || identity.ShortID == nil {
		t.Fatalf("numbered fixture: %v", err)
	}
	targetProjectID := fixture.targetProject.ProjectID
	req := metadata.SessionWorkspaceRetargetRequest{
		SessionID:     fixture.child.Meta().SessionID,
		WorkspaceRoot: fixture.targetWorkspaceRoot,
		ProjectID:     &targetProjectID,
	}
	plan, err := fixture.metadata.PlanSessionWorkspaceRetarget(context.Background(), req)
	if err != nil {
		t.Fatalf("PlanSessionWorkspaceRetarget: %v", err)
	}
	for _, owner := range []string{req.SessionID, ""} {
		process := shelltool.Snapshot{ID: "blocking-process", OwnerSessionID: owner, Running: true}
		_, retargetErr := fixture.retargeter(fixture.metadata, retargetProcessSource{process}).retargetWorkspace(t, context.Background(), req)
		var typed *serverapi.SessionRetargetError
		if owner == "" && retargetErr == nil {
			t.Fatal("RetargetWorkspace accepted a running process without owner identity")
		}
		if owner != "" && (!errors.As(retargetErr, &typed) || typed.Reason != serverapi.SessionRetargetBackgroundProcess) {
			t.Fatalf("RetargetWorkspace error = %v, want background-process error", retargetErr)
		}
		if owner != "" && (typed.ShortID == nil || *typed.ShortID != *identity.ShortID) {
			t.Fatalf("retarget failure lost Session number: %v", typed)
		}
		if owner != "" {
			wire, err := protoapi.SessionRetargetErrorToProto(typed)
			if err != nil {
				t.Fatal(err)
			}
			var decoded *serverapi.SessionRetargetError
			if !errors.As(protoapi.SessionRetargetErrorFromProto(wire), &decoded) ||
				decoded.SessionID != req.SessionID || decoded.Reason != typed.Reason ||
				decoded.ShortID == nil || *decoded.ShortID != *typed.ShortID {
				t.Fatal("retarget failure conversion lost identity or reason")
			}
		}
		if info, statErr := os.Stat(plan.SourceSessionDir); statErr != nil || !info.IsDir() {
			t.Fatalf("source artifact changed: %v, %v", info, statErr)
		}
		if _, statErr := os.Stat(plan.TargetSessionDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("target artifact exists: %v", statErr)
		}
	}
}

func TestSessionRetargetSelectorFailureIdentity(t *testing.T) {
	f := newRealSessionRetargetFixture(t, false)
	identity, err := f.metadata.SessionIdentity(t.Context(), f.childID)
	if err != nil || identity.ShortID == nil {
		t.Fatalf("numbered fixture: %v", err)
	}
	service := newTestGlobalSessionLifecycleService(t, t.TempDir(), f.authority, f.metadata).
		WithWorkspaceRetargeter(f.retargeter(f.metadata, retargetProcessSource{{ID: "blocking", OwnerSessionID: f.childID.String(), Running: true}}))
	for _, numbered := range []bool{true, false} {
		selectors := []runtimeids.SessionSelector{identity.ID}
		if numbered {
			selectors = append(selectors, *identity.ShortID)
		} else if _, err := f.metadata.DB().ExecContext(t.Context(), "UPDATE sessions SET short_id = NULL WHERE id = ?", identity.ID.String()); err != nil {
			t.Fatal(err)
		}
		for _, selector := range selectors {
			_, err := service.RetargetSessionWorkspace(t.Context(), &sessionlaunchpb.SessionRetargetWorkspaceRequest{
				SessionId: protoapi.SessionSelectorToProto(selector), WorkspaceRoot: f.targetWorkspaceRoot, ProjectId: &f.targetProject.ProjectID,
			})
			var failure *serverapi.SessionRetargetError
			if !errors.As(err, &failure) || failure.SessionID != identity.ID.String() ||
				failure.Reason != serverapi.SessionRetargetBackgroundProcess || (failure.ShortID != nil) != numbered {
				t.Fatalf("retarget target %s: %v", selector, err)
			}
			if numbered && *failure.ShortID != *identity.ShortID {
				t.Fatal("retarget selected a different number")
			}
			encoded, err := json.Marshal(failure)
			if err != nil {
				t.Fatal(err)
			}
			var technical struct {
				SessionID string `json:"session_id"`
			}
			if err := json.Unmarshal(encoded, &technical); err != nil || technical.SessionID != identity.ID.String() {
				t.Fatalf("retarget JSON lost canonical identity: %s, %v", encoded, err)
			}
		}
	}
}

func TestSessionWorkspaceRetargeterSharedRootRemainsPersistable(t *testing.T) {
	tests := []struct {
		name         string
		crossProject bool
	}{
		{name: "default source project", crossProject: false},
		{name: "explicit target project", crossProject: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRealSessionRetargetFixture(t, false)
			sharedRoot := fixture.targetWorkspaceRoot
			if _, err := fixture.metadata.AttachWorkspaceToProject(context.Background(), fixture.sourceBinding.ProjectID, sharedRoot); err != nil {
				t.Fatalf("AttachWorkspaceToProject source: %v", err)
			}
			if _, err := fixture.metadata.AttachWorkspaceToProject(context.Background(), fixture.targetProject.ProjectID, sharedRoot); err != nil {
				t.Fatalf("AttachWorkspaceToProject target: %v", err)
			}

			req := metadata.SessionWorkspaceRetargetRequest{
				SessionID:     fixture.child.Meta().SessionID,
				WorkspaceRoot: sharedRoot,
			}
			wantProjectID := fixture.sourceBinding.ProjectID
			targetProjectID := fixture.targetProject.ProjectID
			if test.crossProject {
				req.ProjectID = &targetProjectID
				wantProjectID = targetProjectID
			}
			result, err := fixture.retargeter(fixture.metadata, retargetProcessSource{}).retargetWorkspace(t, context.Background(), req)
			if err != nil {
				t.Fatalf("RetargetWorkspace: %v", err)
			}
			if result.Binding.ProjectId != wantProjectID {
				t.Fatalf("binding project = %q, want %q", result.Binding.ProjectId, wantProjectID)
			}
			descriptor, err := session.NewOpenSessionDescriptor(fixture.childID)
			if err != nil {
				t.Fatalf("NewOpenSessionDescriptor: %v", err)
			}
			if err := fixture.authority.WithSessionStore(context.Background(), descriptor, func(_ context.Context, store *session.Store) error {
				if err := store.SetName(textutil.Value("persisted after shared-root rebind")); err != nil {
					return err
				}
				appendSessionMessage(t, store, "step-after-rebind", session.MessageRoleUser, "after rebind")
				return nil
			}); err != nil {
				t.Fatalf("persist after rebind: %v", err)
			}

			reopened, err := session.OpenByID(
				fixture.metadata.PersistenceRoot(),
				fixture.child.Meta().SessionID,
				fixture.metadata.AuthoritativeSessionStoreOptions()...,
			)
			if err != nil {
				t.Fatalf("OpenByID after rebind: %v", err)
			}
			eventLog, err := reopened.MaterializeEventLog()
			if err != nil {
				t.Fatalf("materialize reopened event log: %v", err)
			}
			revision, err := eventLog.Revision()
			if err != nil {
				t.Fatalf("read reopened event-log revision: %v", err)
			}
			if reopened.Meta().Name == nil || *reopened.Meta().Name != "persisted after shared-root rebind" || revision != 1 {
				t.Fatalf("reopened metadata=%+v event-log revision=%d", reopened.Meta(), revision)
			}
			belongs, err := fixture.metadata.SessionBelongsToProject(context.Background(), fixture.child.Meta().SessionID, wantProjectID)
			if err != nil {
				t.Fatalf("SessionBelongsToProject: %v", err)
			}
			if !belongs {
				t.Fatalf("session does not belong to selected project %q", wantProjectID)
			}
		})
	}
}

func TestSessionWorkspaceRetargeterReconcilesOwnExistingArtifact(t *testing.T) {
	for _, failCommit := range []bool{false, true} {
		t.Run(fmt.Sprintf("commit-failure-%t", failCommit), func(t *testing.T) {
			fixture := newRealSessionRetargetFixture(t, false)
			goal, _, err := fixture.child.SetGoal("preserve the rebind goal", session.GoalActorUser)
			if err != nil {
				t.Fatal(err)
			}
			targetID := fixture.targetProject.ProjectID
			req := metadata.SessionWorkspaceRetargetRequest{
				SessionID: fixture.childID.String(), WorkspaceRoot: fixture.targetWorkspaceRoot, ProjectID: &targetID,
			}
			plan, err := fixture.metadata.PlanSessionWorkspaceRetarget(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(plan.TargetSessionDir), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(plan.SourceSessionDir, plan.TargetSessionDir); err != nil {
				t.Fatal(err)
			}
			// Seed only the reported historical mismatch in this disposable store.
			if _, err := fixture.metadata.DB().ExecContext(t.Context(),
				"UPDATE sessions SET artifact_relpath = ? WHERE id = ?", plan.TargetArtifactRelpath, req.SessionID); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(filepath.Join(plan.TargetSessionDir, "events.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			var source sessionRetargetMetadata = fixture.metadata
			commitError := errors.New("fixture commit failure")
			if failCommit {
				source = failingSessionRetargetCommit{Store: fixture.metadata, err: commitError}
			}
			_, err = fixture.retargeter(source, retargetProcessSource{}).retargetWorkspace(t, t.Context(), req)
			if failCommit {
				if !errors.Is(err, commitError) {
					t.Fatalf("retarget error = %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			record, err := fixture.metadata.ResolvePersistedSession(t.Context(), req.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			if record.Meta.Goal == nil || record.Meta.Goal.ID != goal.ID || record.Meta.Goal.Objective != goal.Objective {
				t.Fatalf("goal changed: %+v", record.Meta.Goal)
			}
			wantProject := targetID
			if failCommit {
				wantProject = fixture.sourceBinding.ProjectID
			}
			project, err := fixture.metadata.ResolveSessionProjectID(t.Context(), req.SessionID)
			if err != nil || project != wantProject {
				t.Fatalf("project = %s, %v; want %s", project, err, wantProject)
			}
			if canonicalRetargetTestPath(t, record.SessionDir) != canonicalRetargetTestPath(t, plan.TargetSessionDir) {
				t.Fatalf("artifact authority changed: %s", record.SessionDir)
			}
			after, err := os.ReadFile(filepath.Join(plan.TargetSessionDir, "events.jsonl"))
			if err != nil || string(before) != string(after) {
				t.Fatalf("history changed: %v", err)
			}
		})
	}
}

func TestSessionWorkspaceRetargeterRejectsUnrelatedOccupiedArtifact(t *testing.T) {
	fixture := newRealSessionRetargetFixture(t, false)
	targetID := fixture.targetProject.ProjectID
	req := metadata.SessionWorkspaceRetargetRequest{
		SessionID: fixture.childID.String(), WorkspaceRoot: fixture.targetWorkspaceRoot, ProjectID: &targetID,
	}
	plan, err := fixture.metadata.PlanSessionWorkspaceRetarget(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(plan.TargetSessionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(plan.TargetSessionDir, "unrelated")
	if err := os.WriteFile(marker, []byte("occupied"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = fixture.retargeter(fixture.metadata, retargetProcessSource{}).retargetWorkspace(t, t.Context(), req)
	if err == nil {
		t.Fatal("unrelated occupied target accepted")
	}
	if content, err := os.ReadFile(marker); err != nil || string(content) != "occupied" {
		t.Fatalf("unrelated artifact changed: %v", err)
	}
	record, err := fixture.metadata.ResolvePersistedSession(t.Context(), req.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if canonicalRetargetTestPath(t, record.SessionDir) != canonicalRetargetTestPath(t, plan.SourceSessionDir) {
		t.Fatal("source artifact authority changed")
	}
	project, err := fixture.metadata.ResolveSessionProjectID(t.Context(), req.SessionID)
	if err != nil || project != fixture.sourceBinding.ProjectID {
		t.Fatalf("source project changed: %s, %v", project, err)
	}
}

func TestSessionWorkspaceRetargeterMovesDormantSessionWithoutRuntimeRebind(t *testing.T) {
	fixture := newRealSessionRetargetFixture(t, false)
	targetProjectID := fixture.targetProject.ProjectID
	req := metadata.SessionWorkspaceRetargetRequest{
		SessionID:     fixture.child.Meta().SessionID,
		WorkspaceRoot: fixture.targetWorkspaceRoot,
		ProjectID:     &targetProjectID,
	}
	plan, err := fixture.metadata.PlanSessionWorkspaceRetarget(context.Background(), req)
	if err != nil {
		t.Fatalf("PlanSessionWorkspaceRetarget: %v", err)
	}

	result, err := fixture.retargeter(fixture.metadata, retargetProcessSource{}).retargetWorkspace(t, context.Background(), req)
	if err != nil {
		t.Fatalf("RetargetWorkspace: %v", err)
	}
	if info, err := os.Stat(plan.TargetSessionDir); err != nil || !info.IsDir() {
		t.Fatalf("target artifact = %v, %v", info, err)
	}
	if _, err := os.Stat(plan.SourceSessionDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source artifact still exists: %v", err)
	}
	if _, active := fixture.authority.SessionExecution(fixture.childID); active {
		t.Fatal("dormant retarget unexpectedly opened a runtime")
	}
	if result.Binding.ProjectId != targetProjectID {
		t.Fatalf("target project = %q, want %q", result.Binding.ProjectId, targetProjectID)
	}
}

func TestSessionWorkspaceRetargeterStaleObserverCannotRestorePreviousTarget(t *testing.T) {
	fixture := newRealSessionRetargetFixture(t, true)
	if fixture.observer == nil {
		t.Fatal("fixture did not install blocking metadata observer")
	}
	sourceContainer := filepath.Join(fixture.metadata.PersistenceRoot(), "projects", fixture.sourceBinding.ProjectID, "sessions")
	store, err := session.Create(
		sourceContainer,
		fixture.sourceBinding.WorkspaceName,
		fixture.sourceBinding.CanonicalRoot,
		sessioncontract.SessionCategoryMain,
		fixture.storeOptions...,
	)
	if err != nil {
		t.Fatalf("session.Create: %v", err)
	}
	if err := store.EnsureDurable(); err != nil {
		t.Fatalf("EnsureDurable: %v", err)
	}

	fixture.observer.Arm()
	persistDone := make(chan error, 1)
	go func() {
		persistDone <- store.SetName(textutil.Value("captured before rebind"))
	}()
	select {
	case <-fixture.observer.started:
	case <-time.After(2 * time.Second):
		t.Fatal("metadata observer did not block")
	}

	req := metadata.SessionWorkspaceRetargetRequest{
		SessionID:     store.Meta().SessionID,
		WorkspaceRoot: fixture.targetWorkspaceRoot,
	}
	type retargetOutcome struct {
		result *sessionlaunchpb.SessionRetargetWorkspaceSuccess
		err    error
	}
	retargetDone := make(chan retargetOutcome, 1)
	go func() {
		result, err := fixture.retargeter(fixture.metadata, retargetProcessSource{}).retargetWorkspace(t, context.Background(), req)
		retargetDone <- retargetOutcome{result: result, err: err}
	}()
	close(fixture.observer.release)
	if err := <-persistDone; err != nil {
		t.Fatalf("SetName observer completion: %v", err)
	}
	retargeted := <-retargetDone
	if retargeted.err != nil {
		t.Fatalf("RetargetWorkspace: %v", retargeted.err)
	}

	reopened, err := session.OpenByID(
		fixture.metadata.PersistenceRoot(),
		store.Meta().SessionID,
		fixture.metadata.AuthoritativeSessionStoreOptions()...,
	)
	if err != nil {
		t.Fatalf("OpenByID: %v", err)
	}
	if reopened.Meta().WorkspaceRoot != retargeted.result.Binding.CanonicalRoot {
		t.Fatalf("workspace root = %q, want rebound root %q", reopened.Meta().WorkspaceRoot, retargeted.result.Binding.CanonicalRoot)
	}
	if reopened.Meta().WorkspaceContainer != retargeted.result.Binding.WorkspaceName {
		t.Fatalf("workspace container = %q, want %q", reopened.Meta().WorkspaceContainer, retargeted.result.Binding.WorkspaceName)
	}
	if reopened.Meta().Name == nil || *reopened.Meta().Name != "captured before rebind" {
		t.Fatalf("session name = %v, want pre-rebind metadata mutation", reopened.Meta().Name)
	}
	target, err := fixture.metadata.ResolveSessionExecutionTarget(context.Background(), store.Meta().SessionID)
	if err != nil {
		t.Fatalf("ResolveSessionExecutionTarget: %v", err)
	}
	if target.GetWorkspaceId() != retargeted.result.Binding.WorkspaceId {
		t.Fatalf("workspace id = %q, want rebound workspace %q", target.GetWorkspaceId(), retargeted.result.Binding.WorkspaceId)
	}
}

type failingSessionRetargetCommit struct {
	*metadata.Store
	err error
}

func (s failingSessionRetargetCommit) CommitSessionWorkspaceRetarget(context.Context, metadata.SessionWorkspaceRetargetPlan, time.Time) (metadata.SessionWorkspaceRetargetResult, error) {
	return metadata.SessionWorkspaceRetargetResult{}, s.err
}

func TestSessionWorkspaceRetargeterPreservesSameProjectWorkspaceSnapshot(t *testing.T) {
	fixture := newRealSessionRetargetFixture(t, false)
	fixture.openRuntime(t)
	if _, err := fixture.metadata.AttachWorkspaceToProject(context.Background(), fixture.sourceBinding.ProjectID, fixture.targetWorkspaceRoot); err != nil {
		t.Fatalf("AttachWorkspaceToProject: %v", err)
	}

	req := metadata.SessionWorkspaceRetargetRequest{
		SessionID:     fixture.child.Meta().SessionID,
		WorkspaceRoot: fixture.targetWorkspaceRoot,
	}
	if err := completeWorkspaceRetarget(t, fixture.retargeter(fixture.metadata, retargetProcessSource{}), req); err != nil {
		t.Fatalf("RetargetWorkspace: %v", err)
	}

	var rebound tools.FilesystemContext
	if err := fixture.authority.RunSessionMaintenance(context.Background(), fixture.childID.String(), func(_ context.Context, _ *session.Store, maintenance *sessionruntime.ActiveRuntimeMaintenance) error {
		rebound = maintenance.PreviousFilesystemContext.Clone()
		return nil
	}); err != nil {
		t.Fatalf("inspect same-project filesystem context: %v", err)
	}
	if rebound.Access.ProjectID != fixture.sourceBinding.ProjectID {
		t.Fatalf("rebound Project ID = %q, want %q", rebound.Access.ProjectID, fixture.sourceBinding.ProjectID)
	}
	if canonicalRetargetTestPath(t, rebound.Access.ExecutionTargetRoot.LexicalPath) != canonicalRetargetTestPath(t, fixture.targetWorkspaceRoot) {
		t.Fatalf("execution target root = %q, want %q", rebound.Access.ExecutionTargetRoot.LexicalPath, fixture.targetWorkspaceRoot)
	}
}

func TestSessionWorkspaceRetargeterRestoresArtifactOwnershipAndRuntimeWorkdirAfterCommitFailure(t *testing.T) {
	fixture := newRealSessionRetargetFixture(t, false)
	fixture.targetWorkspaceRoot = testsetup.NonTemporaryDirectory(t, "kent-uncommitted-target-", tools.IsPathInTemporaryDir)
	uncommittedPath := filepath.Join(fixture.targetWorkspaceRoot, "not-authorized.txt")
	patch := "*** Begin Patch\n*** Add File: " + uncommittedPath + "\n+unexpected\n*** End Patch\n"
	client := scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{
		scriptedllm.ToolBatch("try target", llm.ToolCall{ID: "uncommitted", Name: string(toolspec.ToolPatch), Custom: true, CustomInput: &patch}),
		scriptedllm.FinalAnswer("done"),
	}})
	targetProjectID := fixture.targetProject.ProjectID
	req := metadata.SessionWorkspaceRetargetRequest{
		SessionID:     fixture.child.Meta().SessionID,
		WorkspaceRoot: fixture.targetWorkspaceRoot,
		ProjectID:     &targetProjectID,
	}
	plan, err := fixture.metadata.PlanSessionWorkspaceRetarget(context.Background(), req)
	if err != nil {
		t.Fatalf("PlanSessionWorkspaceRetarget: %v", err)
	}
	engine := fixture.openRuntimeWithClient(t, client, toolspec.ToolPatch)
	beforeWorkdir := fixture.runtimeWorkdir(t)
	var beforeContext tools.FilesystemContext
	if err := fixture.authority.RunSessionMaintenance(context.Background(), fixture.childID.String(), func(_ context.Context, _ *session.Store, maintenance *sessionruntime.ActiveRuntimeMaintenance) error {
		beforeContext = maintenance.PreviousFilesystemContext.Clone()
		return nil
	}); err != nil {
		t.Fatalf("inspect pre-failure filesystem context: %v", err)
	}
	commitErr := errors.New("commit failed")
	metadataSource := failingSessionRetargetCommit{Store: fixture.metadata, err: commitErr}

	err = completeWorkspaceRetarget(t, fixture.retargeter(metadataSource, retargetProcessSource{}), req)
	if !errors.Is(err, commitErr) {
		t.Fatalf("RetargetWorkspace error = %v, want %v", err, commitErr)
	}
	if info, err := os.Stat(plan.SourceSessionDir); err != nil || !info.IsDir() {
		t.Fatalf("source artifact was not restored: %v, %v", info, err)
	}
	if _, err := os.Stat(plan.TargetSessionDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target artifact still exists: %v", err)
	}
	if afterWorkdir := fixture.runtimeWorkdir(t); afterWorkdir != beforeWorkdir {
		t.Fatalf("runtime workdir = %q, want rollback to %q", afterWorkdir, beforeWorkdir)
	}
	var afterContext tools.FilesystemContext
	if err := fixture.authority.RunSessionMaintenance(context.Background(), fixture.childID.String(), func(_ context.Context, _ *session.Store, maintenance *sessionruntime.ActiveRuntimeMaintenance) error {
		afterContext = maintenance.PreviousFilesystemContext.Clone()
		return nil
	}); err != nil {
		t.Fatalf("inspect post-failure filesystem context: %v", err)
	}
	if !afterContext.Equal(beforeContext) {
		t.Fatalf("filesystem context changed after failed retarget: before=%+v after=%+v", beforeContext, afterContext)
	}
	if _, err := engine.SubmitUserMessage(t.Context(), "try uncommitted destination"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(uncommittedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed move authorized uncommitted destination: %v", err)
	}
	childInSource, err := fixture.metadata.SessionBelongsToProject(context.Background(), fixture.child.Meta().SessionID, fixture.sourceBinding.ProjectID)
	if err != nil {
		t.Fatalf("SessionBelongsToProject source: %v", err)
	}
	childInTarget, err := fixture.metadata.SessionBelongsToProject(context.Background(), fixture.child.Meta().SessionID, targetProjectID)
	if err != nil {
		t.Fatalf("SessionBelongsToProject target: %v", err)
	}
	if !childInSource || childInTarget {
		t.Fatalf("failed rebind ownership = source:%t target:%t", childInSource, childInTarget)
	}
	if projectContainsWorkspaceRoot(t, fixture.metadata, targetProjectID, fixture.targetWorkspaceRoot) {
		t.Fatalf("failed rebind attached workspace %q", fixture.targetWorkspaceRoot)
	}
}
