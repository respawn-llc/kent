package runtimecontrol

import (
	"context"
	"core/internal/testharness/idfixture"
	"core/internal/testharness/requestfixture"
	"core/internal/testharness/scriptedllm"
	"core/internal/testharness/sessionfixture"
	"core/internal/testharness/testsetup"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"core/server/agentruntime"
	"core/server/authservice"
	"core/server/launch"
	"core/server/leases"
	"core/server/llm"
	"core/server/metadata"
	"core/server/promptcommands"
	"core/server/runtimewire"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/shared/config"
	"core/shared/protoapi"
	chatpb "core/shared/protoapi/gen/kent/api/chat"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestRejectedRuntimeCompactionPreservesIdleLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, _, service := newRuntimeControlTestService(t, nil, nil, runtime.Config{})
		sessionID, err := runtimeids.ParseSessionID(store.Meta().SessionID)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Minute)
		err = service.CompactContext(t.Context(), &runtimepb.CompactContextRequest{
			SessionId: sessionID.String(),
			Admission: &runtimepb.ManualCompactionAdmission{},
		})
		if err == nil {
			t.Fatal("compaction without eligible context was accepted")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		err = service.authority.WithCurrentRuntime(t.Context(), sessionID, func(context.Context, *runtime.Engine) error { return nil })
		if !errors.Is(err, serverapi.ErrRuntimeUnavailable) {
			t.Fatalf("Runtime after original deadline = %v, want unavailable", err)
		}
	})
}

func TestOperatorFeedbackPreservesCategoryAndNoticeIdentity(t *testing.T) {
	var entries []runtime.Event
	store, _, service := newRuntimeControlTestService(t, nil, nil, runtime.Config{
		OnEvent: func(event runtime.Event) {
			if event.Kind == runtime.EventLocalEntryAdded {
				entries = append(entries, event)
			}
		},
	})
	for i, tc := range []struct {
		kind transcriptpb.OperatorFeedbackKind
		role string
	}{
		{transcriptpb.OperatorFeedbackKind_OPERATOR_FEEDBACK_KIND_COMMAND_INFO, string(transcript.EntryRoleSystem)},
		{transcriptpb.OperatorFeedbackKind_OPERATOR_FEEDBACK_KIND_COMMAND_ERROR, "error"},
		{transcriptpb.OperatorFeedbackKind_OPERATOR_FEEDBACK_KIND_RUNTIME_ERROR, string(transcript.EntryRoleDeveloperErrorFeedback)},
	} {
		req := &transcriptpb.ReportOperatorFeedbackRequest{
			SessionId: store.Meta().SessionID, Kind: tc.kind, Text: "feedback", NoticeId: fmt.Sprintf("notice-%d", i),
		}
		if err := service.ReportOperatorFeedback(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if len(entries) != i+1 || entries[i].LocalEntry == nil {
			t.Fatalf("feedback for %v: %+v", tc.kind, entries)
		}
		if entry := entries[i].LocalEntry; entry.Role != tc.role || entry.NoticeID != req.NoticeId || entry.Text != req.Text {
			t.Fatalf("feedback for %v: %+v", tc.kind, entry)
		}
	}
}

func TestCommittedRuntimeWriteRefreshesIdleLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, _, service := newRuntimeControlTestService(t, nil, nil, runtime.Config{})
		sessionID, err := runtimeids.ParseSessionID(store.Meta().SessionID)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Minute)
		if err := service.ReportOperatorFeedback(t.Context(), &transcriptpb.ReportOperatorFeedbackRequest{
			SessionId: sessionID.String(), Kind: transcriptpb.OperatorFeedbackKind_OPERATOR_FEEDBACK_KIND_COMMAND_INFO, Text: "accepted", NoticeId: "notice",
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Minute)
		read := func() error {
			return service.authority.WithCurrentRuntime(t.Context(), sessionID, func(context.Context, *runtime.Engine) error { return nil })
		}
		if err := read(); err != nil {
			t.Fatalf("Runtime retired after accepted write: %v", err)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if err := read(); !errors.Is(err, serverapi.ErrRuntimeUnavailable) {
			t.Fatalf("Runtime after new idle interval = %v, want unavailable", err)
		}
	})
}

var runtimeControlOpenAICapabilities = llm.ProviderCapabilities{
	ProviderID:               "openai",
	SupportsResponsesAPI:     true,
	SupportsResponsesCompact: true,
	IsOpenAIFirstParty:       true,
}

type runtimeControlSettingPublisher struct {
	feedback []*transcriptpb.SessionSettingFeedback
}

func (p *runtimeControlSettingPublisher) PublishSessionSettingFeedback(
	_ string,
	feedback *transcriptpb.SessionSettingFeedback,
) error {
	p.feedback = append(p.feedback, feedback)
	return nil
}

type runtimeControlPromptFeed struct {
	mu            sync.Mutex
	pending       chan struct{}
	resolved      chan struct{}
	pendingCount  int
	resolvedCount int
}

func (f *runtimeControlPromptFeed) PromptPendingScope(
	sessionruntime.ExecutionScope,
	tools.AskQuestionRequest,
	time.Time,
) error {
	f.mu.Lock()
	f.pendingCount++
	f.mu.Unlock()
	select {
	case f.pending <- struct{}{}:
	default:
	}
	return nil
}

func (f *runtimeControlPromptFeed) PromptResolvedScope(sessionruntime.ExecutionScope, string) error {
	f.mu.Lock()
	f.resolvedCount++
	f.mu.Unlock()
	if f.resolved != nil {
		select {
		case f.resolved <- struct{}{}:
		default:
		}
	}
	return nil
}

func (f *runtimeControlPromptFeed) Counts() (pending int, resolved int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pendingCount, f.resolvedCount
}

type missingMetadataPersistedSessionResolver struct{}

type runtimeControlPromptCommandResolver struct {
	content  string
	err      error
	calls    atomic.Int32
	resolved chan struct{}
}

func (r *runtimeControlPromptCommandResolver) ResolvePromptCommand(context.Context, string, string, string) (promptcommands.ResolvedCommand, error) {
	r.calls.Add(1)
	if r.resolved != nil {
		select {
		case r.resolved <- struct{}{}:
		default:
		}
	}
	if r.err != nil {
		return promptcommands.ResolvedCommand{}, r.err
	}
	return promptcommands.ResolvedCommand{Text: r.content, Placement: promptcommands.PlacementCurrent}, nil
}

func (missingMetadataPersistedSessionResolver) ResolvePersistedSession(context.Context, string) (session.PersistedSessionRecord, error) {
	return session.PersistedSessionRecord{SessionDir: "/tmp/session"}, nil
}

var runtimeControlPromptHistoryStores sync.Map
var runtimeControlEventSignals sync.Map

type runtimeControlEventSignal struct {
	mu      sync.Mutex
	changed chan struct{}
}

func (s *runtimeControlEventSignal) next() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

func runtimeControlObserveEvents(cfg *runtime.Config) *runtimeControlEventSignal {
	signal := &runtimeControlEventSignal{changed: make(chan struct{})}
	onEvent := cfg.OnEvent
	cfg.OnEvent = func(event runtime.Event) {
		if onEvent != nil {
			onEvent(event)
		}
		signal.mu.Lock()
		close(signal.changed)
		signal.changed = make(chan struct{})
		signal.mu.Unlock()
	}
	return signal
}

func runtimeControlRegisterEventSignal(t *testing.T, engine *runtime.Engine, signal *runtimeControlEventSignal) {
	t.Helper()
	runtimeControlEventSignals.Store(engine, signal)
	t.Cleanup(func() { runtimeControlEventSignals.Delete(engine) })
}

func runtimeControlCurrentNodeInstructions() workflowruntime.TaskInstructions {
	return workflowruntime.TaskInstructions{
		CurrentNode: workflow.CurrentNodeReference{
			TaskID: idfixture.TaskID("task-1"),
			NodeID: "node-1",
		},
	}
}

func mustQueueRuntimeControlMessage(t *testing.T, engine *runtime.Engine, text string) runtime.QueuedUserMessage {
	t.Helper()
	item, err := engine.QueueUserMessage(t.Context(), text)
	if err != nil {
		t.Fatalf("queue runtime message: %v", err)
	}
	return item
}

type runtimeControlPromptHistoryStore struct {
	mu            sync.Mutex
	records       []metadata.PromptHistoryEntry
	recordErr     error
	recordCtxErr  error
	recordEntered chan struct{}
	recordRelease <-chan struct{}
	changed       chan struct{}
}

func newRuntimeControlPromptHistoryStore(sessionID string) *runtimeControlPromptHistoryStore {
	store := &runtimeControlPromptHistoryStore{changed: make(chan struct{})}
	runtimeControlPromptHistoryStores.Store(sessionID, store)
	return store
}

func (s *runtimeControlPromptHistoryStore) RecordPromptHistoryEntry(ctx context.Context, entry metadata.PromptHistoryEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recordErr != nil {
		return s.recordErr
	}
	if s.recordCtxErr != nil && ctx.Err() != nil {
		return s.recordCtxErr
	}
	if s.recordEntered != nil {
		close(s.recordEntered)
		s.recordEntered = nil
	}
	if s.recordRelease != nil {
		<-s.recordRelease
	}
	s.records = append(s.records, entry)
	close(s.changed)
	s.changed = make(chan struct{})
	return nil
}

func (s *runtimeControlPromptHistoryStore) SetRecordError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordErr = err
}

func (s *runtimeControlPromptHistoryStore) SetRecordContextError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtxErr = err
}

func (s *runtimeControlPromptHistoryStore) CountText(text string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, record := range s.records {
		if record.Text == text {
			count++
		}
	}
	return count
}

func waitForRuntimeControlPromptHistoryCount(t *testing.T, store *runtimeControlPromptHistoryStore, text string, want int) {
	t.Helper()
	for {
		store.mu.Lock()
		changed := store.changed
		store.mu.Unlock()
		got := store.CountText(text)
		if got == want {
			return
		}
		if got > want {
			t.Fatalf("prompt history count for %q = %d, want %d", text, got, want)
		}
		<-changed
	}
}

func waitForRuntimeControlAssistantFinal(t *testing.T, engine *runtime.Engine, text string) {
	t.Helper()
	waitForRuntimeControlIdle(t, engine)
	found := false
	page, err := engine.TranscriptNewestSegmentPage()
	if err != nil {
		t.Fatalf("read newest transcript segment: %v", err)
	}
	for _, row := range runtime.TranscriptCommittedRowFactsFromSnapshot(page.Snapshot) {
		if row.Kind == runtime.TranscriptCommittedRowFactAssistant &&
			row.Assistant != nil &&
			row.Assistant.Phase == llm.MessagePhaseFinal &&
			row.Assistant.Text == text {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("missing committed assistant final %q", text)
	}
}

func waitForRuntimeControlIdle(t *testing.T, engine *runtime.Engine) {
	t.Helper()
	if err := engine.WaitForScheduledQueuedUserWork(t.Context()); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("wait for queued user work: %v", err)
	}
	if err := engine.WaitForGoalLoop(t.Context()); err != nil {
		t.Fatalf("wait for Goal loop: %v", err)
	}
	handle, err := engine.CaptureActiveRunResult()
	if err == nil {
		_, err = handle.Wait(t.Context())
	}
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, runtime.ErrNoActiveLiveRun) {
		t.Fatalf("wait for active run: %v", err)
	}
	value, ok := runtimeControlEventSignals.Load(engine)
	if !ok {
		t.Fatal("Runtime event observer is missing")
	}
	signal := value.(*runtimeControlEventSignal)
	for {
		changed := signal.next()
		if engine.ActiveRun() == nil && !engine.HasActiveLiveRunGroup() {
			return
		}
		<-changed
	}
}

func runtimeControlPendingWorkContains(
	pending runtimeinput.PendingWork,
	itemID runtimeids.QueueItemID,
) bool {
	for _, item := range pending.Items {
		if item.ID == itemID {
			return true
		}
	}
	return false
}

func waitForRuntimeControlQueuedStatus(
	t *testing.T,
	statuses <-chan runtime.QueuedUserMessageStatusEvent,
	queueItemID string,
	status runtime.QueuedUserMessageStatus,
) runtime.QueuedUserMessageStatusEvent {
	t.Helper()
	for {
		event, ok := <-statuses
		if !ok {
			t.Fatalf("queue status stream closed before queue item %q status %q", queueItemID, status)
		}
		if event.QueueItemID == queueItemID && event.Status == status {
			return event
		}
	}
}

type runtimeControlLiveSteerResult struct {
	response *runtimepb.LiveSteerSuccess
	err      error
}

type runtimeControlSubmitUserTurnResult struct {
	response *runtimepb.SubmitUserTurnSuccess
	err      error
}

func submitUserTurnRuntimeControlAsync(
	service *Service,
	request *runtimepb.SubmitUserTurnRequest,
) <-chan runtimeControlSubmitUserTurnResult {
	done := make(chan runtimeControlSubmitUserTurnResult, 1)
	go func() {
		response, err := service.SubmitUserTurn(context.Background(), request)
		done <- runtimeControlSubmitUserTurnResult{response: response, err: err}
	}()
	return done
}

func liveSteerRuntimeControlAsync(
	service *Service,
	request *runtimepb.LiveSteerRequest,
) <-chan runtimeControlLiveSteerResult {
	done := make(chan runtimeControlLiveSteerResult, 1)
	go func() {
		response, err := service.LiveSteer(context.Background(), request)
		done <- runtimeControlLiveSteerResult{response: response, err: err}
	}()
	return done
}

func countPromptHistoryEvents(t *testing.T, store *session.Store, text string) int {
	t.Helper()
	registered, ok := runtimeControlPromptHistoryStores.Load(store.Meta().SessionID)
	if !ok {
		return 0
	}
	history, ok := registered.(*runtimeControlPromptHistoryStore)
	if !ok {
		t.Fatalf("prompt history store type = %T, want *runtimeControlPromptHistoryStore", registered)
	}
	return history.CountText(text)
}

type runtimeControlFakeClient struct {
	mu                  sync.Mutex
	responses           []llm.Response
	compactionResponses []llm.CompactionResponse
	capabilities        llm.ProviderCapabilities
	calls               int
	compactionCalls     int
}

type blockingRuntimeControlClient struct {
	runtimeControlFakeClient
	started chan struct{}
}

func (c *blockingRuntimeControlClient) Generate(ctx context.Context, req llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	if c.started != nil {
		close(c.started)
	}
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}

type blockingCompactionRuntimeControlClient struct {
	runtimeControlFakeClient
	started  chan struct{}
	release  chan struct{}
	canceled chan struct{}
}

func (c *blockingCompactionRuntimeControlClient) Compact(ctx context.Context, req llm.CompactionRequest) (llm.CompactionResponse, error) {
	select {
	case <-c.started:
	default:
		close(c.started)
	}
	select {
	case <-c.release:
	case <-ctx.Done():
		if c.canceled != nil {
			close(c.canceled)
		}
		return llm.CompactionResponse{}, context.Cause(ctx)
	}
	return c.runtimeControlFakeClient.Compact(ctx, req)
}

type cancelObservingRuntimeControlClient struct {
	started     chan struct{}
	release     chan struct{}
	ctxCanceled chan struct{}
	cancelOnce  sync.Once
}

func newCancelObservingRuntimeControlClient() *cancelObservingRuntimeControlClient {
	return &cancelObservingRuntimeControlClient{
		started:     make(chan struct{}),
		release:     make(chan struct{}),
		ctxCanceled: make(chan struct{}),
	}
}

func (c *cancelObservingRuntimeControlClient) Generate(ctx context.Context, req llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	_ = req
	select {
	case <-c.started:
	default:
		close(c.started)
	}
	if done := ctx.Done(); done != nil {
		go func() {
			<-done
			c.cancelOnce.Do(func() { close(c.ctxCanceled) })
		}()
	}
	<-c.release
	if err := ctx.Err(); err != nil {
		return llm.Response{}, err
	}
	return llm.Response{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done"), Phase: textutil.Value(llm.MessagePhaseFinal)},
		Usage:     llm.Usage{WindowTokens: 200000},
	}, nil
}

func (c *cancelObservingRuntimeControlClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{}, nil
}

type restartableRuntimeControlClient struct {
	call1Started chan struct{}
	call2Started chan struct{}
	release1     chan struct{}
	release2     chan struct{}
	release1Once sync.Once
	release2Once sync.Once
	mu           sync.Mutex
	calls        int
}

func newRestartableRuntimeControlClient() *restartableRuntimeControlClient {
	return &restartableRuntimeControlClient{
		call1Started: make(chan struct{}),
		call2Started: make(chan struct{}),
		release1:     make(chan struct{}),
		release2:     make(chan struct{}),
	}
}

