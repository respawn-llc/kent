package runprompt

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	modelstub "core/internal/testharness/pty/blackbox"
	"core/internal/testharness/requestfixture"
	"core/internal/testharness/sessionfixture"
	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/authmanager"
	"core/server/launch"
	"core/server/sessionlaunch"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/shared/apicontract"
	"core/shared/config"
	runpromptpb "core/shared/protoapi/gen/kent/api/run_prompt"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/toolspec"

	"github.com/google/uuid"
)

func TestRunPromptIdleContinuationAcceptsAfterLateShellNotice(t *testing.T) {
	for _, test := range []struct {
		name  string
		agent bool
	}{
		{name: "Agent caller", agent: true},
		{name: "human caller"},
	} {
		t.Run(test.name, func(t *testing.T) {
			runPromptLateShellNoticeContinuation(t, test.agent)
		})
	}
}

type lateShellNoticeContinuationFixture struct {
	root           string
	store          *session.Store
	storeOptions   []session.StoreOption
	authority      *sessionruntime.Authority
	client         apicontract.RunPromptService
	callerID       string
	callerIdentity runtimeids.SessionIdentity
	accepted       <-chan struct{}
}

func newLateShellNoticeContinuationFixture(
	t *testing.T,
	providerURL string,
	history *gatedPromptHistoryStore,
) lateShellNoticeContinuationFixture {
	t.Helper()
	root := t.TempDir()
	workspace := t.TempDir()
	meta := testsetup.OpenStore(t, root)
	binding := testsetup.ProjectForWorkspace(t, meta, workspace)
	containerDir := filepath.Join(root, "projects", binding.ProjectID, "sessions")
	storeOptions := meta.AuthoritativeSessionStoreOptions()
	createSession := func() *session.Store {
		t.Helper()
		store, err := session.Create(
			containerDir,
			filepath.Base(containerDir),
			workspace,
			sessioncontract.SessionCategoryMain,
			storeOptions...,
		)
		if err != nil {
			t.Fatalf("create session: %v", err)
		}
		if err := store.EnsureDurable(); err != nil {
			t.Fatalf("ensure session durable: %v", err)
		}
		return store
	}
	caller := createSession()
	target := createSession()
	accepted := make(chan struct{}, 1)
	observed := newObservedTestHeadlessRuntimeWithEventObserver(
		t,
		root,
		nil,
		meta,
		auth.NewManager(auth.NewMemoryStore(auth.EmptyState()), nil),
		nil,
		nil,
		func(event runtime.Event) {
			if event.Kind == runtime.EventQueuedUserMessageStatus &&
				event.QueuedUserMessageStatus != nil &&
				event.QueuedUserMessageStatus.Status == runtime.QueuedUserMessageAccepted {
				select {
				case accepted <- struct{}{}:
				default:
				}
			}
		},
		storeOptions...,
	)

	cfg, err := config.Load(workspace, workspace, config.LoadOptions{ConfigRoot: root})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cfg.Settings.Model = "gpt-6-sol"
	cfg.Settings = testsetup.WriteProviderSettings(
		t,
		cfg.PersistenceRoot,
		testsetup.WithResponsesProvider(cfg.Settings, providerURL),
	)
	cfg.Settings.EnabledTools = map[toolspec.ID]bool{}
	cfg.Settings.Shell.PostprocessingMode = config.ShellPostprocessingModeBuiltin
	client := NewInProcessRunPromptClient(HeadlessBootstrap{
		Operations:       sessionfixture.Operations(t),
		Metadata:         meta,
		RuntimeAuthority: observed.authority,
		LiveRunObserver:  observed.observer,
		PromptHistory:    history,
		SessionLaunch: sessionlaunch.NewService(launch.Planner{
			Config:               cfg,
			ContainerDir:         containerDir,
			StoreOptions:         storeOptions,
			PersistedSessions:    meta,
			CallerSessions:       meta,
			SessionProjects:      fixedSessionProjectResolver{},
			ManagedWorktreeRoots: fixedSessionProjectResolver{},
			ExecutionTargets:     meta,
		}, sessionlaunch.ChatSettingsOwner{}, meta),
	})
	return lateShellNoticeContinuationFixture{
		root:           root,
		store:          target,
		storeOptions:   storeOptions,
		authority:      observed.authority,
		client:         client,
		callerID:       caller.Meta().SessionID,
		callerIdentity: caller.Identity(),
		accepted:       accepted,
	}
}