func (c *restartableRuntimeControlClient) Generate(ctx context.Context, req llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	_ = req
	c.mu.Lock()
	c.calls++
	call := c.calls
	c.mu.Unlock()
	switch call {
	case 1:
		close(c.call1Started)
		<-c.release1
	case 2:
		close(c.call2Started)
		<-c.release2
	}
	if err := ctx.Err(); err != nil {
		return llm.Response{}, err
	}
	return llm.Response{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done"), Phase: textutil.Value(llm.MessagePhaseFinal)},
		Usage:     llm.Usage{WindowTokens: 200000},
	}, nil
}

func (c *restartableRuntimeControlClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{}, nil
}

func (c *restartableRuntimeControlClient) releaseFirst() {
	c.release1Once.Do(func() { close(c.release1) })
}

func (c *restartableRuntimeControlClient) releaseSecond() {
	c.release2Once.Do(func() { close(c.release2) })
}

type steeringDrainRuntimeControlClient struct {
	firstStarted  chan struct{}
	secondStarted chan struct{}
	releaseFirst  chan struct{}
	releaseSecond chan struct{}
	mu            sync.Mutex
	requests      []llm.Request
}

func newSteeringDrainRuntimeControlClient() *steeringDrainRuntimeControlClient {
	return &steeringDrainRuntimeControlClient{
		firstStarted:  make(chan struct{}),
		secondStarted: make(chan struct{}),
		releaseFirst:  make(chan struct{}),
		releaseSecond: make(chan struct{}),
	}
}

func (c *steeringDrainRuntimeControlClient) Generate(ctx context.Context, req llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	c.mu.Lock()
	c.requests = append(c.requests, req)
	call := len(c.requests)
	c.mu.Unlock()
	switch call {
	case 1:
		close(c.firstStarted)
		select {
		case <-c.releaseFirst:
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		}
		return llm.Response{
			Assistant: llm.Message{
				Role:    llm.RoleAssistant,
				Content: textutil.Value("still working"),
				Phase:   textutil.Value(llm.MessagePhaseCommentary),
			},
			ToolCalls: []llm.ToolCall{{
				ID:    "call-boundary",
				Name:  string(toolspec.ToolExecCommand),
				Input: json.RawMessage(`{"command":"printf tool-boundary"}`),
			}},
			Usage: llm.Usage{WindowTokens: 200000},
		}, nil
	case 2:
		close(c.secondStarted)
		select {
		case <-c.releaseSecond:
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		}
		return llm.Response{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done"), Phase: textutil.Value(llm.MessagePhaseFinal)},
			Usage:     llm.Usage{WindowTokens: 200000},
		}, nil
	default:
		return llm.Response{}, scriptedllm.ErrScriptExhausted
	}
}

func (c *steeringDrainRuntimeControlClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{}, nil
}

func (c *steeringDrainRuntimeControlClient) request(index int) llm.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.requests[index]
}

type fakeShellHandler struct{}

func (fakeShellHandler) Call(_ context.Context, call tools.Call) (tools.Result, error) {
	return tools.Result{
		CallID: call.ID,
		Name:   call.Name,
		Output: json.RawMessage(`"ok"`),
	}, nil
}

func newRuntimeControlTestPersistence() *sessiontest.Persistence {
	return sessiontest.NewMemoryPersistence(session.EventLogVersionV2)
}

func newRuntimeControlTestStore(t *testing.T, persistence *sessiontest.Persistence, opts ...session.StoreOption) *session.Store {
	t.Helper()
	workspace := t.TempDir()
	store, err := session.Create(
		t.TempDir(),
		"workspace-x",
		workspace,
		sessioncontract.SessionCategoryMain,
		append(persistence.Options(), opts...)...,
	)
	if err != nil {
		t.Fatalf("create session store: %v", err)
	}
	return store
}

func newRuntimeControlTestEngine(t *testing.T, client llm.Client, registry *tools.Registry, cfg runtime.Config, opts ...session.StoreOption) (*session.Store, *runtime.Engine) {
	t.Helper()
	store := newRuntimeControlTestStore(t, newRuntimeControlTestPersistence(), opts...)
	if client == nil {
		client = &runtimeControlFakeClient{}
	}
	if registry == nil {
		registry = tools.NewRegistry()
	}
	if cfg.ProjectWorkspaceContextReader == nil {
		cfg.ProjectWorkspaceContextReader = testsetup.OpenSessionProjectWorkspaceContextReader(t, store)
	}
	if cfg.Model == "" {
		cfg.Model = "gpt-6-sol"
	}
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize event log: %v", err)
	}
	signal := runtimeControlObserveEvents(&cfg)
	engine, err := runtime.New(store, eventLog, client, registry, cfg)
	if err != nil {
		t.Fatalf("create runtime engine: %v", err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	runtimeControlRegisterEventSignal(t, engine, signal)
	return store, engine
}

func runtimeControlExactExecution(t *testing.T) *workflowruntime.CurrentNodeExecutionConfig {
	t.Helper()
	reference, err := workflow.NewCurrentNodeReference(idfixture.TaskID("runtime-control-test-task"), "runtime-control-test-node", nil)
	if err != nil {
		t.Fatalf("create runtime-control Current Node reference: %v", err)
	}
	return &workflowruntime.CurrentNodeExecutionConfig{
		PromptContract: workflowruntime.PromptContract{
			Instructions: workflowruntime.TaskInstructions{
				CurrentNode: reference,
			},
		},
		ScopeID: runtimeids.NewExecutionScopeID(),
	}
}

func newRuntimeControlTestService(t *testing.T, client llm.Client, registry *tools.Registry, cfg runtime.Config, opts ...session.StoreOption) (*session.Store, *runtime.Engine, *Service) {
	return newRuntimeControlTestServiceWithFeeds(t, client, registry, cfg, nil, nil, opts...)
}

func newRuntimeControlTestServiceWithEventFeed(
	t *testing.T,
	client llm.Client,
	registry *tools.Registry,
	cfg runtime.Config,
	eventFeed sessionruntime.AgentResourceEventFeed,
	opts ...session.StoreOption,
) (*session.Store, *runtime.Engine, *Service) {
	return newRuntimeControlTestServiceWithFeeds(t, client, registry, cfg, eventFeed, nil, opts...)
}

func newRuntimeControlTestServiceWithFeeds(
	t *testing.T,
	client llm.Client,
	registry *tools.Registry,
	cfg runtime.Config,
	eventFeed sessionruntime.AgentResourceEventFeed,
	promptFeed sessionruntime.ExecutionPromptFeed,
	opts ...session.StoreOption,
) (*session.Store, *runtime.Engine, *Service) {
	t.Helper()
	return newRuntimeControlTestServiceWithPersistence(t, newRuntimeControlTestPersistence(), client, registry, cfg, eventFeed, promptFeed, opts...)
}

func newRuntimeControlTestServiceWithPersistence(t *testing.T, persistence *sessiontest.Persistence, client llm.Client, registry *tools.Registry, cfg runtime.Config,
	eventFeed sessionruntime.AgentResourceEventFeed, promptFeed sessionruntime.ExecutionPromptFeed, opts ...session.StoreOption) (*session.Store, *runtime.Engine, *Service) {
	t.Helper()
	store := newRuntimeControlTestStore(t, persistence, opts...)
	signal := runtimeControlObserveEvents(&cfg)
	if cfg.ProjectWorkspaceContextReader == nil {
		cfg.ProjectWorkspaceContextReader = testsetup.OpenSessionProjectWorkspaceContextReader(t, store)
	}
	if client == nil {
		client = &runtimeControlFakeClient{}
	}
	settings := config.DefaultOnboardingSettings()
	root := t.TempDir()
	settings = testsetup.ProviderSettings(settings)
	settings.Reviewer.Frequency = "off"
	settings.CompactionMode = config.CompactionModeNative
	if cfg.Model != "" {
		settings.Model = cfg.Model
	}
	enabledTools := append([]toolspec.ID(nil), cfg.EnabledTools...)
	if registry != nil {
		if _, ok := registry.Get(toolspec.ToolExecCommand); ok {
			found := false
			for _, id := range enabledTools {
				found = found || id == toolspec.ToolExecCommand
			}
			if !found {
				enabledTools = append(enabledTools, toolspec.ToolExecCommand)
			}
		}
	}
	var reviewerClientFactory runtimewire.RuntimeClientFactory
	if cfg.Reviewer.ClientFactory != nil {
		reviewerClientFactory = func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
			return cfg.Reviewer.ClientFactory()
		}
	}
	options := sessionfixture.WorkspaceOptions(t, store.Meta().WorkspaceRoot, "test", client, launch.RuntimeSettings{
		ActiveSettings: settings, EnabledTools: enabledTools,
		QuestionsEnabled: true, AutoCompactionEnabled: true,
	})
	options.ReviewerClientFactory = reviewerClientFactory
	options.ProviderCapabilitiesOverride = cfg.ProviderCapabilitiesOverride
	options.OnEvent = cfg.OnEvent
	plan := sessionfixture.Plan(t, options)
	loaders := testsetup.StaticConfigLoaders(testsetup.ProgrammaticConfigAt(root, store.Meta().WorkspaceRoot, settings, testsetup.OmitReviewerContextWindow))
	authority := sessionfixture.Authority(t, sessionruntime.AuthorityOptions{
		Leases:                        leases.New(),
		ConnectionResolver:            authservice.NewConnectionResolver(root, nil, nil, loaders),
		OpenRunLog:                    testsetup.OpenMemoryRunLog,
		ProjectWorkspaceContextReader: cfg.ProjectWorkspaceContextReader,
		StoreOptions:                  append(persistence.Options(), opts...),
		EventFeed:                     eventFeed,
		PromptFeed:                    promptFeed,
	})
	sessionID, err := runtimeids.ParseSessionID(store.Meta().SessionID)
	if err != nil {
		t.Fatalf("parse session id: %v", err)
	}
	if _, err := authority.OpenRuntime(context.Background(), sessionruntime.RuntimeOpenRequest{
		SessionID: sessionID,

		Runtime: &plan,
	}); err != nil {
		t.Fatalf("open authority runtime: %v", err)
	}
	var engine *runtime.Engine
	if err := authority.WithCurrentRuntime(context.Background(), sessionID, func(_ context.Context, current *runtime.Engine) error {
		engine = current
		return nil
	}); err != nil {
		t.Fatalf("resolve authority runtime: %v", err)
	}
	runtimeControlRegisterEventSignal(t, engine, signal)
	descriptor, err := session.NewOpenSessionDescriptor(sessionID)
	if err != nil {
		t.Fatalf("new session descriptor: %v", err)
	}
	if err := authority.WithSessionStore(context.Background(), descriptor, func(_ context.Context, current *session.Store) error {
		store = current
		return nil
	}); err != nil {
		t.Fatalf("resolve authority session store: %v", err)
	}
	history := newRuntimeControlPromptHistoryStore(store.Meta().SessionID)
	metadataStore := testsetup.OpenStore(t, root)
	service := NewService(authority, metadataStore).
		WithPromptHistoryStore(history).
		WithPersistedSessionResolver(persistence)
	return store, engine, service
}

func newRuntimeControlWorkflowTestService(
	t *testing.T,
	client llm.Client,
	registry *tools.Registry,
	cfg runtime.Config,
	execution *workflowruntime.CurrentNodeExecutionConfig,
) (*session.Store, *runtime.Engine, *Service) {
	t.Helper()
	store, engine, service := newRuntimeControlTestService(t, client, registry, cfg)
	binding, err := engine.BindCurrentNodeExecution(execution)
	if err != nil {
		t.Fatalf("bind Current Node execution: %v", err)
	}
	t.Cleanup(func() {
		if err := binding.Close(); err != nil && !errors.Is(err, runtime.ErrEngineClosed) {
			t.Errorf("close Current Node execution binding: %v", err)
		}
	})
	return store, engine, service
}

func finalResponseRuntimeControlClient() *runtimeControlFakeClient {
	return &runtimeControlFakeClient{responses: []llm.Response{{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done"), Phase: textutil.Value(llm.MessagePhaseFinal)},
		Usage:     llm.Usage{WindowTokens: 200000},
	}}}
}

func (c *runtimeControlFakeClient) Generate(context.Context, llm.Request, llm.StreamCallbacks) (llm.Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if len(c.responses) == 0 {
		return llm.Response{}, nil
	}
	resp := c.responses[0]
	c.responses = c.responses[1:]
	return resp, nil
}

func (c *runtimeControlFakeClient) Compact(context.Context, llm.CompactionRequest) (llm.CompactionResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.compactionCalls++
	if len(c.compactionResponses) == 0 {
		return llm.CompactionResponse{}, nil
	}
	resp := c.compactionResponses[0]
	c.compactionResponses = c.compactionResponses[1:]
	return resp, nil
}

func (c *runtimeControlFakeClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return c.capabilities, nil
}

func TestServiceSubmitUserTurnStillCancelsOnExplicitInterrupt(t *testing.T) {
	client := newCancelObservingRuntimeControlClient()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{})
	response, err := service.SubmitUserTurn(
		context.Background(),
		runtimeControlUserTurnRequest(store, "req-interrupt", "hello"),
	)
	if err != nil {
		t.Fatalf("SubmitUserTurn: %v", err)
	}
	if response.GetQueued() == nil || response.GetQueued().GetQueueItemId() == "" {
		t.Fatalf("SubmitUserTurn response = %+v, want queued acceptance", response)
	}
	select {
	case <-client.started:
	}
	if err := engine.Interrupt(); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	select {
	case <-client.ctxCanceled:
	}
	close(client.release)
	waitForRuntimeControlIdle(t, engine)
}

func TestServicePendingQuestionInterruptsAndAllowsNextTurn(t *testing.T) {
	toolStarted := make(chan string, 1)
	client := &runtimeControlFakeClient{responses: []llm.Response{
		{
			Assistant: llm.Message{Role: llm.RoleAssistant},
			ToolCalls: []llm.ToolCall{{
				ID:    "ask-cancel",
				Name:  string(toolspec.ToolAskQuestion),
				Input: json.RawMessage(`{"question":"Continue?"}`),
			},
			},
			Usage: llm.Usage{WindowTokens: 200000},
		},
		{
			Assistant: llm.Message{
				Role:    llm.RoleAssistant,
				Content: textutil.Value("next turn completed"),
				Phase:   textutil.Value(llm.MessagePhaseFinal),
			},
			Usage: llm.Usage{WindowTokens: 200000},
		},
	}}
	promptFeed := &runtimeControlPromptFeed{
		pending:  make(chan struct{}, 1),
		resolved: make(chan struct{}, 1),
	}
	store, engine, service := newRuntimeControlTestServiceWithFeeds(t, client, nil, runtime.Config{
		EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
		OnEvent: func(event runtime.Event) {
			if event.Kind != runtime.EventToolCallStarted || event.ToolCall == nil || event.ToolCall.ToolCallID != "ask-cancel" {
				return
			}
			if event.StepID == nil {
				t.Fatal("tool start event is missing its Step identity")
			}
			select {
			case toolStarted <- *event.StepID:
			default:
			}
		},
	}, nil, promptFeed)

	firstRequest := runtimeControlUserTurnRequest(store, "ask-cancel", "ask then cancel")
	first, err := service.SubmitUserTurn(context.Background(), firstRequest)
	if err != nil {
		t.Fatalf("SubmitUserTurn: %v", err)
	}
	if first.GetQueued() == nil || first.GetQueued().GetQueueItemId() == "" {
		t.Fatalf("SubmitUserTurn response = %+v, want queued acceptance", first)
	}
	rawStepID := <-toolStarted
	if _, err := runtimeids.ParseStepID(rawStepID); err != nil {
		t.Fatalf("parse prompt step id: %v", err)
	}
	select {
	case <-promptFeed.pending:
	}
	if _, err := service.LiveStop(context.Background(), &runtimepb.LiveStopRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID),
	}); err != nil {
		t.Fatalf("Interrupt pending Question: %v", err)
	}
	next, err := service.SubmitUserTurn(context.Background(), runtimeControlUserTurnRequest(store, "after-ask-cancel", "next user message"))
	if err != nil {
		t.Fatalf("submit next user turn after interrupted ask_question: %v", err)
	}
	if next.GetQueued() == nil || next.GetQueued().GetQueueItemId() == "" {
		t.Fatalf("next user turn response = %+v, want queued acceptance", next)
	}
	select {
	case <-promptFeed.resolved:
	}
	waitForRuntimeControlAssistantFinal(t, engine, "next turn completed")
	waitForRuntimeControlIdle(t, engine)
	if engine.HasActiveLiveRunGroup() {
		t.Fatal("interrupted ask_question turn retained live-run ownership after next user turn")
	}
	pendingPrompts, resolvedPrompts := promptFeed.Counts()
	if pendingPrompts != 1 || resolvedPrompts != 1 {
		t.Fatalf("Question publications = (%d pending, %d resolved), want exactly one of each", pendingPrompts, resolvedPrompts)
	}
	nextUserMessageCount := 0
	finalResponseCount := 0
	var finalResponseText string
	page, err := engine.TranscriptNewestSegmentPage()
	if err != nil {
		t.Fatalf("read newest transcript segment: %v", err)
	}
	for _, row := range runtime.TranscriptCommittedRowFactsFromSnapshot(page.Snapshot) {
		if row.Kind == runtime.TranscriptCommittedRowFactUser && row.User != nil && row.User.Text == "next user message" {
			nextUserMessageCount++
		}
		if row.Kind == runtime.TranscriptCommittedRowFactAssistant &&
			row.Assistant != nil &&
			row.Assistant.Phase == llm.MessagePhaseFinal {
			finalResponseCount++
			finalResponseText = row.Assistant.Text
		}
	}
	if nextUserMessageCount != 1 {
		t.Fatalf("next user message rows = %d, want exactly 1", nextUserMessageCount)
	}
	if finalResponseCount != 1 || finalResponseText != "next turn completed" {
		t.Fatalf("final response rows/text = %d/%q, want exactly one next-turn response", finalResponseCount, finalResponseText)
	}
}

func TestServiceLiveStopWithoutEngineReturnsIdle(t *testing.T) {
	store, service := newNumberedRuntimeControlFixture(t)
	response, err := service.LiveStop(context.Background(), &runtimepb.LiveStopRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID),
	})
	if err != nil {
		t.Fatal(err)
	}
	if response.Status != runtimepb.LiveStopStatus_RUNTIME_LIVE_STOP_STATUS_IDLE {
		t.Fatalf("Stop without engine = %v, want idle", response.Status)
	}
}

func TestServiceLiveStopReturnsBeforeActiveTurnFinishes(t *testing.T) {
	client := newCancelObservingRuntimeControlClient()
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(client.release) }) }
	defer release()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{})
	submission, err := service.SubmitUserTurn(
		context.Background(),
		runtimeControlUserTurnRequest(store, "stop-before-turn-finishes", "keep running"),
	)
	if err != nil {
		t.Fatalf("SubmitUserTurn: %v", err)
	}
	if submission.GetQueued() == nil || submission.GetQueued().GetQueueItemId() == "" {
		t.Fatalf("SubmitUserTurn response = %+v, want queued acceptance", submission)
	}
	select {
	case <-client.started:
	}

	resp, err := service.LiveStop(t.Context(), &runtimepb.LiveStopRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID),
	})
	if err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	if resp.Status != runtimepb.LiveStopStatus_RUNTIME_LIVE_STOP_STATUS_STOPPED {
		t.Fatalf("Stop active turn = %v, want stopped", resp.Status)
	}
	release()
	waitForRuntimeControlIdle(t, engine)
}

func TestServiceLiveSteerRequiresActiveRun(t *testing.T) {
	store, _, service := newRuntimeControlTestService(t, finalResponseRuntimeControlClient(), nil, runtime.Config{})
	_, err := service.LiveSteer(context.Background(), &runtimepb.LiveSteerRequest{
		QueueItemId: runtimeids.NewQueueItemID().String(),
		SessionId:   requestfixture.Selector(t, store.Meta().SessionID),
		Text:        "steer while idle",
	})
	if !errors.Is(err, serverapi.ErrRuntimeNoActiveRun) {
		t.Fatalf("LiveSteer idle error = %v, want ErrRuntimeNoActiveRun", err)
	}
	if countPromptHistoryEvents(t, store, "steer while idle") != 0 {
		t.Fatal("idle LiveSteer recorded prompt history")
	}
}

func TestServiceLiveSteerUnavailableRuntimeStaysUnavailable(t *testing.T) {
	service := NewService(sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{}), testsetup.OpenStore(t, t.TempDir()))
	_, err := service.LiveSteer(context.Background(), &runtimepb.LiveSteerRequest{
		QueueItemId: runtimeids.NewQueueItemID().String(),
		SessionId:   requestfixture.Selector(t, "018fdd67-89ab-4cde-8123-456789abcdef"),
		Text:        "steer closed runtime",
	})
	if !errors.Is(err, serverapi.ErrRuntimeUnavailable) {
		t.Fatalf("LiveSteer unavailable runtime error = %v, want ErrRuntimeUnavailable", err)
	}
	if errors.Is(err, serverapi.ErrRuntimeNoActiveRun) {
		t.Fatalf("LiveSteer unavailable runtime also returned ErrRuntimeNoActiveRun: %v", err)
	}
}

func TestServiceLiveWaitUnavailableRuntimeStaysUnavailable(t *testing.T) {
	service := NewService(sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{}), testsetup.OpenStore(t, t.TempDir()))
	_, err := service.LiveWait(context.Background(), &runtimepb.LiveWaitRequest{
		SessionId: requestfixture.Selector(t, "018fdd67-89ab-4cde-8123-456789abcdef"),
	})
	if !errors.Is(err, serverapi.ErrRuntimeUnavailable) {
		t.Fatalf("LiveWait unavailable runtime error = %v, want ErrRuntimeUnavailable", err)
	}
	if errors.Is(err, serverapi.ErrRuntimeNoActiveRun) {
		t.Fatalf("LiveWait unavailable runtime also returned ErrRuntimeNoActiveRun: %v", err)
	}
}

func TestServiceListPendingWorkReturnsEmptyCollectionForUnavailableRuntime(t *testing.T) {
	service := NewService(sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{}), nil)
	response, err := service.ListPendingWork(context.Background(), &runtimepb.ListPendingWorkRequest{
		SessionId: "018fdd67-89ab-4cde-8123-456789abcdef",
	})
	if err != nil {
		t.Fatalf("ListPendingWork unavailable runtime: %v", err)
	}
	encoded, err := protoapi.Encode(response)
	if err != nil {
		t.Fatalf("marshal ListPendingWork response: %v", err)
	}
	var payload runtimepb.ListPendingWorkSuccess
	if err := protoapi.Decode(encoded, &payload); err != nil {
		t.Fatalf("decode ListPendingWork response: %v", err)
	}
	if payload.PendingWork == nil || len(payload.PendingWork.Items) != 0 {
		t.Fatalf("Pending Work items = %#v, want encoded empty collection", payload.PendingWork.Items)
	}
}

func TestServiceLiveSteerRecordsHistoryAfterActiveAdmission(t *testing.T) {
	client := newCancelObservingRuntimeControlClient()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{})
	submission, err := service.SubmitUserTurn(
		context.Background(),
		runtimeControlUserTurnRequest(store, "keep-running", "keep running"),
	)
	if err != nil {
		t.Fatalf("SubmitUserTurn: %v", err)
	}
	if submission.GetQueued() == nil || submission.GetQueued().GetQueueItemId() == "" {
		t.Fatalf("SubmitUserTurn response = %+v, want queued acceptance", submission)
	}
	select {
	case <-client.started:
	}
	queueItemID := runtimeids.NewQueueItemID().String()
	steerDone := liveSteerRuntimeControlAsync(service, &runtimepb.LiveSteerRequest{
		QueueItemId: queueItemID,
		SessionId:   requestfixture.Selector(t, store.Meta().SessionID),
		Text:        " steer live ",
	})
	var result runtimeControlLiveSteerResult
	select {
	case result = <-steerDone:
	}
	close(client.release)
	if result.err != nil {
		t.Fatalf("LiveSteer: %v", result.err)
	}
	resp := result.response
	if resp.QueueItemId != queueItemID {
		t.Fatalf("LiveSteer response = %+v", resp)
	}
	waitForRuntimeControlPromptHistoryCount(t, runtimeControlPromptHistoryStoresLoad(t, store.Meta().SessionID), "steer live", 1)
	waitForRuntimeControlAssistantFinal(t, engine, "done")
	waitForRuntimeControlIdle(t, engine)
}

func TestPreparedLiveSteerObservationAndHistory(t *testing.T) {
	for _, attributed := range []bool{false, true} {
		t.Run(fmt.Sprintf("agent=%t", attributed), func(t *testing.T) {
			client := newCancelObservingRuntimeControlClient()
			store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{})
			_, err := service.SubmitUserTurn(t.Context(), runtimeControlUserTurnRequest(store, "initial", "start"))
			if err != nil {
				t.Fatal(err)
			}
			<-client.started
			var caller *string
			if attributed {
				id := runtimeids.NewSessionID().String()
				caller = &id
			}
			prepared, err := service.PrepareLiveSteer(t.Context(), requestfixture.Selector(t, store.Meta().SessionID), caller, "redirect")
			if err != nil {
				t.Fatal(err)
			}
			history := runtimeControlPromptHistoryStoresLoad(t, store.Meta().SessionID)
			history.SetRecordContextError(context.Canceled)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			_, handle, accepted, err := service.SubmitLiveSteer(ctx, runtimeids.NewQueueItemID().String(), prepared, engine, func(commit func() (bool, error)) (bool, error) {
				committed, err := commit()
				stop()
				return committed, err
			})
			if err != nil || !accepted || handle == nil {
				t.Fatalf("acceptance = %t, handle=%v, err=%v", accepted, handle, err)
			}
			close(client.release)
			outcome, err := handle.Wait(t.Context())
			if err != nil || outcome.Status != runtime.RunStatusCompleted {
				t.Fatalf("outcome = %+v, err=%v", outcome, err)
			}
			if count := history.CountText(prepared.HistoryText()); count != 1 {
				t.Fatalf("accepted history count = %d", count)
			}
		})
	}
}

func TestServiceLiveSteerAgentCallerUsesOneWrappedDeveloperMessage(t *testing.T) {
	client := newCancelObservingRuntimeControlClient()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{})
	submission, err := service.SubmitUserTurn(
		context.Background(),
		runtimeControlUserTurnRequest(store, "keep-running-agent", "keep running"),
	)
	if err != nil {
		t.Fatalf("SubmitUserTurn: %v", err)
	}
	if submission.GetQueued() == nil || submission.GetQueued().GetQueueItemId() == "" {
		t.Fatalf("SubmitUserTurn response = %+v, want queued acceptance", submission)
	}
	select {
	case <-client.started:
	}
	sourceID := runtimeids.NewSessionID()
	steer := runtime.NewAgentSteer(runtimeids.SessionIdentity{ID: sourceID}, "steer live")
	sourceText := sourceID.String()
	queueItemID := runtimeids.NewQueueItemID().String()
	steerDone := liveSteerRuntimeControlAsync(service, &runtimepb.LiveSteerRequest{
		QueueItemId:     queueItemID,
		SessionId:       requestfixture.Selector(t, store.Meta().SessionID),
		CallerSessionId: &sourceText,
		Text:            "steer live",
	})
	var result runtimeControlLiveSteerResult
	select {
	case result = <-steerDone:
	}
	close(client.release)
	if result.err != nil {
		t.Fatalf("LiveSteer: %v", result.err)
	}
	resp := result.response
	if resp.QueueItemId != queueItemID {
		t.Fatalf("LiveSteer response = %+v", resp)
	}
	waitForRuntimeControlPromptHistoryCount(t, runtimeControlPromptHistoryStoresLoad(t, store.Meta().SessionID), *steer.Message().Content, 1)
	waitForRuntimeControlAssistantFinal(t, engine, "done")
	waitForRuntimeControlIdle(t, engine)
}

func TestServiceLiveSteerReportsAdmittedPromptHistoryErrorDiagnostically(t *testing.T) {
	synctest.Test(t, testServiceLiveSteerReportsAdmittedPromptHistoryErrorDiagnostically)
}

func testServiceLiveSteerReportsAdmittedPromptHistoryErrorDiagnostically(t *testing.T) {
	client := newCancelObservingRuntimeControlClient()
	diagnostics := make(chan runtime.Event, 1)
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{
		OnEvent: func(event runtime.Event) {
			if event.Kind == runtime.EventPromptHistoryPersistFailed {
				diagnostics <- event
			}
		},
	})
	submission, err := service.SubmitUserTurn(
		context.Background(),
		runtimeControlUserTurnRequest(store, "keep-running", "keep running"),
	)
	if err != nil {
		t.Fatalf("SubmitUserTurn: %v", err)
	}
	if submission.GetQueued() == nil || submission.GetQueued().GetQueueItemId() == "" {
		t.Fatalf("SubmitUserTurn response = %+v, want queued acceptance", submission)
	}
	select {
	case <-client.started:
	}
	historyErr := errors.New("prompt history failed")
	runtimeControlPromptHistoryStoresLoad(t, store.Meta().SessionID).SetRecordError(historyErr)
	steerDone := liveSteerRuntimeControlAsync(service, &runtimepb.LiveSteerRequest{
		QueueItemId: runtimeids.NewQueueItemID().String(),
		SessionId:   requestfixture.Selector(t, store.Meta().SessionID),
		Text:        "steer live",
	})
	synctest.Wait()
	select {
	case result := <-steerDone:
		t.Fatalf("LiveSteer completed before the protected Step boundary: %+v", result)
	default:
	}
	close(client.release)
	result := <-steerDone
	if result.err != nil {
		t.Fatalf("LiveSteer after accepted prompt-history failure: %v", result.err)
	}
	resp := result.response
	if resp.QueueItemId == "" {
		t.Fatalf("LiveSteer response = %+v, want accepted Queue item", resp)
	}
	diagnostic := <-diagnostics
	if diagnostic.Error != historyErr.Error() {
		t.Fatalf("prompt-history diagnostic = %q, want %q", diagnostic.Error, historyErr)
	}
	waitForRuntimeControlAssistantFinal(t, engine, "done")
	waitForRuntimeControlIdle(t, engine)
}

func TestServiceLiveStopIdleReturnsIdle(t *testing.T) {
	store, _, service := newRuntimeControlTestService(t, finalResponseRuntimeControlClient(), nil, runtime.Config{})
	resp, err := service.LiveStop(context.Background(), &runtimepb.LiveStopRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID),
	})
	if err != nil {
		t.Fatalf("LiveStop idle: %v", err)
	}
	if resp.Status != runtimepb.LiveStopStatus_RUNTIME_LIVE_STOP_STATUS_IDLE {
		t.Fatalf("LiveStop idle status = %q", resp.Status)
	}
}

func runtimeControlPromptHistoryStoresLoad(t *testing.T, sessionID string) *runtimeControlPromptHistoryStore {
	t.Helper()
	registered, ok := runtimeControlPromptHistoryStores.Load(sessionID)
	if !ok {
		t.Fatalf("prompt history store for %q not registered", sessionID)
	}
	store, ok := registered.(*runtimeControlPromptHistoryStore)
	if !ok {
		t.Fatalf("prompt history store type = %T", registered)
	}
	return store
}

func runtimeControlSetGoal(
	ctx context.Context,
	service *Service,
	sessionID string,
	objective string,
	actor string,
	stepID *string,
) (*runtimepb.GoalMutationSuccess, error) {
	return runtimeControlSetGoalWithPolicy(
		ctx,
		service,
		sessionID,
		objective,
		actor,
		runtimepb.GoalExecutionPolicy_GOAL_EXECUTION_POLICY_START_OR_CONTINUE,
		stepID,
	)
}

func runtimeControlSetAgentGoal(
	ctx context.Context,
	service *Service,
	sessionID string,
	objective string,
	stepID *string,
) (*runtimepb.GoalMutationSuccess, error) {
	return runtimeControlSetGoalWithPolicy(
		ctx,
		service,
		sessionID,
		objective,
		string(session.GoalActorAgent),
		runtimepb.GoalExecutionPolicy_GOAL_EXECUTION_POLICY_PRESERVE_RUNTIME_STATE,
		stepID,
	)
}

func runtimeControlSetGoalWithPolicy(
	ctx context.Context,
	service *Service,
	sessionID string,
	objective string,
	actor string,
	policy runtimepb.GoalExecutionPolicy,
	stepID *string,
) (*runtimepb.GoalMutationSuccess, error) {
	selector, err := runtimeids.ParseSessionSelector(sessionID)
	if err != nil {
		return nil, err
	}
	commit, err := service.SetResolvedGoal(ctx, &runtimepb.GoalSetRequest{
		Target: &chatpb.ChatTarget{
			Target: &chatpb.ChatTarget_Session{
				Session: &chatpb.ExistingSessionRequestTarget{SessionId: protoapi.SessionSelectorToProto(selector)},
			},
		},
		Objective:       objective,
		Actor:           actor,
		ExecutionPolicy: policy,
		StepId:          stepID,
	})
	if err != nil {
		return nil, err
	}
	if commit.Mutation == nil {
		return nil, errors.New("resolved Goal Set commit has no mutation")
	}
	return commit.Mutation, nil
}