func runPromptLateShellNoticeContinuation(t *testing.T, agent bool) {
	t.Helper()
	const (
		promptText = "continue after the shell result"
		noticeID   = "late-shell-notice"
		noticeText = "The deferred shell command completed."
	)
	noticeStarted := make(chan map[string]any, 1)
	promptRequest := make(chan map[string]any, 1)
	releaseNotice := make(chan struct{})
	var releaseOnce sync.Once
	unblockNotice := func() {
		releaseOnce.Do(func() { close(releaseNotice) })
	}
	var providerCalls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "invalid provider request", http.StatusBadRequest)
			return
		}
		switch providerCalls.Add(1) {
		case 1:
			noticeStarted <- payload
			<-releaseNotice
			modelstub.WriteCompletedResponseStream(w, "background notice outcome", 1, 1)
		case 2:
			promptRequest <- payload
			modelstub.WriteCompletedResponseStream(w, "submitted prompt outcome", 1, 1)
		default:
			http.Error(w, "unexpected provider request", http.StatusBadRequest)
		}
	}))
	defer provider.Close()
	defer unblockNotice()

	history := &gatedPromptHistoryStore{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	defer history.Release()
	fixture := newLateShellNoticeContinuationFixture(t, provider.URL, history)
	sessionID := mustRunPromptSessionID(t, fixture.store.Meta().SessionID)
	var callerID *string
	var expectedAgentMessage *string
	if agent {
		callerID = &fixture.callerID
		expected := runtime.NewAgentSteer(fixture.callerIdentity, promptText).Message()
		expectedAgentMessage = expected.Content
	}

	type outcome struct {
		response *runpromptpb.Success
		err      error
	}
	done := make(chan outcome, 1)
	go func() {
		response, err := fixture.client.RunPrompt(t.Context(), requestfixture.RunPrompt(t, serverapi.RunPromptRequest{
			Intent:          serverapi.OpenExistingSessionLaunchIntent(sessionID),
			CallerSessionID: callerID,
			Prompt:          promptText,
		}), nil)
		done <- outcome{response: response, err: err}
	}()

	select {
	case <-history.started:
	case <-time.After(10 * time.Second):
		t.Fatal("prompt history was not gated during idle continuation")
	}
	event := runtime.BackgroundShellEvent{
		Type:        runtime.BackgroundShellEventCompleted,
		ID:          noticeID,
		ActivityID:  uuid.New(),
		OwnerStepID: uuid.NewString(),
		State:       "completed",
		NoticeText:  noticeText,
	}
	if err := fixture.authority.WithCurrentRuntime(t.Context(), sessionID, func(_ context.Context, engine *runtime.Engine) error {
		return engine.RecordBackgroundShellUpdate(event)
	}); err != nil {
		t.Fatalf("deliver late shell completion: %v", err)
	}
	descriptor, err := session.NewOpenSessionDescriptor(sessionID)
	if err != nil {
		t.Fatalf("open background session descriptor: %v", err)
	}
	backgroundExecution, err := fixture.authority.StartAgentExecution(t.Context(), sessionruntime.AgentExecutionRequest{
		Descriptor: descriptor,
		Resource:   sessionruntime.CurrentAgentResource{},
		Runner: func(ctx context.Context, _ sessionruntime.ExecutionScope, bridge sessionruntime.AgentRuntimeBridge) error {
			return bridge.WithEngine(ctx, func(engineCtx context.Context, engine *runtime.Engine) error {
				return engine.RunBackgroundShellContinuation(engineCtx, event)
			})
		},
	})
	if err != nil {
		t.Fatalf("start background shell continuation: %v", err)
	}
	var noticePayload map[string]any
	select {
	case noticePayload = <-noticeStarted:
	case got := <-done:
		t.Fatalf("RunPrompt finished before the notice request was released: response=%+v err=%v", got.response, got.err)
	case <-time.After(10 * time.Second):
		t.Fatal("late shell notice did not reach the provider")
	}
	if !providerRequestContainsMessage(noticePayload, "developer", noticeText) {
		t.Fatalf("first provider request did not contain the background notice: %#v", noticePayload["input"])
	}

	history.Release()
	select {
	case <-fixture.accepted:
	case got := <-done:
		unblockNotice()
		t.Fatalf("RunPrompt ended before accepting its prompt: response=%+v err=%v", got.response, got.err)
	case <-time.After(10 * time.Second):
		unblockNotice()
		t.Fatal("RunPrompt did not accept its prompt while the notice response was held")
	}
	unblockNotice()

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("RunPrompt error: %v", got.err)
		}
		if got.response == nil || got.response.GetFinalAnswer() != "submitted prompt outcome" {
			t.Fatalf("RunPrompt response = %+v, want the accepting execution's prompt result", got.response)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunPrompt did not observe the accepting execution")
	}
	if err := backgroundExecution.Wait(t.Context()); err != nil {
		t.Fatalf("background execution: %v", err)
	}
	if got := providerCalls.Load(); got != 2 {
		t.Fatalf("provider calls = %d, want one notice request and one prompt request", got)
	}
	select {
	case request := <-promptRequest:
		wantRole := "user"
		wantContent := promptText
		if agent {
			wantRole = "developer"
			if expectedAgentMessage == nil {
				t.Fatal("Agent steer has no content")
			}
			wantContent = *expectedAgentMessage
		}
		if !providerRequestContainsMessage(request, wantRole, wantContent) {
			t.Fatalf("second provider request did not contain the attributed prompt: %#v", request["input"])
		}
	default:
		t.Fatal("prompt provider request was not observed")
	}

	target, err := session.OpenByID(fixture.root, sessionID.String(), fixture.storeOptions...)
	if err != nil {
		t.Fatalf("open continued session: %v", err)
	}
	records, err := sessiontest.CollectRecords(target)
	if err != nil {
		t.Fatalf("read continued session records: %v", err)
	}
	var noticeCount, promptCount int
	for _, record := range records {
		payload, err := record.Payload()
		if err != nil {
			t.Fatalf("decode transcript record: %v", err)
		}
		message, ok := payload.(session.MessageRecord)
		if !ok {
			continue
		}
		if message.MessageType != nil && *message.MessageType == session.MessageTypeBackgroundNotice {
			noticeCount++
		}
		if agent {
			if message.Role == session.MessageRoleDeveloper &&
				message.MessageType != nil &&
				*message.MessageType == session.MessageTypeAgentSteer &&
				message.Content != nil &&
				*message.Content == *expectedAgentMessage {
				promptCount++
			}
		} else if message.Role == session.MessageRoleUser &&
			message.MessageType == nil &&
			message.Content != nil &&
			*message.Content == promptText {
			promptCount++
		}
	}
	if noticeCount != 1 || promptCount != 1 {
		t.Fatalf("transcript notices=%d attributed prompts=%d, want one each", noticeCount, promptCount)
	}
}

func providerRequestContainsMessage(request map[string]any, role string, content string) bool {
	input, ok := request["input"].([]any)
	if !ok {
		return false
	}
	return providerContainsMessage(input, role, content)
}