func TestGoalLeaseRefusal(t *testing.T) {
	store, engine, service := newRuntimeControlTestService(t, nil, nil, runtime.Config{})
	id := runtimeids.SessionIDFromProto(store.Meta().SessionID)
	if _, err := engine.ApplyGoal(t.Context(), runtime.CurrentGoalSet{Objective: "ship", Actor: session.GoalActorUser}, runtime.GoalPreserveRuntime); err != nil {
		t.Fatal(err)
	}
	owner := service.authority.Leases()
	owner.Claim(runtimeids.SessionIdentity{ID: id}, "device", leases.Options{})
	owner.Claim(runtimeids.SessionIdentity{ID: runtimeids.NewSessionID()}, "tests", leases.Options{})
	owner.Claim(runtimeids.SessionIdentity{ID: id}, "tests", leases.Options{Wait: new(time.Minute)})
	req := &runtimepb.GoalMutationRequest{SessionId: requestfixture.Selector(t, id.String()), Actor: "user"}
	_, err := service.CompleteGoal(t.Context(), req)
	var blocked *serverapi.ResourceBlockers
	if !errors.As(err, &blocked) || len(blocked.Held) != 1 || blocked.Held[0] != "device" || len(blocked.Pending) != 1 || blocked.Pending[0] != "tests" {
		t.Fatalf("blockers: %+v %v", blocked, err)
	}
	status, err := service.ShowGoal(t.Context(), &runtimepb.GoalShowRequest{SessionId: req.SessionId})
	if err != nil || status.Goal.Status != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE {
		t.Fatalf("status: %v %v", status, err)
	}
	owner.Clear(id)
	if _, err := service.CompleteGoal(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	owner.Claim(runtimeids.SessionIdentity{ID: id}, "device", leases.Options{})
	if _, err := service.CompleteGoal(t.Context(), req); err != nil {
		t.Fatal(err)
	}
}

func TestServiceGoalMutationsSetShowComplete(t *testing.T) {
	store, _, service := newRuntimeControlTestService(t, nil, nil, runtime.Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})

	setResp, err := runtimeControlSetGoal(
		context.Background(),
		service,
		store.Meta().SessionID,
		"ship goal mode",
		"user",
		nil,
	)
	if err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if setResp.Kind != runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_GOAL ||
		setResp.Goal == nil ||
		setResp.Goal.Objective != "ship goal mode" ||
		setResp.Goal.Status != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE {
		t.Fatalf("set goal response = %+v", setResp)
	}
	showResp, err := service.ShowGoal(context.Background(), &runtimepb.GoalShowRequest{SessionId: requestfixture.Selector(t, store.Meta().SessionID)})
	if err != nil {
		t.Fatalf("ShowGoal: %v", err)
	}
	if showResp.Goal == nil || showResp.Goal.Id != setResp.Goal.Id {
		t.Fatalf("show goal response = %+v, want id %q", showResp.Goal, setResp.Goal.Id)
	}
	completeResp, err := service.CompleteGoal(context.Background(), &runtimepb.GoalMutationRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID),
		Actor:     "user",
	})
	if err != nil {
		t.Fatalf("CompleteGoal: %v", err)
	}
	if completeResp.Kind != runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_GOAL ||
		completeResp.Goal == nil ||
		completeResp.Goal.Status != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_COMPLETE {
		t.Fatalf("complete goal response = %+v", completeResp)
	}
}

func TestServiceAgentGoalStatusWithoutStepDoesNotMutateDormantGoal(t *testing.T) {
	store, _, service := newRuntimeControlTestService(
		t,
		nil,
		nil,
		runtime.Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}},
	)
	before, err := runtimeControlSetGoal(
		t.Context(),
		service,
		store.Meta().SessionID,
		"preserve dormant Goal",
		"user",
		nil,
	)
	if err != nil {
		t.Fatalf("set Goal: %v", err)
	}
	request := &runtimepb.GoalMutationRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID),
		Actor:     "agent",
	}
	if err := protoapi.Validate(request); err == nil {
		t.Fatal("Agent Goal completion without Step passed generated validation")
	}
	if _, err = service.CompleteGoal(t.Context(), request); err == nil {
		t.Fatal("Agent Goal completion without Step unexpectedly succeeded")
	}
	after, err := service.ShowGoal(t.Context(), &runtimepb.GoalShowRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID),
	})
	if err != nil {
		t.Fatalf("show Goal after rejected completion: %v", err)
	}
	if before.Goal == nil || after.Goal == nil || !proto.Equal(before.Goal, after.Goal) {
		t.Fatalf("missing-Step Agent request changed dormant Goal: before %+v after %+v", before.Goal, after.Goal)
	}
}

func TestGoalResponseFromRuntimeResultUsesAuthoritativeProducerMatrix(t *testing.T) {
	availability := session.GoalAvailable
	goal := session.GoalState{
		ID:        "goal-1",
		Objective: "ship",
		Status:    session.GoalStatusActive,
		CreatedAt: time.Unix(1, 0).UTC(),
		UpdatedAt: time.Unix(1, 0).UTC(),
	}
	tests := []struct {
		name     string
		result   runtime.GoalCommandResult
		mutation runtime.CurrentGoalOperation
		want     runtimepb.GoalMutationResultKind
	}{
		{
			name:     "applied Set",
			result:   runtime.GoalCommandResult{GoalState: goal, Disposition: runtime.GoalCommandApplied, Availability: &availability},
			mutation: runtime.CurrentGoalSet{},
			want:     runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_GOAL,
		},
		{
			name:     "no-op Resume",
			result:   runtime.GoalCommandResult{GoalState: goal, Disposition: runtime.GoalCommandNoop, Availability: &availability},
			mutation: runtime.CurrentGoalStatus{Status: session.GoalStatusActive},
			want:     runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_GOAL,
		},
		{
			name:     "applied Clear",
			result:   runtime.GoalCommandResult{Disposition: runtime.GoalCommandApplied, Cleared: true},
			mutation: runtime.CurrentGoalClear{},
			want:     runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_CLEAR,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response, err := goalResponseFromRuntimeResult(test.result, test.mutation)
			if err != nil {
				t.Fatalf("goalResponseFromRuntimeResult: %v", err)
			}
			if response.Kind != test.want {
				t.Fatalf("result kind = %q, want %q", response.Kind, test.want)
			}
		})
	}
}

func TestGoalResponseFromRuntimeResultRejectsImpossibleProducerCombinations(t *testing.T) {
	tests := []struct {
		name     string
		result   runtime.GoalCommandResult
		mutation runtime.CurrentGoalOperation
	}{
		{
			name:     "cleared Set",
			result:   runtime.GoalCommandResult{Disposition: runtime.GoalCommandApplied, Cleared: true},
			mutation: runtime.CurrentGoalSet{},
		},
		{
			name: "goal-bearing Clear",
			result: runtime.GoalCommandResult{
				GoalState:   session.GoalState{Objective: "ship", Status: session.GoalStatusActive},
				Disposition: runtime.GoalCommandApplied,
			},
			mutation: runtime.CurrentGoalClear{},
		},
		{
			name: "wrong authoritative status",
			result: runtime.GoalCommandResult{
				GoalState:   session.GoalState{Objective: "ship", Status: session.GoalStatusPaused},
				Disposition: runtime.GoalCommandApplied,
			},
			mutation: runtime.CurrentGoalStatus{Status: session.GoalStatusComplete},
		},
		{
			name:     "missing disposition",
			result:   runtime.GoalCommandResult{},
			mutation: runtime.CurrentGoalClear{},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := goalResponseFromRuntimeResult(test.result, test.mutation); err == nil {
				t.Fatal("goalResponseFromRuntimeResult accepted an impossible producer result")
			}
		})
	}
}

func TestServiceShowGoalReturnsPersistedGoalWithoutRuntime(t *testing.T) {
	persistence := newRuntimeControlTestPersistence()
	store := newRuntimeControlTestStore(t, persistence)
	goal, _, err := store.SetGoal("inspect dormant goals", session.GoalActorUser)
	if err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	goal, _, err = store.SetGoalStatus(session.GoalStatusPaused)
	if err != nil {
		t.Fatalf("SetGoalStatus: %v", err)
	}
	sessionID := store.Meta().SessionID
	service := NewService(nil, nil).WithPersistedSessionResolver(persistence)

	resp, err := service.ShowGoal(context.Background(), &runtimepb.GoalShowRequest{SessionId: requestfixture.Selector(t, sessionID)})
	if err != nil {
		t.Fatalf("ShowGoal: %v", err)
	}
	if resp.Goal == nil {
		t.Fatal("ShowGoal goal = nil, want persisted goal")
	}
	if resp.Goal.Id != goal.ID ||
		resp.Goal.Objective != goal.Objective ||
		resp.Goal.Status != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_PAUSED ||
		!resp.Goal.CreatedAt.AsTime().Equal(goal.CreatedAt) ||
		!resp.Goal.UpdatedAt.AsTime().Equal(goal.UpdatedAt) {
		t.Fatalf("ShowGoal goal = %+v, want %+v", resp.Goal, goal)
	}
}

func TestServiceShowGoalReturnsEmptyResponseForPersistedSessionWithoutGoal(t *testing.T) {
	persistence := newRuntimeControlTestPersistence()
	store := newRuntimeControlTestStore(t, persistence)
	sessionID := store.Meta().SessionID
	service := NewService(nil, nil).WithPersistedSessionResolver(persistence)

	resp, err := service.ShowGoal(context.Background(), &runtimepb.GoalShowRequest{SessionId: requestfixture.Selector(t, sessionID)})
	if err != nil {
		t.Fatalf("ShowGoal: %v", err)
	}
	if resp.Goal != nil {
		t.Fatalf("ShowGoal goal = %+v, want nil", resp.Goal)
	}
}

func TestServiceShowGoalReturnsPersistedSessionResolutionFailures(t *testing.T) {
	const sessionID = "64ee658a-138d-47d6-8624-e25aebcb7a5a"
	tests := []struct {
		name    string
		service *Service
		wantIs  error
	}{
		{
			name:    "resolver required",
			service: NewService(nil, nil),
		},
		{
			name: "resolver failure",
			service: NewService(nil, nil).
				WithPersistedSessionResolver(newRuntimeControlTestPersistence()),
			wantIs: session.ErrSessionNotFound,
		},
		{
			name: "metadata required",
			service: NewService(nil, nil).
				WithPersistedSessionResolver(missingMetadataPersistedSessionResolver{}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := tt.service.ShowGoal(context.Background(), &runtimepb.GoalShowRequest{SessionId: requestfixture.Selector(t, sessionID)})
			if err == nil {
				t.Fatal("ShowGoal error = nil, want failure")
			}
			if tt.wantIs != nil && !errors.Is(err, tt.wantIs) {
				t.Fatalf("ShowGoal error = %v, want wrapping %v", err, tt.wantIs)
			}
			if resp != nil {
				t.Fatalf("ShowGoal result = %+v, want nil on failure", resp)
			}
		})
	}
}

func TestServiceSetGoalPersistsBeforeReminderBoundary(t *testing.T) {
	client := newRestartableRuntimeControlClient()
	defer client.releaseFirst()
	defer client.releaseSecond()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	_, err := engine.ApplyGoal(t.Context(), runtime.CurrentGoalSet{Objective: "committed before active step", Actor: session.GoalActorUser}, runtime.GoalPreserveRuntime)
	if err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	submission, err := service.SubmitUserTurn(
		context.Background(),
		runtimeControlUserTurnRequest(store, "turn-1", "work"),
	)
	if err != nil {
		t.Fatalf("SubmitUserTurn: %v", err)
	}
	if submission.GetQueued() == nil || submission.GetQueued().GetQueueItemId() == "" {
		t.Fatalf("SubmitUserTurn response = %+v, want queued acceptance", submission)
	}
	select {
	case <-client.call1Started:
	}

	type goalResult struct {
		response *runtimepb.GoalMutationSuccess
		err      error
	}
	before := runtimeControlGoalDeveloperMessages(t, store)
	goalDone := make(chan goalResult, 1)
	go func() {
		response, goalErr := runtimeControlSetGoal(
			context.Background(),
			service,
			store.Meta().SessionID,
			"accepted pending goal",
			string(session.GoalActorUser),
			nil,
		)
		goalDone <- goalResult{response: response, err: goalErr}
	}()
	var accepted *runtimepb.GoalMutationSuccess
	result := <-goalDone
	if result.err != nil {
		t.Fatalf("SetGoal queued mutation: %v", result.err)
	}
	accepted = result.response
	if err := protoapi.Validate(accepted); err != nil {
		t.Fatalf("SetGoal returned invalid persisted goal: %v", err)
	}
	if accepted.Kind != runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_GOAL ||
		accepted.Goal == nil ||
		accepted.Goal.Objective != "accepted pending goal" ||
		accepted.Goal.Status != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE {
		t.Fatalf("SetGoal accepted response = %+v, want active pending goal", accepted)
	}
	beforeDrain, err := service.ShowGoal(context.Background(), &runtimepb.GoalShowRequest{SessionId: requestfixture.Selector(t, store.Meta().SessionID)})
	if err != nil {
		t.Fatalf("ShowGoal before drain: %v", err)
	}
	if beforeDrain.Goal == nil || !proto.Equal(beforeDrain.Goal, accepted.Goal) {
		t.Fatalf("ShowGoal before drain = %+v, want committed goal %+v", beforeDrain.Goal, accepted.Goal)
	}
	if after := runtimeControlGoalDeveloperMessages(t, store); len(after) != len(before) {
		t.Fatalf("Goal reminders before boundary = %d, want %d", len(after), len(before))
	}
	client.releaseFirst()
	select {
	case <-client.call2Started:
	}
	if after := runtimeControlGoalDeveloperMessages(t, store); len(after) <= len(before) {
		t.Fatal("Goal reminder missing after Step boundary")
	}

	afterDrain, err := service.ShowGoal(context.Background(), &runtimepb.GoalShowRequest{SessionId: requestfixture.Selector(t, store.Meta().SessionID)})
	if err != nil {
		t.Fatalf("ShowGoal after drain: %v", err)
	}
	if afterDrain.Goal == nil ||
		afterDrain.Goal.Objective != accepted.Goal.Objective ||
		afterDrain.Goal.Status != accepted.Goal.Status {
		t.Fatalf("ShowGoal after drain = %+v, want committed accepted goal %+v", afterDrain.Goal, accepted.Goal)
	}
	if err := engine.Interrupt(); err != nil {
		t.Fatalf("Interrupt Goal loop: %v", err)
	}
	client.releaseSecond()
}

func TestServiceGoalStatusAndClearPersistBeforeReminderBoundary(t *testing.T) {
	for _, operation := range []string{"pause", "resume", "complete", "clear"} {
		t.Run(operation, func(t *testing.T) {
			client := newRestartableRuntimeControlClient()
			defer client.releaseFirst()
			defer client.releaseSecond()
			store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
			if _, err := engine.ApplyGoal(t.Context(), runtime.CurrentGoalSet{Objective: "persist status immediately", Actor: session.GoalActorUser}, runtime.GoalPreserveRuntime); err != nil {
				t.Fatal(err)
			}
			if operation == "resume" {
				if _, err := engine.ApplyGoal(t.Context(), runtime.CurrentGoalStatus{Status: session.GoalStatusPaused, Actor: session.GoalActorUser}, runtime.GoalPreserveRuntime); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := service.SubmitUserTurn(t.Context(), runtimeControlUserTurnRequest(store, "turn-1", "work")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-client.call1Started:
			}
			before := runtimeControlGoalDeveloperMessages(t, store)
			ctx := t.Context()
			request := &runtimepb.GoalMutationRequest{SessionId: requestfixture.Selector(t, store.Meta().SessionID), Actor: "user"}
			var response *runtimepb.GoalMutationSuccess
			var err error
			var want runtimepb.GoalStatus
			switch operation {
			case "pause":
				response, err = service.PauseGoal(ctx, request)
				want = runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_PAUSED
			case "resume":
				response, err = service.ResumeGoal(ctx, request)
				want = runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE
			case "complete":
				response, err = service.CompleteGoal(ctx, request)
				want = runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_COMPLETE
			case "clear":
				response, err = service.ClearGoal(ctx, &runtimepb.GoalClearRequest{SessionId: request.SessionId, Actor: request.Actor})
			}
			if err != nil {
				t.Fatalf("Goal mutation while provider blocked: %v", err)
			}
			if err := protoapi.Validate(response); err != nil {
				t.Fatalf("Goal response: %v", err)
			}
			shown, err := service.ShowGoal(t.Context(), &runtimepb.GoalShowRequest{SessionId: request.SessionId})
			if err != nil {
				t.Fatal(err)
			}
			if operation == "clear" {
				if response.Kind != runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_CLEAR ||
					response.Goal != nil ||
					shown.Goal != nil {
					t.Fatalf("clear response = %+v, persisted = %+v", response, shown.Goal)
				}
			} else if response.Kind != runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_GOAL ||
				response.Goal == nil ||
				shown.Goal == nil ||
				response.Goal.Status != want ||
				!proto.Equal(shown.Goal, response.Goal) {
				t.Fatalf("response = %+v, persisted = %+v, want status %s", response, shown.Goal, want)
			}
			if after := runtimeControlGoalDeveloperMessages(t, store); len(after) != len(before) {
				t.Fatal("Goal mutation emitted a reminder before the Step boundary")
			}
			client.releaseFirst()
			if operation == "resume" {
				select {
				case <-client.call2Started:
				}
				if err := engine.Interrupt(); err != nil {
					t.Fatal(err)
				}
				client.releaseSecond()
			}
			waitForRuntimeControlIdle(t, engine)
			if after := runtimeControlGoalDeveloperMessages(t, store); len(after) <= len(before) {
				t.Fatal("Goal reminder missing after Step boundary")
			}
		})
	}
}

func TestServiceExactAgentGoalPersistsAndTransitionsWithinSameStep(t *testing.T) {
	client := newRestartableRuntimeControlClient()
	defer client.releaseFirst()
	defer client.releaseSecond()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	if _, err := service.SubmitUserTurn(t.Context(), runtimeControlUserTurnRequest(store, "turn-1", "work")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.call1Started:
	}
	active := engine.ActiveRun()
	if active == nil {
		t.Fatal("active execution missing")
	}
	response, err := runtimeControlSetAgentGoal(
		t.Context(),
		service,
		store.Meta().SessionID,
		"same-step goal",
		&active.StepID,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := protoapi.Validate(response); err != nil {
		t.Fatalf("exact-agent SetGoal returned invalid persisted identity: %v", err)
	}
	shown, err := service.ShowGoal(t.Context(), &runtimepb.GoalShowRequest{SessionId: requestfixture.Selector(t, store.Meta().SessionID)})
	if err != nil {
		t.Fatal(err)
	}
	if response.Goal == nil || shown.Goal == nil || !proto.Equal(response.Goal, shown.Goal) {
		t.Fatalf("set response = %+v, persisted = %+v", response, shown.Goal)
	}
	complete, err := service.CompleteGoal(t.Context(), &runtimepb.GoalMutationRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID), Actor: "agent", StepId: &active.StepID,
	})
	if err != nil {
		t.Fatalf("complete same-step goal: %v", err)
	}
	if err := protoapi.Validate(complete); err != nil {
		t.Fatal(err)
	}
	if complete.Goal == nil ||
		complete.Goal.Id != response.Goal.Id ||
		complete.Goal.Status != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_COMPLETE {
		t.Fatalf("same-step complete = %+v", complete)
	}
	replacement, err := runtimeControlSetAgentGoal(
		t.Context(),
		service,
		store.Meta().SessionID,
		"same-step goal",
		&active.StepID,
	)
	if err != nil {
		t.Fatalf("replace completed same-step goal: %v", err)
	}
	if err := protoapi.Validate(replacement); err != nil {
		t.Fatal(err)
	}
	if replacement.Goal == nil || replacement.Goal.Id == response.Goal.Id {
		t.Fatalf("replacement goal = %+v, prior = %+v", replacement, response)
	}
	for _, stale := range []*runtimepb.GoalMutationRequest{
		{SessionId: requestfixture.Selector(t, store.Meta().SessionID), Actor: "agent", StepId: textutil.OptionalExactString("2b424eef-6003-4c99-a2ae-7315e1508c39")},
	} {
		if _, err := service.CompleteGoal(t.Context(), stale); !errors.Is(err, runtime.ErrAgentGoalStepInactive) {
			t.Fatalf("stale exact Goal mutation = %v, want inactive Step", err)
		}
	}
	shown, err = service.ShowGoal(t.Context(), &runtimepb.GoalShowRequest{SessionId: requestfixture.Selector(t, store.Meta().SessionID)})
	if err != nil {
		t.Fatal(err)
	}
	if shown.Goal == nil || !proto.Equal(shown.Goal, replacement.Goal) {
		t.Fatalf("stale request changed persisted goal: %+v", shown.Goal)
	}
	if messages := runtimeControlGoalDeveloperMessages(t, store); len(messages) != 0 {
		t.Fatalf("same-step goal notices = %d, want none before boundary", len(messages))
	}
	client.releaseFirst()
	select {
	case <-client.call2Started:
	}
	if err := engine.Interrupt(); err != nil {
		t.Fatal(err)
	}
	client.releaseSecond()
	waitForRuntimeControlIdle(t, engine)
	if messages := runtimeControlGoalDeveloperMessages(t, store); len(messages) != 3 {
		t.Fatalf("goal notices after boundary = %d, want set, complete, set", len(messages))
	}
	if _, err := service.CompleteGoal(t.Context(), &runtimepb.GoalMutationRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID), Actor: "agent", StepId: &active.StepID,
	}); !errors.Is(err, runtime.ErrAgentGoalStepInactive) {
		t.Fatalf("retired exact Goal mutation = %v, want inactive Step", err)
	}
}

func TestServiceExactAgentGoalRejectsPriorStepDuringNextExecution(t *testing.T) {
	client := newRestartableRuntimeControlClient()
	defer client.releaseFirst()
	defer client.releaseSecond()
	store, engine, service := newRuntimeControlTestService(
		t,
		client,
		nil,
		runtime.Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}},
	)
	if _, err := engine.ApplyGoal(t.Context(), runtime.CurrentGoalSet{Objective: "preserve existing goal", Actor: session.GoalActorUser}, runtime.GoalPreserveRuntime); err != nil {
		t.Fatalf("seed Goal: %v", err)
	}

	if _, err := service.SubmitUserTurn(
		t.Context(),
		runtimeControlUserTurnRequest(store, "turn-1", "work"),
	); err != nil {
		t.Fatalf("submit first execution: %v", err)
	}
	select {
	case <-client.call1Started:
	case <-time.After(3 * time.Second):
		t.Fatal("first execution model Step did not start")
	}
	first := engine.ActiveRun()
	if first == nil {
		t.Fatal("first execution missing")
	}
	previousStepID := first.StepID
	if err := engine.Interrupt(); err != nil {
		t.Fatalf("interrupt first execution: %v", err)
	}
	client.releaseFirst()
	waitForRuntimeControlIdle(t, engine)

	if _, err := service.SubmitUserTurn(
		t.Context(),
		runtimeControlUserTurnRequest(store, "turn-2", "work"),
	); err != nil {
		t.Fatalf("submit second execution: %v", err)
	}
	select {
	case <-client.call2Started:
	case <-time.After(3 * time.Second):
		t.Fatal("second execution model Step did not start")
	}
	current := engine.ActiveRun()
	if current == nil || current.StepID == previousStepID {
		t.Fatalf("next execution Step = %+v, want a new Step after %q", current, previousStepID)
	}
	if _, err := runtimeControlSetAgentGoal(
		t.Context(),
		service,
		store.Meta().SessionID,
		"stale Goal mutation",
		&previousStepID,
	); !errors.Is(err, runtime.ErrAgentGoalStepInactive) {
		t.Fatalf("prior execution Goal mutation = %v, want inactive Step", err)
	}
	shown, err := service.ShowGoal(t.Context(), &runtimepb.GoalShowRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID),
	})
	if err != nil {
		t.Fatalf("show Goal after stale mutation: %v", err)
	}
	if shown.Goal == nil || shown.Goal.Objective != "preserve existing goal" {
		t.Fatalf("stale mutation changed Goal: %+v", shown.Goal)
	}
	completed, err := service.CompleteGoal(t.Context(), &runtimepb.GoalMutationRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID),
		Actor:     string(session.GoalActorAgent),
		StepId:    &current.StepID,
	})
	if err != nil {
		t.Fatalf("current execution Goal mutation: %v", err)
	}
	if completed.Goal == nil ||
		completed.Goal.Objective != "preserve existing goal" ||
		completed.Goal.Status != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_COMPLETE {
		t.Fatalf("current execution completion = %+v, want completed existing Goal", completed)
	}
	if err := engine.Interrupt(); err != nil {
		t.Fatalf("interrupt second execution: %v", err)
	}
	client.releaseSecond()
	waitForRuntimeControlIdle(t, engine)
}

func TestServiceCommittedGoalStartsLoopAfterCallerDisconnects(t *testing.T) {
	tests := []struct {
		name      string
		prepare   func(*testing.T, *runtime.Engine)
		mutate    func(context.Context, *Service, string) error
		committed func(*runtimepb.Goal) bool
	}{
		{
			name: "set",
			mutate: func(ctx context.Context, service *Service, sessionID string) error {
				_, err := runtimeControlSetGoal(
					ctx,
					service,
					sessionID,
					"accepted after disconnect",
					string(session.GoalActorUser),
					nil,
				)
				return err
			},
			committed: func(goal *runtimepb.Goal) bool {
				return goal != nil && goal.Objective == "accepted after disconnect"
			},
		},
		{
			name: "resume",
			prepare: func(t *testing.T, engine *runtime.Engine) {
				if _, err := engine.ApplyGoal(t.Context(), runtime.CurrentGoalSet{Objective: "resume after disconnect", Actor: session.GoalActorUser}, runtime.GoalPreserveRuntime); err != nil {
					t.Fatalf("prepare Goal: %v", err)
				}
				if _, err := engine.ApplyGoal(t.Context(), runtime.CurrentGoalStatus{Status: session.GoalStatusPaused, Actor: session.GoalActorUser}, runtime.GoalPreserveRuntime); err != nil {
					t.Fatalf("pause Goal: %v", err)
				}
			},
			mutate: func(ctx context.Context, service *Service, sessionID string) error {
				_, err := service.ResumeGoal(ctx, &runtimepb.GoalMutationRequest{
					SessionId: requestfixture.Selector(t, sessionID),
					Actor:     string(session.GoalActorUser),
				})
				return err
			},
			committed: func(goal *runtimepb.Goal) bool {
				return goal != nil && goal.Status == runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := newRestartableRuntimeControlClient()
			defer client.releaseFirst()
			defer client.releaseSecond()
			store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
			if test.prepare != nil {
				test.prepare(t, engine)
			}
			submission, err := service.SubmitUserTurn(
				t.Context(),
				runtimeControlUserTurnRequest(store, "turn-1", "work"),
			)
			if err != nil {
				t.Fatalf("SubmitUserTurn: %v", err)
			}
			if submission.GetQueued().GetQueueItemId() == "" {
				t.Fatalf("SubmitUserTurn response = %+v, want queued acceptance", submission)
			}
			select {
			case <-client.call1Started:
			}

			caller, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- test.mutate(caller, service, store.Meta().SessionID)
			}()
			if goalErr := <-done; goalErr != nil {
				t.Fatalf("Goal mutation: %v", goalErr)
			}
			cancel()
			response, showErr := service.ShowGoal(t.Context(), &runtimepb.GoalShowRequest{SessionId: requestfixture.Selector(t, store.Meta().SessionID)})
			if showErr != nil {
				t.Fatalf("ShowGoal after caller cancellation: %v", showErr)
			}
			if !test.committed(response.Goal) {
				t.Fatalf("Goal not committed before boundary: %+v", response.Goal)
			}
			client.releaseFirst()
			select {
			case <-client.call2Started:
			}
			if err := engine.Interrupt(); err != nil {
				t.Fatalf("Interrupt: %v", err)
			}
			client.releaseSecond()
			waitForRuntimeControlIdle(t, engine)
		})
	}
}

func TestServiceReportOperatorFeedbackCallerCancellationStopsOnlyWait(t *testing.T) {
	synctest.Test(t, testServiceReportOperatorFeedbackCallerCancellationStopsOnlyWait)
}

func testServiceReportOperatorFeedbackCallerCancellationStopsOnlyWait(t *testing.T) {
	store, engine, service := newRuntimeControlTestService(t, nil, nil, runtime.Config{})
	stepStarted := make(chan struct{})
	releaseStep := make(chan struct{})
	stepDone := make(chan error, 1)
	go func() {
		stepDone <- engine.RunWhenIdle(t.Context(), runtime.ActiveKindUserTurn, func() error {
			close(stepStarted)
			<-releaseStep
			return nil
		})
	}()
	<-stepStarted

	caller, cancel := context.WithCancel(t.Context())
	appendDone := make(chan error, 1)
	go func() {
		appendDone <- service.ReportOperatorFeedback(caller, &transcriptpb.ReportOperatorFeedbackRequest{
			SessionId: store.Meta().SessionID,
			Kind:      transcriptpb.OperatorFeedbackKind_OPERATOR_FEEDBACK_KIND_COMMAND_INFO,
			NoticeId:  "notice",
			Text:      "accepted after cancellation",
		})
	}()
	synctest.Wait()
	select {
	case err := <-appendDone:
		t.Fatalf("append completed before the active Step boundary: %v", err)
	default:
	}
	if !engine.HasPendingRuntimeOperations() {
		t.Fatal("append did not enter the Runtime FIFO")
	}
	cancel()
	if err := <-appendDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled append wait error = %v, want canceled", err)
	}

	close(releaseStep)
	if err := <-stepDone; err != nil {
		t.Fatalf("finish active model step: %v", err)
	}
	synctest.Wait()
	if count := engine.CommittedTranscriptEntryCount(); count != 1 {
		t.Fatalf("accepted append count = %d, want 1 after caller cancellation", count)
	}
}

func TestServiceWorkflowRuntimeAllowsGoalControl(t *testing.T) {
	store, engine, service := newRuntimeControlWorkflowTestService(
		t, nil, nil,
		runtime.Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}},
		runtimeControlExactExecution(t),
	)
	engine.SetQuestionsEnabled(false)
	resp, err := runtimeControlSetGoal(
		context.Background(),
		service,
		store.Meta().SessionID,
		"steer the workflow",
		"user",
		nil,
	)
	if err != nil {
		t.Fatalf("SetGoal in workflow run = %v, want allowed", err)
	}
	if resp.Goal == nil || resp.Goal.Status != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE {
		t.Fatalf("goal response = %+v, want active goal", resp)
	}
	if goal := engine.Goal(); goal == nil || goal.Status != session.GoalStatusActive {
		t.Fatalf("engine goal = %+v, want active", goal)
	}
}

func TestServiceWorkflowAgentStepGoalSetDoesNotBypassStepQueue(t *testing.T) {
	store, engine, service := newRuntimeControlWorkflowTestService(
		t, nil, nil,
		runtime.Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}},
		runtimeControlExactExecution(t),
	)

	_, err := runtimeControlSetGoal(
		context.Background(),
		service,
		store.Meta().SessionID,
		"queued by shell",
		string(session.GoalActorAgent),
		textutil.OptionalExactString("step-from-shell"),
	)
	if err == nil {
		t.Fatal("agent step-scoped workflow goal set mutated directly without an active step")
	}
	if goal := engine.Goal(); goal != nil {
		t.Fatalf("agent step-scoped workflow goal set bypassed queue and mutated goal: %+v", goal)
	}
}

func TestServiceWorkflowSessionGoalMutationAllowed(t *testing.T) {
	store, _, service := newRuntimeControlWorkflowTestService(
		t, nil, nil,
		runtime.Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}},
		runtimeControlExactExecution(t),
	)

	resp, err := runtimeControlSetGoal(
		context.Background(),
		service,
		store.Meta().SessionID,
		"steer despite the held lease",
		"user",
		nil,
	)
	if err != nil {
		t.Fatalf("SetGoal in workflow runtime = %v, want allowed", err)
	}
	if resp.Goal == nil || resp.Goal.Status != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE {
		t.Fatalf("goal response = %+v, want active goal", resp)
	}
}

func TestServiceWorkflowAgentStepGoalCompleteDoesNotBypassStepQueue(t *testing.T) {
	store, engine, service := newRuntimeControlWorkflowTestService(
		t, nil, nil,
		runtime.Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}},
		runtimeControlExactExecution(t),
	)
	sessionID := store.Meta().SessionID
	if _, err := runtimeControlSetGoal(context.Background(), service, sessionID, "workflow goal", "user", nil); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}

	_, err := service.CompleteGoal(context.Background(), &runtimepb.GoalMutationRequest{
		SessionId: requestfixture.Selector(t, sessionID),
		Actor:     string(session.GoalActorAgent),
		StepId:    textutil.OptionalExactString("step-from-shell"),
	})
	if err == nil {
		t.Fatal("agent step-scoped workflow goal complete mutated directly without an active step")
	}
	if goal := engine.Goal(); goal == nil || goal.Status != session.GoalStatusActive {
		t.Fatalf("agent step-scoped workflow goal complete bypassed queue; goal = %+v, want active", goal)
	}
}

func TestServiceWorkflowRuntimeAllowsGoalStatusTransitions(t *testing.T) {
	store, engine, service := newRuntimeControlWorkflowTestService(
		t, nil, nil,
		runtime.Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}},
		runtimeControlExactExecution(t),
	)
	sessionID := store.Meta().SessionID
	if _, err := runtimeControlSetGoal(context.Background(), service, sessionID, "workflow goal", "user", nil); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if _, err := service.PauseGoal(context.Background(), &runtimepb.GoalMutationRequest{SessionId: requestfixture.Selector(t, sessionID), Actor: "user"}); err != nil {
		t.Fatalf("PauseGoal: %v", err)
	}
	if goal := engine.Goal(); goal == nil || goal.Status != session.GoalStatusPaused {
		t.Fatalf("goal after pause = %+v, want paused", goal)
	}
	engine.SetQuestionsEnabled(false)
	if _, err := service.ResumeGoal(context.Background(), &runtimepb.GoalMutationRequest{SessionId: requestfixture.Selector(t, sessionID), Actor: "user"}); err != nil {
		t.Fatalf("ResumeGoal: %v", err)
	}
	if goal := engine.Goal(); goal == nil || goal.Status != session.GoalStatusActive {
		t.Fatalf("goal after resume = %+v, want active", goal)
	}
	if _, err := service.CompleteGoal(context.Background(), &runtimepb.GoalMutationRequest{SessionId: requestfixture.Selector(t, sessionID), Actor: "user"}); err != nil {
		t.Fatalf("CompleteGoal: %v", err)
	}
	if goal := engine.Goal(); goal == nil || goal.Status != session.GoalStatusComplete {
		t.Fatalf("goal after complete = %+v, want complete", goal)
	}
}

func TestServiceSetGoalPropagatesGoalLoopStartError(t *testing.T) {
	store, _, service := newRuntimeControlTestService(t, nil, nil, runtime.Config{})

	_, err := runtimeControlSetGoal(
		context.Background(),
		service,
		store.Meta().SessionID,
		"ship goal mode",
		"user",
		nil,
	)
	if !errors.Is(err, runtime.ErrGoalRequiresAskQuestion) {
		t.Fatalf("SetGoal error = %v, want ErrGoalRequiresAskQuestion", err)
	}
	if goal := store.Meta().Goal; goal != nil {
		t.Fatalf("goal persisted after failed preflight: %+v", goal)
	}
	events, readErr := sessiontest.CollectRecords(store)
	if readErr != nil {
		t.Fatalf("ReadEvents: %v", readErr)
	}
	if len(events) != 0 {
		t.Fatalf("events persisted after failed preflight: %+v", events)
	}
}

func TestServiceResumeGoalPreflightFailureDoesNotMutateOrEmit(t *testing.T) {
	client := newRestartableRuntimeControlClient()
	defer client.releaseFirst()
	defer client.releaseSecond()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{})
	if _, err := service.SubmitUserTurn(t.Context(), runtimeControlUserTurnRequest(store, "turn-1", "work")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.call1Started:
	}
	if _, err := engine.ApplyGoal(t.Context(), runtime.CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, runtime.GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if _, err := engine.ApplyGoal(context.Background(), runtime.CurrentGoalStatus{Status: session.GoalStatusPaused, Actor: session.GoalActorUser}, runtime.GoalPreserveRuntime); err != nil {
		t.Fatalf("pause goal: %v", err)
	}
	_, err := service.ResumeGoal(context.Background(), &runtimepb.GoalMutationRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID),
		Actor:     "user",
	})
	if !errors.Is(err, runtime.ErrGoalRequiresAskQuestion) {
		t.Fatalf("ResumeGoal error = %v, want ErrGoalRequiresAskQuestion", err)
	}
	if goal := store.Meta().Goal; goal == nil || goal.Status != session.GoalStatusPaused {
		t.Fatalf("goal after failed resume preflight = %+v, want paused", goal)
	}
	client.releaseFirst()
	waitForRuntimeControlIdle(t, engine)
	if messages := runtimeControlGoalDeveloperMessages(t, store); len(messages) != 2 {
		t.Fatalf("Goal notices = %d, want set and pause only", len(messages))
	}
}

func TestServiceCompleteGoalAlreadyCompleteDoesNotDuplicateAudit(t *testing.T) {
	client := newRestartableRuntimeControlClient()
	defer client.releaseFirst()
	defer client.releaseSecond()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	if _, err := service.SubmitUserTurn(t.Context(), runtimeControlUserTurnRequest(store, "turn-1", "work")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.call1Started:
	}
	active := engine.ActiveRun()
	if active == nil {
		t.Fatal("active execution missing")
	}
	if _, err := engine.ApplyGoal(t.Context(), runtime.CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, runtime.GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if _, err := service.CompleteGoal(context.Background(), &runtimepb.GoalMutationRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID),
		Actor:     "agent",
		StepId:    &active.StepID,
	}); err != nil {
		t.Fatalf("CompleteGoal first: %v", err)
	}
	before, err := service.ShowGoal(t.Context(), &runtimepb.GoalShowRequest{SessionId: requestfixture.Selector(t, store.Meta().SessionID)})
	if err != nil {
		t.Fatalf("ReadEvents before: %v", err)
	}
	after, err := service.CompleteGoal(context.Background(), &runtimepb.GoalMutationRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID),
		Actor:     "agent",
		StepId:    &active.StepID,
	})
	if err != nil {
		t.Fatalf("CompleteGoal second: %v", err)
	}
	if before.Goal == nil || after.Goal == nil || !proto.Equal(before.Goal, after.Goal) {
		t.Fatalf("duplicate complete changed goal: before %+v, after %+v", before.Goal, after)
	}
	client.releaseFirst()
	waitForRuntimeControlIdle(t, engine)
	if messages := runtimeControlGoalDeveloperMessages(t, store); len(messages) != 2 {
		t.Fatalf("Goal notices = %d, want set and one complete", len(messages))
	}
}

func TestServiceResumeActiveRunningGoalIsNoOp(t *testing.T) {
	client := newRestartableRuntimeControlClient()
	defer client.releaseFirst()
	defer client.releaseSecond()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	goal, err := engine.ApplyGoal(t.Context(), runtime.CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, runtime.GoalPreserveRuntime)
	if err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if err := engine.StartGoalLoop(); err != nil {
		t.Fatalf("StartGoalLoop: %v", err)
	}
	select {
	case <-client.call1Started:
	}
	before := runtimeControlGoalDeveloperMessages(t, store)
	type resumeResult struct {
		response *runtimepb.GoalMutationSuccess
		err      error
	}
	resumeDone := make(chan resumeResult, 1)
	go func() {
		response, resumeErr := service.ResumeGoal(context.Background(), &runtimepb.GoalMutationRequest{
			SessionId: requestfixture.Selector(t, store.Meta().SessionID),
			Actor:     "user",
		})
		resumeDone <- resumeResult{response: response, err: resumeErr}
	}()
	var result resumeResult
	select {
	case result = <-resumeDone:
	}
	if result.err != nil {
		t.Fatalf("ResumeGoal: %v", result.err)
	}
	resp := result.response
	if resp.Goal == nil || resp.Goal.Id != goal.ID || resp.Goal.Status != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE {
		t.Fatalf("resume active response = %+v, want existing active goal", resp)
	}
	if err := protoapi.Validate(resp); err != nil {
		t.Fatalf("ResumeGoal response: %v", err)
	}
	if after := runtimeControlGoalDeveloperMessages(t, store); len(after) != len(before) {
		t.Fatal("ResumeGoal emitted a reminder before the Step boundary")
	}
	client.releaseFirst()
	select {
	case <-client.call2Started:
	}
	after := runtimeControlGoalDeveloperMessages(t, store)
	if len(after) != len(before)+1 {
		t.Fatalf("running Goal boundary appended %d Goal notices, want one continuation reminder", len(after)-len(before))
	}
	if err := engine.Interrupt(); err != nil {
		t.Fatalf("Interrupt Goal loop: %v", err)
	}
	client.releaseSecond()
	waitForRuntimeControlIdle(t, engine)
	if _, err := engine.ApplyGoal(context.Background(), runtime.CurrentGoalStatus{Status: session.GoalStatusComplete, Actor: session.GoalActorSystem}, runtime.GoalPreserveRuntime); err != nil {
		t.Fatalf("complete Goal cleanup: %v", err)
	}
}

func TestServiceResumeOwnerlessActiveGoalRestartsLoopWithReminder(t *testing.T) {
	client := newCancelObservingRuntimeControlClient()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	goal, err := engine.ApplyGoal(t.Context(), runtime.CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, runtime.GoalPreserveRuntime)
	if err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	resp, err := service.ResumeGoal(context.Background(), &runtimepb.GoalMutationRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID),
		Actor:     "user",
	})
	if err != nil {
		t.Fatalf("ResumeGoal: %v", err)
	}
	if resp.Goal == nil || resp.Goal.Id != goal.ID || resp.Goal.Status != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE {
		t.Fatalf("resume ownerless active response = %+v, want existing active goal", resp)
	}
	select {
	case <-client.started:
	}
	defer func() {
		_ = engine.Interrupt()
		close(client.release)
		waitForRuntimeControlIdle(t, engine)
		_, _ = engine.ApplyGoal(context.Background(), runtime.CurrentGoalStatus{Status: session.GoalStatusComplete, Actor: session.GoalActorSystem}, runtime.GoalPreserveRuntime)
	}()
	messages := runtimeControlGoalDeveloperMessages(t, store)
	if len(messages) != 2 {
		t.Fatalf("goal developer messages after resume = %d, want set+resume", len(messages))
	}
}

func TestServiceResumeGoalDuringInterruptSchedulesRestartWithReminder(t *testing.T) {
	client := newRestartableRuntimeControlClient()
	defer func() {
		client.releaseFirst()
		client.releaseSecond()
	}()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	goal, err := engine.ApplyGoal(t.Context(), runtime.CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, runtime.GoalPreserveRuntime)
	if err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if err := engine.StartGoalLoop(); err != nil {
		t.Fatalf("StartGoalLoop: %v", err)
	}
	select {
	case <-client.call1Started:
	}
	if err := engine.Interrupt(); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}

	type resumeResult struct {
		response *runtimepb.GoalMutationSuccess
		err      error
	}
	resumeDone := make(chan resumeResult, 1)
	go func() {
		response, resumeErr := service.ResumeGoal(context.Background(), &runtimepb.GoalMutationRequest{
			SessionId: requestfixture.Selector(t, store.Meta().SessionID),
			Actor:     "user",
		})
		resumeDone <- resumeResult{response: response, err: resumeErr}
	}()
	var result resumeResult
	select {
	case result = <-resumeDone:
	}
	if result.err != nil {
		t.Fatalf("ResumeGoal: %v", result.err)
	}
	resp := result.response
	if resp.Goal == nil || resp.Goal.Id != goal.ID || resp.Goal.Status != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE {
		t.Fatalf("resume suspending active response = %+v, want existing active goal", resp)
	}
	if err := protoapi.Validate(resp); err != nil {
		t.Fatalf("ResumeGoal response: %v", err)
	}
	if messages := runtimeControlGoalDeveloperMessages(t, store); len(messages) != 1 {
		t.Fatalf("Goal notices before interrupted Step retirement = %d, want set only", len(messages))
	}
	client.releaseFirst()
	select {
	case <-client.call2Started:
	}
	messages := runtimeControlGoalDeveloperMessages(t, store)
	if len(messages) != 2 {
		t.Fatalf("goal developer messages after interrupted turn drain = %d, want set+resume", len(messages))
	}
	if err := engine.Interrupt(); err != nil {
		t.Fatalf("Interrupt resumed Goal loop: %v", err)
	}
	client.releaseSecond()
	waitForRuntimeControlIdle(t, engine)
	if _, err := engine.ApplyGoal(context.Background(), runtime.CurrentGoalStatus{Status: session.GoalStatusComplete, Actor: session.GoalActorSystem}, runtime.GoalPreserveRuntime); err != nil {
		t.Fatalf("complete Goal cleanup: %v", err)
	}
}

func TestServiceSubmitUserTurnPromptCommandUsesExpandedExecutionAndCanonicalHistory(t *testing.T) {
	client := finalResponseRuntimeControlClient()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{})
	resolver := &runtimeControlPromptCommandResolver{content: "expanded current body"}
	service.WithPromptCommandResolver(resolver)
	req := &runtimepb.SubmitUserTurnRequest{QueueItemId: runtimeids.NewQueueItemID().String(), SessionId: store.Meta().SessionID,
		Input: &runtimepb.UserTurnInput{Input: &runtimepb.UserTurnInput_PromptCommand{PromptCommand: &runtimepb.PromptCommandInput{Name: runtimeinput.PromptCommandReviewName, Arguments: "src/internal"}}},
	}
	resp, err := service.SubmitUserTurn(context.Background(), req)
	if err != nil {
		t.Fatalf("SubmitUserTurn: %v", err)
	}
	if resp.GetQueued() == nil || resp.GetQueued().GetQueueItemId() == "" {
		t.Fatalf("SubmitUserTurn response = %+v, want queued acceptance", resp)
	}
	waitForRuntimeControlAssistantFinal(t, engine, "done")
	if calls := resolver.calls.Load(); calls != 1 {
		t.Fatalf("resolver calls = %d, want 1", calls)
	}
	if got := countUserMessagesWithContent(t, store, "expanded current body"); got != 1 {
		t.Fatalf("expanded user message count = %d, want 1", got)
	}
	if got := countPromptHistoryEvents(t, store, "/review src/internal"); got != 1 {
		t.Fatalf("canonical history count = %d, want 1", got)
	}
	if got := countPromptHistoryEvents(t, store, "expanded current body"); got != 0 {
		t.Fatalf("expanded body history count = %d, want 0", got)
	}
}

func TestServiceAdmitManualCompactionAcceptsEligibleIdleRuntime(t *testing.T) {
	client := &runtimeControlFakeClient{
		responses: []llm.Response{{
			Assistant: llm.Message{
				Role:    llm.RoleAssistant,
				Content: textutil.Value("seeded"),
				Phase:   textutil.Value(llm.MessagePhaseFinal),
			},
			Usage: llm.Usage{WindowTokens: 200000},
		}},
		compactionResponses: []llm.CompactionResponse{{
			OutputItems: []llm.ResponseItem{llm.ResponseItem{
				Type:             llm.ResponseItemTypeCompaction,
				EncryptedContent: textutil.Value("checkpoint"),
			}},
			Usage: llm.Usage{WindowTokens: 200000},
		}},
	}
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{
		Model:                        "gpt-6-sol",
		ProviderCapabilitiesOverride: &runtimeControlOpenAICapabilities,
	})
	if _, err := service.SubmitUserTurn(
		t.Context(),
		runtimeControlUserTurnRequest(store, "seed-manual-compaction", "seed"),
	); err != nil {
		t.Fatalf("seed user turn: %v", err)
	}
	waitForRuntimeControlAssistantFinal(t, engine, "seeded")
	waitForRuntimeControlIdle(t, engine)

	accepted, err := service.AdmitManualCompaction(t.Context(), &runtimepb.CompactContextRequest{
		SessionId: store.Meta().SessionID,
		Admission: &runtimepb.ManualCompactionAdmission{},
	})
	if err != nil {
		t.Fatalf("AdmitManualCompaction: %v", err)
	}
	if !accepted {
		t.Fatal("eligible idle manual compaction was not accepted")
	}
}

func TestServiceAdmitManualCompactionQueuesBehindActiveAgentStep(t *testing.T) {
	client := &blockingRuntimeControlClient{started: make(chan struct{})}
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{
		Model: "gpt-6-sol",
	})
	if _, err := service.SubmitUserTurn(
		t.Context(),
		runtimeControlUserTurnRequest(store, "active-manual-compaction", "keep working"),
	); err != nil {
		t.Fatalf("start user turn: %v", err)
	}
	<-client.started

	accepted, err := service.AdmitManualCompaction(t.Context(), &runtimepb.CompactContextRequest{
		SessionId: store.Meta().SessionID,
		Admission: &runtimepb.ManualCompactionAdmission{},
	})
	if err != nil {
		t.Fatalf("AdmitManualCompaction: %v", err)
	}
	if !accepted {
		t.Fatal("manual compaction behind an active Agent Step was not accepted")
	}
	pending, err := engine.PendingWorkSnapshot()
	if err != nil {
		t.Fatalf("Pending Work: %v", err)
	}
	compactions := 0
	for _, item := range pending.Items {
		if item.Kind == runtimeinput.PendingWorkItemKindManualCompaction {
			compactions++
		}
	}
	if compactions != 1 {
		t.Fatalf("manual compaction is absent from Pending Work: %+v", pending.Items)
	}
	// Stop the intentionally queued operation before Authority fixture cleanup.
	if err := engine.Close(); err != nil {
		t.Fatalf("close Runtime after verifying pending manual compaction: %v", err)
	}
}

func TestServiceAdmitQueuedPromptCommandUsesExpandedExecutionAndCanonicalPresentation(t *testing.T) {
	client := newCancelObservingRuntimeControlClient()
	statuses := make(chan runtime.QueuedUserMessageStatusEvent, 2)
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{
		OnEvent: func(event runtime.Event) {
			if event.QueuedUserMessageStatus != nil {
				statuses <- *event.QueuedUserMessageStatus
			}
		},
	})
	resolver := &runtimeControlPromptCommandResolver{content: "expanded prompt body"}
	service.WithPromptCommandResolver(resolver)
	request := runtimeControlUserTurnRequest(store, "chat-queue-command", "unused")
	request.Input = &runtimepb.UserTurnInput{Input: &runtimepb.UserTurnInput_PromptCommand{PromptCommand: &runtimepb.PromptCommandInput{Name: runtimeinput.PromptCommandReviewName, Arguments: "src"}}}

	input := protoapi.UserTurnInputFromProto(request.Input)
	prepared, err := service.PrepareUserTurn(t.Context(), request.SessionId, input)
	if err != nil {
		t.Fatal(err)
	}
	prepared.QueueItemID = request.QueueItemId
	result, err := service.AdmitChatUserTurn(t.Context(), request.SessionId, runtimeinput.PendingWorkLaneQueue, prepared)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Accepted || result.QueueItemID.IsZero() {
		t.Fatalf("queue admission = %+v, want accepted Queue Item", result)
	}
	status := waitForRuntimeControlQueuedStatus(t, statuses, result.QueueItemID.String(), runtime.QueuedUserMessageAccepted)
	if status.Text != "/review src" {
		t.Fatalf("accepted Queue presentation = %q, want canonical command", status.Text)
	}
	select {
	case <-client.started:
	}
	if got := countUserMessagesWithContent(t, store, "expanded prompt body"); got != 1 {
		t.Fatalf("expanded user message count = %d, want 1", got)
	}
	if got := countPromptHistoryEvents(t, store, "/review src"); got != 1 {
		t.Fatalf("canonical prompt history count = %d, want 1", got)
	}
	if got := countPromptHistoryEvents(t, store, "expanded prompt body"); got != 0 {
		t.Fatalf("expanded prompt history count = %d, want 0", got)
	}
	if calls := resolver.calls.Load(); calls != 1 {
		t.Fatalf("prompt resolver calls = %d, want 1", calls)
	}
	if err := engine.Interrupt(); err != nil {
		t.Fatalf("Interrupt queued command: %v", err)
	}
	close(client.release)
	waitForRuntimeControlIdle(t, engine)
}

func TestServiceChatAdmissionsPreservePromptHistoryFailureAfterAcceptance(t *testing.T) {
	for _, lane := range []runtimeinput.PendingWorkLane{runtimeinput.PendingWorkLaneSteer, runtimeinput.PendingWorkLaneQueue} {
		t.Run(string(lane), func(t *testing.T) {
			store, engine, service := newRuntimeControlTestService(t, finalResponseRuntimeControlClient(), nil, runtime.Config{})
			historyErr := errors.New("prompt history unavailable")
			runtimeControlPromptHistoryStoresLoad(t, store.Meta().SessionID).SetRecordError(historyErr)

			prepared, err := service.PrepareUserTurn(t.Context(), store.Meta().SessionID, runtimeinput.Text("accepted despite history failure"))
			if err != nil {
				t.Fatal(err)
			}
			prepared.QueueItemID = runtimeids.NewQueueItemID().String()
			result, err := service.AdmitChatUserTurn(t.Context(), store.Meta().SessionID, lane, prepared)
			if err != nil {
				t.Fatalf("%s admission: %v", lane, err)
			}
			if !result.Accepted || result.QueueItemID.IsZero() {
				t.Fatalf("%s result = %+v, want accepted Queue Item", lane, result)
			}
			if !errors.Is(result.PromptHistoryFailure, historyErr) {
				t.Fatalf("prompt-history failure = %v, want %v", result.PromptHistoryFailure, historyErr)
			}
			waitForRuntimeControlAssistantFinal(t, engine, "done")
		})
	}
	t.Run("ordinary Submit keeps its response contract", func(t *testing.T) {
		store, engine, service := newRuntimeControlTestService(t, finalResponseRuntimeControlClient(), nil, runtime.Config{})
		runtimeControlPromptHistoryStoresLoad(t, store.Meta().SessionID).
			SetRecordError(errors.New("prompt history unavailable"))

		response, err := service.SubmitUserTurn(
			t.Context(),
			runtimeControlUserTurnRequest(store, "ordinary-submit-history", "ordinary Submit"),
		)
		if err != nil {
			t.Fatalf("SubmitUserTurn: %v", err)
		}
		if response.GetQueued().GetQueueItemId() == "" {
			t.Fatalf("SubmitUserTurn response = %+v, want accepted Queue Item", response)
		}
		waitForRuntimeControlAssistantFinal(t, engine, "done")
	})
}

func TestServiceSubmitUserTurnPromptResolutionFailureIsNotAcceptedAndRemainsRetryable(t *testing.T) {
	store, engine, service := newRuntimeControlTestService(t, finalResponseRuntimeControlClient(), nil, runtime.Config{})
	resolutionErr := errors.New("prompt command disappeared")
	resolver := &runtimeControlPromptCommandResolver{err: resolutionErr}
	service.WithPromptCommandResolver(resolver)
	req := runtimeControlUserTurnRequest(store, "missing-prompt", "unused")
	req.Input = &runtimepb.UserTurnInput{Input: &runtimepb.UserTurnInput_PromptCommand{PromptCommand: &runtimepb.PromptCommandInput{Name: runtimeinput.PromptCommandReviewName}}}

	if _, err := service.SubmitUserTurn(context.Background(), req); !errors.Is(err, serverapi.ErrRuntimeCommandNotAccepted) || !errors.Is(err, resolutionErr) {
		t.Fatalf("SubmitUserTurn missing prompt command error = %v, want typed not-accepted resolution failure", err)
	}
	req.Input = &runtimepb.UserTurnInput{Input: &runtimepb.UserTurnInput_Text{Text: "retry after resolution failure"}}
	response, err := service.SubmitUserTurn(context.Background(), req)
	if err != nil {
		t.Fatalf("SubmitUserTurn retry after pre-acceptance failure: %v", err)
	}
	if response.GetQueued() == nil || response.GetQueued().GetQueueItemId() == "" {
		t.Fatalf("retry response = %+v, want queued acceptance", response)
	}
	waitForRuntimeControlAssistantFinal(t, engine, "done")
	if got := countUserMessagesWithContent(t, store, "retry after resolution failure"); got != 1 {
		t.Fatalf("retried user message count = %d, want 1", got)
	}
}

func TestServiceSubmitUserTurnRecordsCommittedAtFlushBeforeAssistantCompletion(t *testing.T) {
	client := newCancelObservingRuntimeControlClient()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{})
	req := &runtimepb.SubmitUserTurnRequest{QueueItemId: runtimeids.NewQueueItemID().String(), SessionId: store.Meta().SessionID,
		Input: &runtimepb.UserTurnInput{Input: &runtimepb.UserTurnInput_Text{Text: "flush before model completes"}},
	}
	response, err := service.SubmitUserTurn(context.Background(), req)
	if err != nil {
		t.Fatalf("SubmitUserTurn: %v", err)
	}
	if response.GetQueued() == nil || response.GetQueued().GetQueueItemId() == "" {
		t.Fatalf("SubmitUserTurn response = %+v, want queued acceptance", response)
	}
	select {
	case <-client.started:
	}
	if got := countUserMessagesWithContent(t, store, "flush before model completes"); got != 1 {
		t.Fatalf("committed user message count before assistant completion = %d, want 1", got)
	}
	if _, err := service.LiveStop(context.Background(), &runtimepb.LiveStopRequest{
		SessionId: requestfixture.Selector(t, req.SessionId),
	}); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	select {
	case <-client.ctxCanceled:
	}
	close(client.release)
	waitForRuntimeControlIdle(t, engine)
}

func TestServiceInterruptForegroundShellAllowsNextTurn(t *testing.T) {
	client := &runtimeControlFakeClient{responses: []llm.Response{{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("next turn completed"), Phase: textutil.Value(llm.MessagePhaseFinal)},
		Usage:     llm.Usage{WindowTokens: 200000},
	}}}
	store, engine, service := newRuntimeControlTestService(t, client,
		newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeShellHandler{}}), runtime.Config{})
	id, err := runtimeids.ParseSessionID(store.Meta().SessionID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.AdmitChatShellInput(t.Context(), id, runtimeids.NewQueueItemID(), runtimeinput.ShellCommand{Command: "touch shell-started; sleep 120"}, runtimeinput.PendingWorkLaneSteer)
	if err != nil {
		t.Fatal(err)
	}
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), time.Millisecond, func() bool {
		_, err := os.Stat(filepath.Join(store.Meta().WorkspaceRoot, "shell-started"))
		return err == nil
	}, "foreground Shell process did not start")
	if _, err := service.LiveStop(t.Context(), &runtimepb.LiveStopRequest{SessionId: requestfixture.Selector(t, store.Meta().SessionID)}); err != nil {
		t.Fatal(err)
	}
	if err := engine.WaitForScheduledQueuedUserWork(t.Context()); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	waitForRuntimeControlIdle(t, engine)
	if _, err := service.SubmitUserTurn(t.Context(), runtimeControlUserTurnRequest(store, "after-shell", "continue")); err != nil {
		t.Fatal(err)
	}
	waitForRuntimeControlAssistantFinal(t, engine, "next turn completed")
}

func TestServiceSubmitUserShellCommandDoesNotRecordPromptHistory(t *testing.T) {
	store, _, service := newRuntimeControlTestService(t, nil, newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeShellHandler{}}), runtime.Config{})
	id, err := runtimeids.ParseSessionID(store.Meta().SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.AdmitChatShellInput(t.Context(), id, runtimeids.NewQueueItemID(), runtimeinput.ShellCommand{Command: "pwd"}, runtimeinput.PendingWorkLaneSteer); err != nil {
		t.Fatalf("SubmitUserShellCommand: %v", err)
	}
	history := service.promptStore.(*runtimeControlPromptHistoryStore)
	if _, err := service.AdmitChatShellInput(t.Context(), id, runtimeids.NewQueueItemID(), runtimeinput.ShellCommand{Command: "pwd"}, runtimeinput.PendingWorkLaneSteer); err != nil {
		t.Fatalf("SubmitUserShellCommand second: %v", err)
	}
	history.mu.Lock()
	defer history.mu.Unlock()
	if len(history.records) != 0 {
		t.Fatalf("Shell recorded prompt history: %+v", history.records)
	}
}

func TestServiceQueuedSteeringDrainsAtNextSafeBoundary(t *testing.T) {
	client := newSteeringDrainRuntimeControlClient()
	releaseFirst := sync.OnceFunc(func() { close(client.releaseFirst) })
	releaseSecond := sync.OnceFunc(func() { close(client.releaseSecond) })
	t.Cleanup(releaseFirst)
	t.Cleanup(releaseSecond)
	queuedStatuses := make(chan runtime.QueuedUserMessageStatusEvent, 16)
	registry := newTestToolRegistry(t, tools.HandlerRegistration{
		ID:      toolspec.ToolExecCommand,
		Handler: fakeShellHandler{},
	})
	store, engine, service := newRuntimeControlTestService(t, client, registry, runtime.Config{
		OnEvent: func(event runtime.Event) {
			if event.QueuedUserMessageStatus != nil {
				queuedStatuses <- *event.QueuedUserMessageStatus
			}
		},
	})
	submission, err := service.SubmitUserTurn(
		context.Background(),
		runtimeControlUserTurnRequest(store, "active-turn", "start"),
	)
	if err != nil {
		t.Fatalf("SubmitUserTurn active turn: %v", err)
	}
	if submission.GetQueued() == nil || submission.GetQueued().GetQueueItemId() == "" {
		t.Fatalf("SubmitUserTurn active turn = %+v, want queued acceptance", submission)
	}
	waitForRuntimeControlQueuedStatus(t, queuedStatuses, submission.GetQueued().GetQueueItemId(), runtime.QueuedUserMessageAccepted)
	select {
	case <-client.firstStarted:
	}
	texts := []string{"use the existing lld installation", "verify the result", "report the remaining limitations"}
	for _, text := range texts {
		steeringDone := submitUserTurnRuntimeControlAsync(service, runtimeControlUserTurnRequest(store, text, text))
		result := <-steeringDone
		if result.err != nil {
			t.Fatalf("Send during model generation: %v", result.err)
		}
		steered := result.response
		if steered.GetQueued() == nil || steered.GetQueued().GetQueueItemId() == "" {
			t.Fatalf("Send = %+v, want queued acceptance", steered)
		}
		waitForRuntimeControlQueuedStatus(t, queuedStatuses, steered.GetQueued().GetQueueItemId(), runtime.QueuedUserMessageAccepted)
	}
	releaseFirst()
	select {
	case <-client.secondStarted:
	}

	var received []string
	for _, message := range llm.MessagesFromItems(client.request(1).Items) {
		if message.Role == llm.RoleUser && message.Content != nil {
			received = append(received, *message.Content)
		}
	}
	if !slices.Equal(received, append([]string{"start"}, texts...)) {
		t.Fatalf("next model request did not receive every separate steer in order: %q", received)
	}
	releaseSecond()
	waitForRuntimeControlIdle(t, engine)
	if engine.HasActiveLiveRunGroup() {
		t.Fatal("submitted steering kept stale live-run ownership after the turn completed")
	}
}

func TestServiceSubmitUserTurnPromptCommandResolvesBeforeActiveRunQueueAdmission(t *testing.T) {
	client := newSteeringDrainRuntimeControlClient()
	queuedStatuses := make(chan runtime.QueuedUserMessageStatusEvent, 4)
	registry := newTestToolRegistry(t, tools.HandlerRegistration{
		ID:      toolspec.ToolExecCommand,
		Handler: fakeShellHandler{},
	})
	store, _, service := newRuntimeControlTestService(t, client, registry, runtime.Config{
		OnEvent: func(event runtime.Event) {
			if event.QueuedUserMessageStatus != nil {
				queuedStatuses <- *event.QueuedUserMessageStatus
			}
		},
	})
	resolver := &runtimeControlPromptCommandResolver{
		content:  "expanded prompt body",
		resolved: make(chan struct{}, 1),
	}
	service.WithPromptCommandResolver(resolver)
	submission, err := service.SubmitUserTurn(
		context.Background(),
		runtimeControlUserTurnRequest(store, "active-prompt-turn", "start"),
	)
	if err != nil {
		t.Fatalf("SubmitUserTurn active prompt turn: %v", err)
	}
	if submission.GetQueued() == nil || submission.GetQueued().GetQueueItemId() == "" {
		t.Fatalf("SubmitUserTurn active prompt turn = %+v, want queued acceptance", submission)
	}
	waitForRuntimeControlQueuedStatus(t, queuedStatuses, submission.GetQueued().GetQueueItemId(), runtime.QueuedUserMessageAccepted)
	select {
	case <-client.firstStarted:
	}

	steeringReq := runtimeControlUserTurnRequest(store, "queued-prompt-command", "unused")
	steeringReq.Input = &runtimepb.UserTurnInput{Input: &runtimepb.UserTurnInput_PromptCommand{PromptCommand: &runtimepb.PromptCommandInput{Name: runtimeinput.PromptCommandReviewName, Arguments: "src"}}}
	steeringDone := submitUserTurnRuntimeControlAsync(service, steeringReq)
	select {
	case <-resolver.resolved:
	}
	if calls := resolver.calls.Load(); calls != 1 {
		t.Fatalf("resolver calls before queue admission = %d, want 1", calls)
	}
	var steeringResult runtimeControlSubmitUserTurnResult
	select {
	case steeringResult = <-steeringDone:
	}
	if steeringResult.err != nil {
		t.Fatalf("SubmitUserTurn prompt command while model was thinking: %v", steeringResult.err)
	}
	steered := steeringResult.response
	if steered.GetQueued() == nil || steered.GetQueued().GetQueueItemId() == "" {
		t.Fatalf("SubmitUserTurn prompt command while model was thinking = %+v, want queued acceptance", steered)
	}
	status := waitForRuntimeControlQueuedStatus(t, queuedStatuses, steered.GetQueued().GetQueueItemId(), runtime.QueuedUserMessageAccepted)
	if status.Text != "/review src" {
		t.Fatalf("accepted prompt-command queue status = %+v", status)
	}
	if got := countPromptHistoryEvents(t, store, "/review src"); got != 1 {
		t.Fatalf("canonical prompt history count = %d, want 1", got)
	}
	if got := countPromptHistoryEvents(t, store, "expanded prompt body"); got != 0 {
		t.Fatalf("expanded prompt history count = %d, want 0", got)
	}

	close(client.releaseFirst)
	select {
	case <-client.secondStarted:
	}
	defer close(client.releaseSecond)
	if calls := resolver.calls.Load(); calls != 1 {
		t.Fatalf("resolver calls after queue drain = %d, want 1", calls)
	}

	for _, message := range llm.MessagesFromItems(client.request(1).Items) {
		if message.Role == llm.RoleUser && message.Content != nil && *message.Content == "expanded prompt body" {
			return
		}
	}
	t.Fatalf("next model request did not receive expanded prompt command: %+v", llm.MessagesFromItems(client.request(1).Items))
}

func TestServiceSubmitUserTurnPromptResolutionFailureDuringActiveRunReturnsWithoutQueueing(t *testing.T) {
	for _, kind := range []serverapi.PromptCommandErrorKind{
		serverapi.PromptCommandErrorKindCommandNotFound,
		serverapi.PromptCommandErrorKindCommandRead,
	} {
		t.Run(string(kind), func(t *testing.T) {
			client := newSteeringDrainRuntimeControlClient()
			queuedStatuses := make(chan runtime.QueuedUserMessageStatusEvent, 4)
			registry := newTestToolRegistry(t, tools.HandlerRegistration{
				ID:      toolspec.ToolExecCommand,
				Handler: fakeShellHandler{},
			})
			store, engine, service := newRuntimeControlTestService(t, client, registry, runtime.Config{
				OnEvent: func(event runtime.Event) {
					if event.QueuedUserMessageStatus != nil {
						queuedStatuses <- *event.QueuedUserMessageStatus
					}
				},
			})
			command := runtimeinput.PromptCommandReviewName
			resolutionErr := &serverapi.PromptCommandError{Kind: kind, Command: &command}
			resolver := &runtimeControlPromptCommandResolver{err: resolutionErr}
			service.WithPromptCommandResolver(resolver)
			submission, err := service.SubmitUserTurn(
				context.Background(),
				runtimeControlUserTurnRequest(store, "active-before-failed-prompt", "start"),
			)
			if err != nil {
				t.Fatalf("SubmitUserTurn active turn: %v", err)
			}
			if submission.GetQueued() == nil || submission.GetQueued().GetQueueItemId() == "" {
				t.Fatalf("SubmitUserTurn active turn = %+v, want queued acceptance", submission)
			}
			waitForRuntimeControlQueuedStatus(t, queuedStatuses, submission.GetQueued().GetQueueItemId(), runtime.QueuedUserMessageAccepted)
			select {
			case <-client.firstStarted:
			}
			waitForRuntimeControlQueuedStatus(t, queuedStatuses, submission.GetQueued().GetQueueItemId(), runtime.QueuedUserMessageSubmitted)

			req := runtimeControlUserTurnRequest(store, "failed-prompt-during-active-run", "unused")
			req.Input = &runtimepb.UserTurnInput{Input: &runtimepb.UserTurnInput_PromptCommand{PromptCommand: &runtimepb.PromptCommandInput{Name: runtimeinput.PromptCommandReviewName}}}
			_, err = service.SubmitUserTurn(context.Background(), req)
			var typed *serverapi.PromptCommandError
			if !errors.As(err, &typed) || typed.Kind != kind {
				t.Fatalf("SubmitUserTurn prompt resolution error = %T %v, want typed %s", err, err, kind)
			}
			if calls := resolver.calls.Load(); calls != 1 {
				t.Fatalf("resolver calls = %d, want 1", calls)
			}
			if engine.HasQueuedUserWork() {
				t.Fatal("failed prompt command was admitted to the runtime queue")
			}
			select {
			case status := <-queuedStatuses:
				t.Fatalf("failed prompt command emitted queued status %+v", status)
			default:
			}
			if got := countPromptHistoryEvents(t, store, "/review"); got != 0 {
				t.Fatalf("failed prompt command history count = %d, want 0", got)
			}

			close(client.releaseFirst)
			select {
			case <-client.secondStarted:
			}
			close(client.releaseSecond)
			waitForRuntimeControlIdle(t, engine)
		})
	}
}

func TestServiceInputAdmissionDoesNotCompactContext(t *testing.T) {
	client := &blockingCompactionRuntimeControlClient{
		runtimeControlFakeClient: runtimeControlFakeClient{
			capabilities: runtimeControlOpenAICapabilities,
			responses: []llm.Response{
				{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("seed"), Phase: textutil.Value(llm.MessagePhaseFinal)}},
				{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("delivered"), Phase: textutil.Value(llm.MessagePhaseFinal)}},
			},
			compactionResponses: []llm.CompactionResponse{
				{OutputItems: []llm.ResponseItem{llm.ResponseItem{Type: llm.ResponseItemTypeCompaction, EncryptedContent: textutil.Value("checkpoint")}}},
			},
		},
		started: make(chan struct{}), release: make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(client.release) }) }
	defer release()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{
		Model: "gpt-6-sol", ProviderCapabilitiesOverride: &runtimeControlOpenAICapabilities,
	})
	client.responses[0].Usage.InputTokens = textutil.Value(config.DefaultOnboardingSettings().ContextCompactionThresholdTokens - 35_000 + 1)
	client.responses[0].Usage.ContextUsage = &llm.ContextUsage{
		Tokens: *client.responses[0].Usage.InputTokens, MeasurementPoint: llm.ContextMeasurementInput,
	}
	if _, err := engine.SubmitUserMessage(t.Context(), "seed"); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	response, err := service.SubmitUserTurn(ctx, runtimeControlUserTurnRequest(store, "followup", "ordinary follow-up"))
	if err != nil {
		t.Fatalf("ordinary steering admission: %v", err)
	}
	if response.GetQueued() == nil {
		t.Fatal("input was not accepted through ordinary steering")
	}
	select {
	case <-client.started:
		t.Fatal("input admission started compaction")
	default:
	}
	id, err := runtimeids.ParseSessionID(store.Meta().SessionID)
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err := session.NewOpenSessionDescriptor(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.authority.WithSessionStore(ctx, descriptor, func(_ context.Context, current *session.Store) error {
		return current.SetInputDraft("new draft", nil)
	}); err != nil {
		t.Fatal(err)
	}
	waitForRuntimeControlAssistantFinal(t, engine, "delivered")
	if countUserMessagesWithContent(t, store, "ordinary follow-up") != 1 {
		t.Fatal("accepted steering was not delivered exactly once")
	}
}

func TestServiceInterruptCompactionAllowsNextTurnWithoutRestart(t *testing.T) {
	client := &blockingCompactionRuntimeControlClient{
		runtimeControlFakeClient: runtimeControlFakeClient{
			responses: []llm.Response{
				{
					Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("seeded"), Phase: textutil.Value(llm.MessagePhaseFinal)},
					Usage:     llm.Usage{WindowTokens: 200000},
				},
				{
					Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("queued message handled"), Phase: textutil.Value(llm.MessagePhaseFinal)},
					Usage:     llm.Usage{WindowTokens: 200000},
				},
			},
			compactionResponses: []llm.CompactionResponse{{
				OutputItems: []llm.ResponseItem{llm.ResponseItem{
					Type:             llm.ResponseItemTypeCompaction,
					EncryptedContent: textutil.Value("checkpoint"),
				}},
				Usage: llm.Usage{WindowTokens: 200000},
			}},
		},
		started:  make(chan struct{}),
		release:  make(chan struct{}),
		canceled: make(chan struct{}),
	}
	var releaseOnce sync.Once
	releaseCompaction := func() {
		releaseOnce.Do(func() { close(client.release) })
	}
	defer releaseCompaction()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{
		Model:                        "gpt-6-sol",
		ProviderCapabilitiesOverride: &runtimeControlOpenAICapabilities,
	})
	if _, err := engine.SubmitUserMessage(context.Background(), "seed compaction"); err != nil {
		t.Fatalf("seed runtime transcript: %v", err)
	}

	if err := service.CompactContext(context.Background(), &runtimepb.CompactContextRequest{
		SessionId: store.Meta().SessionID,
		Admission: &runtimepb.ManualCompactionAdmission{},
	}); err != nil {
		t.Fatalf("CompactContext scheduling: %v", err)
	}
	select {
	case <-client.started:
	}

	if _, err := service.LiveStop(context.Background(), &runtimepb.LiveStopRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID),
	}); err != nil {
		t.Fatalf("Interrupt while compacting: %v", err)
	}
	select {
	case <-client.canceled:
	}
	waitForRuntimeControlIdle(t, engine)

	queuedText := "queue after compaction"
	response, err := service.SubmitUserTurn(
		context.Background(),
		runtimeControlUserTurnRequest(store, "queue-while-compacting", queuedText),
	)
	if err != nil {
		t.Fatalf("SubmitUserTurn while compacting: %v", err)
	}
	if response == nil {
		t.Fatal("next turn was not accepted")
	}

	waitForRuntimeControlAssistantFinal(t, engine, "queued message handled")
	if got := countUserMessagesWithContent(t, store, queuedText); got != 1 {
		t.Fatalf("steered user message count = %d, want 1", got)
	}
}

func TestServiceInterruptRestoresEveryPendingSteerWithoutRestart(t *testing.T) {
	client := newSteeringDrainRuntimeControlClient()
	defer close(client.releaseFirst)
	defer close(client.releaseSecond)
	restored := make(chan runtime.HumanInputInterruptedEvent, 4)
	registry := newTestToolRegistry(t, tools.HandlerRegistration{
		ID:      toolspec.ToolExecCommand,
		Handler: fakeShellHandler{},
	})
	store, engine, service := newRuntimeControlTestServiceWithEventFeed(
		t,
		client,
		registry,
		runtime.Config{
			OnEvent: func(event runtime.Event) {
				if event.HumanInputInterrupted != nil {
					restored <- *event.HumanInputInterrupted
				}
			},
		},
		func(runtimeids.SessionResourceRef, runtime.Event) {},
	)
	activeReq := runtimeControlUserTurnRequest(store, "active-turn", "start")
	submission, err := service.SubmitUserTurn(context.Background(), activeReq)
	if err != nil {
		t.Fatalf("SubmitUserTurn: %v", err)
	}
	if submission.GetQueued() == nil || submission.GetQueued().GetQueueItemId() == "" {
		t.Fatalf("SubmitUserTurn response = %+v, want queued acceptance", submission)
	}
	select {
	case <-client.firstStarted:
	}

	texts := []string{"first pending steer", "second pending steer", "third pending steer"}
	ids := make([]string, 0, len(texts))
	for _, text := range texts {
		ctx := t.Context()
		response, err := service.SubmitUserTurn(ctx, runtimeControlUserTurnRequest(store, text, text))
		if err != nil {
			t.Fatalf("accept pending steer: %v", err)
		}
		ids = append(ids, response.GetQueued().GetQueueItemId())
	}

	_, err = service.LiveStop(context.Background(), &runtimepb.LiveStopRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID),
	})
	if err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	if engine.HasQueuedUserWork() {
		t.Fatal("interrupt left accepted steering queued")
	}
	event := <-restored
	if len(event.Items) != len(texts) {
		t.Fatalf("restored %d messages, want %d", len(event.Items), len(texts))
	}
	for index, item := range event.Items {
		if item.QueueItemID != ids[index] || item.Text != texts[index] {
			t.Fatalf("restored message %d = %+v, want %s/%q", index, item, ids[index], texts[index])
		}
	}
	waitForRuntimeControlIdle(t, engine)
	select {
	case <-client.secondStarted:
		t.Fatal("queued steering started a model continuation after interrupt")
	default:
	}
}

func TestServiceRemovePendingWorkIsRuntimeOnly(t *testing.T) {
	ctx := context.Background()
	sessionStore, engine, service := newRuntimeControlTestService(t, finalResponseRuntimeControlClient(), nil, runtime.Config{})
	queued := mustQueueRuntimeControlMessage(t, engine, "discard runtime only")
	queueItemID, err := runtimeids.ParseQueueItemID(queued.ID)
	if err != nil {
		t.Fatal(err)
	}
	removed, err := service.RemovePendingWork(ctx, &runtimepb.RemovePendingWorkRequest{
		SessionId: sessionStore.Meta().SessionID,
		ItemId:    queueItemID.String(),
	})
	if err != nil {
		t.Fatalf("RemovePendingWork: %v", err)
	}
	if removed.Restoration.Kind != runtimepb.PendingWorkItemKind_PENDING_WORK_ITEM_KIND_MESSAGE ||
		removed.Restoration.CanonicalInput != "discard runtime only" {
		t.Fatalf("restoration = %+v", removed.Restoration)
	}
	if engine.HasQueuedUserWork() {
		t.Fatal("expected runtime queue item removed")
	}
	if got := countPromptHistoryEvents(t, sessionStore, "discard runtime only"); got != 0 {
		t.Fatalf("prompt history count after runtime-only discard = %d, want 0", got)
	}
}

func TestSetSessionNamePublishesChangedAndUnchangedFeedback(t *testing.T) {
	persistence := newRuntimeControlTestPersistence()
	store, _, service := newRuntimeControlTestServiceWithPersistence(t, persistence, nil, nil, runtime.Config{}, nil, nil)
	beforeSequence := store.Meta().LastSequence
	publisher := &runtimeControlSettingPublisher{}
	service.WithSessionSettingFeedbackPublisher(publisher)
	request := &runtimepb.SetSessionNameRequest{
		SessionId: store.Meta().SessionID,
		Mutation:  &runtimepb.SessionNameMutation{Action: &runtimepb.SessionNameMutation_Set{Set: "renamed"}},
	}
	if err := service.SetSessionName(t.Context(), request); err != nil {
		t.Fatalf("SetSessionName changed: %v", err)
	}
	if err := service.SetSessionName(t.Context(), request); err != nil {
		t.Fatalf("SetSessionName unchanged: %v", err)
	}
	if len(publisher.feedback) != 2 {
		t.Fatalf("published feedback = %+v, want changed and unchanged events", publisher.feedback)
	}
	if !publisher.feedback[0].Changed || publisher.feedback[1].Changed {
		t.Fatalf("published change facts = %+v, want true then false", publisher.feedback)
	}
	for _, feedback := range publisher.feedback {
		if feedback.GetSessionName() == nil {
			t.Fatalf("published Session Name feedback = %+v", feedback)
		}
	}
	persisted, err := persistence.Open(store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if persisted.Meta().Name == nil || *persisted.Meta().Name != "renamed" {
		t.Fatal("live Set did not persist its name")
	}
	request.Mutation.Action = &runtimepb.SessionNameMutation_Clear{Clear: &emptypb.Empty{}}
	if err := service.SetSessionName(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	persisted, err = persistence.Open(store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if persisted.Meta().Name != nil || store.Meta().LastSequence != beforeSequence {
		t.Fatal("live Clear must persist absence without adding transcript content")
	}
	if len(publisher.feedback) != 3 || !publisher.feedback[2].Changed ||
		publisher.feedback[2].GetSessionName() == nil {
		t.Fatal("Clear feedback did not report the name change")
	}
}

func countDirectShellCommandMessages(t *testing.T, store *session.Store, command string) int {
	t.Helper()
	count := 0
	for _, message := range runtimeControlMessageRecords(t, store) {
		if message.Role != session.MessageRoleUser || message.MessageType == nil ||
			*message.MessageType != session.MessageTypeUserShellCommand {
			continue
		}
		if message.CompactContent != nil && *message.CompactContent == command {
			count++
		}
	}
	return count
}

func runtimeControlMessageRecords(t *testing.T, store *session.Store) []session.MessageRecord {
	t.Helper()
	records, err := sessiontest.CollectRecords(store)
	if err != nil {
		t.Fatalf("collect event records: %v", err)
	}
	messages := make([]session.MessageRecord, 0)
	for _, record := range records {
		payload, payloadErr := record.Payload()
		if payloadErr != nil {
			t.Fatalf("read event record payload: %v", payloadErr)
		}
		message, ok := payload.(session.MessageRecord)
		if !ok {
			continue
		}
		messages = append(messages, message)
	}
	return messages
}

func runtimeControlGoalDeveloperMessages(t *testing.T, store *session.Store) []session.MessageRecord {
	t.Helper()
	out := make([]session.MessageRecord, 0)
	for _, message := range runtimeControlMessageRecords(t, store) {
		if message.Role == session.MessageRoleDeveloper &&
			message.MessageType != nil &&
			*message.MessageType == session.MessageTypeGoal {
			out = append(out, message)
		}
	}
	return out
}

func countUserMessagesWithContent(t *testing.T, store *session.Store, content string) int {
	t.Helper()
	count := 0
	for _, message := range runtimeControlMessageRecords(t, store) {
		if message.Role == session.MessageRoleUser &&
			message.Content != nil &&
			*message.Content == content {
			count++
		}
	}
	return count
}

func runtimeControlUserTurnRequest(store *session.Store, _ string, text string) *runtimepb.SubmitUserTurnRequest {
	return &runtimepb.SubmitUserTurnRequest{QueueItemId: runtimeids.NewQueueItemID().String(), SessionId: store.Meta().SessionID,
		Input: &runtimepb.UserTurnInput{Input: &runtimepb.UserTurnInput_Text{Text: text}},
	}
}
