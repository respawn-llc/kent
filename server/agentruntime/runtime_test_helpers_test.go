package runtime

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

	"core/internal/testharness/filemode"
	"core/internal/testharness/toolfixture"
	"core/server/llm"
	"core/server/metadata"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	shelltool "core/server/tools/shell"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/shared/config"
	"core/shared/jsoncontract"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"

	"github.com/google/uuid"
)

func newTestToolRegistry(t testing.TB, registrations ...tools.HandlerRegistration) *tools.Registry {
	t.Helper()
	return toolfixture.NewRegistry(t, registrations...)
}

func codexTurnIDForDispatch(t testing.TB, dispatch *llm.CodexDispatchContext) string {
	t.Helper()
	if dispatch == nil {
		t.Fatal("provider request omitted Codex dispatch identity")
	}
	encoded, err := dispatch.TurnMetadataJSON()
	if err != nil {
		t.Fatalf("encode Codex turn metadata: %v", err)
	}
	var metadata struct {
		TurnID string `json:"turn_id"`
	}
	if err := json.Unmarshal([]byte(encoded), &metadata); err != nil {
		t.Fatalf("decode Codex turn metadata: %v", err)
	}
	if metadata.TurnID == "" {
		t.Fatal("Codex turn metadata omitted execution identity")
	}
	return metadata.TurnID
}

func mustReviewerSuggestionsContract(t testing.TB) jsoncontract.Structured {
	t.Helper()
	contract, err := prepareReviewerSuggestionsContract(jsoncontract.NewPreparer(false))
	if err != nil {
		t.Fatalf("prepare reviewer suggestions contract: %v", err)
	}
	return contract
}

func mustTestFunctionSchema(t testing.TB) jsoncontract.Function {
	t.Helper()
	contract, err := jsoncontract.NewPreparer(false).Function("runtime test function", struct{}{})
	if err != nil {
		t.Fatalf("prepare runtime test function schema: %v", err)
	}
	return contract
}

type testPersistedEvent struct {
	Kind   string
	Record session.EventRecord
}

const runtimeTestSynchronizationTimeout = 30 * time.Second

var runtimeTestStepIDs sync.Map

func runtimeTestStepID(seed string) string {
	if parsed, err := runtimeids.ParseStepID(seed); err == nil {
		return parsed.String()
	}
	if seed == "" {
		panic("runtime test Step identity seed is required")
	}
	stepID, _ := runtimeTestStepIDs.LoadOrStore(seed, uuid.NewString())
	return stepID.(string)
}

func withGenerateRetryDelays(t *testing.T, delays []time.Duration) {
	t.Helper()
	previous := generateRetryDelays
	generateRetryDelays = append([]time.Duration(nil), delays...)
	t.Cleanup(func() {
		generateRetryDelays = previous
	})
}

func withActiveTestRun(
	t *testing.T,
	engine *Engine,
	activeKind ActiveKind,
	fn func(context.Context, string) error,
) error {
	t.Helper()
	return withActiveTestRunContext(t, context.Background(), engine, activeKind, fn)
}

func withActiveTestRunContext(
	t *testing.T,
	ctx context.Context,
	engine *Engine,
	activeKind ActiveKind,
	fn func(context.Context, string) error,
) error {
	t.Helper()
	return engine.stepLifecycle.Run(
		ctx,
		exclusiveStepOptions{ActiveKind: activeKind},
		fn,
	)
}

func buildActiveTurnRequestForTest(
	t *testing.T,
	engine *Engine,
	extra []llm.ResponseItem,
	allowTools bool,
) llm.Request {
	t.Helper()
	var request llm.Request
	err := withActiveTestRun(t, engine, ActiveKindUserTurn, func(ctx context.Context, stepID string) error {
		var buildErr error
		request, buildErr = engine.buildActiveTurnDispatchRequest(ctx, stepID, extra, allowTools)
		return buildErr
	})
	if err != nil {
		t.Fatalf("build active turn request: %v", err)
	}
	return request
}

func buildReviewerDispatchRequestForTest(
	t *testing.T,
	engine *Engine,
	reviewerClient llm.Client,
) llm.Request {
	t.Helper()
	var request llm.Request
	err := withActiveTestRun(t, engine, ActiveKindUserTurn, func(ctx context.Context, stepID string) error {
		var buildErr error
		request, buildErr = engine.buildReviewerDispatchRequest(ctx, stepID)
		return buildErr
	})
	if err != nil {
		t.Fatalf("build Reviewer dispatch request: %v", err)
	}
	return request
}

func compactNowInActiveTestRun(
	t *testing.T,
	engine *Engine,
	mode compactionMode,
	instructions compactionInstructionsInput,
) (compactionResult, session.CommitReceipt, error) {
	t.Helper()
	var result compactionResult
	var receipt session.CommitReceipt
	err := withActiveTestRun(t, engine, ActiveKindCompaction, func(ctx context.Context, stepID string) error {
		var compactErr error
		result, receipt, compactErr = engine.compactNow(
			ctx,
			stepID,
			mode,
			instructions,
			false,
		)
		return compactErr
	})
	return result, receipt, err
}

type blockingStepLifecycleSink struct {
	endedStarted chan StepLifecycleSnapshot
	releaseEnded chan struct{}
}

func newBlockingStepLifecycleSink() *blockingStepLifecycleSink {
	return &blockingStepLifecycleSink{
		endedStarted: make(chan StepLifecycleSnapshot, 1),
		releaseEnded: make(chan struct{}),
	}
}

func (s *blockingStepLifecycleSink) StepBegan(context.Context, StepLifecycleSnapshot) error {
	return nil
}

func (s *blockingStepLifecycleSink) StepEnded(_ context.Context, snapshot StepLifecycleSnapshot) error {
	s.endedStarted <- snapshot
	<-s.releaseEnded
	return nil
}

func fakeClientCallCount(client *fakeClient) int {
	client.mu.Lock()
	defer client.mu.Unlock()
	return len(client.calls)
}

func waitEngineLifecycleTasks(t *testing.T, eng *Engine) {
	t.Helper()
	eng.lifecycleWG.Wait()
}

func scheduleSpeculativeCompactionAndWait(t *testing.T, eng *Engine) {
	t.Helper()
	window := int(eng.contextPolicy.ContextWindowTokens)
	eng.setLastUsage(llm.Usage{InputTokens: textutil.Value(window), WindowTokens: window, ContextUsage: &llm.ContextUsage{Tokens: window, MeasurementPoint: llm.ContextMeasurementInput}})
	eng.maybeReserveEagerCompaction(ActiveKindUserTurn, LiveRunResultAssistantFinalAnswer, llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("final")})
	waitEngineLifecycleTasks(t, eng)
}

func scheduleManualCompactionAndWait(t *testing.T, eng *Engine) {
	t.Helper()
	if err := eng.CompactContext(context.Background(), ""); err != nil {
		t.Fatalf("schedule manual compaction: %v", err)
	}
	waitEngineLifecycleTasks(t, eng)
}

func backgroundShellEventTypeForTest(eventType shelltool.EventType) BackgroundShellEventType {
	switch eventType {
	case shelltool.EventBackgrounded:
		return BackgroundShellEventBackgrounded
	case shelltool.EventCompleted:
		return BackgroundShellEventCompleted
	case shelltool.EventKilled:
		return BackgroundShellEventKilled
	default:
		panic("unknown shell event type in runtime test")
	}
}

func userMessageSeqAt(t *testing.T, store *session.Store, n int) int64 {
	t.Helper()
	window, err := mustMaterializeTestEventLog(t, store).ReadRecentRecords(10_000)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	visible := 0
	for _, evt := range window.Records {
		message, ok := mustSessionEventPayload(evt).(session.MessageRecord)
		if !ok || message.Role != session.MessageRoleUser {
			continue
		}
		visible++
		if visible == n {
			return evt.Seq()
		}
	}
	t.Fatalf("user message %d not found among %d events", n, len(window.Records))
	return 0
}

func mustCreateTestSession(t *testing.T, workspaceRoot ...string) *session.Store {
	t.Helper()
	root, workspace := runtimeTestRoots(t, workspaceRoot)
	return createRuntimeTestSession(t, sessiontest.NewMemoryPersistence(session.EventLogVersionV1), root, "ws", workspace)
}

func mustCreateNamedTestSession(t *testing.T, name, workspaceRoot string, options ...session.StoreOption) *session.Store {
	t.Helper()
	return createRuntimeTestSession(t, sessiontest.NewMemoryPersistence(session.EventLogVersionV1), t.TempDir(), name, workspaceRoot, options...)
}

func mustCreateFileTestSession(t *testing.T, workspaceRoot ...string) *session.Store {
	t.Helper()
	root, workspace := runtimeTestRoots(t, workspaceRoot)
	return mustCreateNamedFileTestSessionAt(t, root, "ws", workspace)
}

func runtimeTestRoots(t *testing.T, workspaceRoot []string) (root, workspace string) {
	t.Helper()
	root = t.TempDir()
	workspace = root
	if len(workspaceRoot) > 0 {
		workspace = workspaceRoot[0]
	}
	return root, workspace
}

var runtimeTestSessionPersistence = sessiontest.NewPersistence()

type runtimeTestProjectWorkspaceContextReader struct {
	sessionID string
}

func newRuntimeTestProjectWorkspaceContextReader(t *testing.T, sessionStore *session.Store) *runtimeTestProjectWorkspaceContextReader {
	t.Helper()
	return &runtimeTestProjectWorkspaceContextReader{
		sessionID: sessionStore.Meta().SessionID,
	}
}

func (r *runtimeTestProjectWorkspaceContextReader) ReadSessionProjectWorkspaceContext(
	_ context.Context,
	sessionID string,
) (metadata.SessionProjectWorkspaceContext, error) {
	if sessionID != r.sessionID {
		return metadata.SessionProjectWorkspaceContext{}, errors.New("test Workspace context requested for a different Session")
	}
	// Workspace-context behavior uses explicit metadata stores in its own tests.
	return metadata.SessionProjectWorkspaceContext{
		ProjectName:    "Runtime test project",
		WorkspaceCount: 1,
	}, nil
}

type testPersistenceObserver struct {
	observer   session.PersistenceObserver
	reconciler *sessiontest.Persistence
}

func (o testPersistenceObserver) ObservePersistedStore(
	ctx context.Context,
	snapshot session.PersistedStoreSnapshot,
) (session.CommitReceipt, error) {
	receipt, err := o.reconciler.ObservePersistedStore(ctx, snapshot)
	if err != nil {
		return receipt, err
	}
	_, observationErr := o.observer.ObservePersistedStore(ctx, snapshot)
	return receipt, observationErr
}

func (o testPersistenceObserver) ObserveEventLogReconciliation(
	ctx context.Context,
	reconciliation session.PersistedEventLogReconciliation,
) error {
	return o.reconciler.ObserveEventLogReconciliation(ctx, reconciliation)
}

func withRuntimeTestPersistenceObserver(
	observer session.PersistenceObserver,
) session.StoreOption {
	return session.WithPersistenceObserver(testPersistenceObserver{
		observer:   observer,
		reconciler: runtimeTestSessionPersistence,
	})
}

type testEventLogAppendBlocker = filemode.EventLogAppendBlocker

func blockTestEventLogAppends(store *session.Store) (*testEventLogAppendBlocker, error) {
	if store == nil {
		return nil, errors.New("event-log append blocker requires a session store")
	}
	return filemode.BlockEventLogAppends(filepath.Join(store.Dir(), "events.jsonl"))
}

func mustBlockTestEventLogAppends(t *testing.T, store *session.Store) *testEventLogAppendBlocker {
	t.Helper()
	if store == nil {
		t.Fatal("event-log append blocker requires a session store")
	}
	return filemode.MustBlockEventLogAppends(t, filepath.Join(store.Dir(), "events.jsonl"))
}

func blockTestSessionMetadataMutations(t *testing.T, store *session.Store) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(store.Dir(), "append-recovery.json"), 0o755); err != nil {
		t.Fatalf("block Session metadata mutations: %v", err)
	}
}

func appendRawCurrentEventLine(t *testing.T, store *session.Store, line []byte) *session.Store {
	t.Helper()
	path := filepath.Join(store.Dir(), "events.jsonl")
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open persisted event log for raw append: %v", err)
	}
	if _, err := file.Write(append(append([]byte(nil), line...), '\n')); err != nil {
		_ = file.Close()
		t.Fatalf("append raw persisted event: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close persisted event log after raw append: %v", err)
	}
	var record struct {
		Seq int64 `json:"seq"`
	}
	if err := json.Unmarshal(line, &record); err != nil {
		t.Fatal(err)
	}
	meta := store.Meta()
	meta.LastSequence = record.Seq
	if _, err := runtimeTestSessionPersistence.ObservePersistedStore(t.Context(), session.PersistedStoreSnapshot{SessionDir: store.Dir(), Meta: meta}); err != nil {
		t.Fatal(err)
	}
	return mustOpenFileTestSession(t, store.Dir())
}

func mustCreateFileTestSessionAt(t *testing.T, root string, options ...session.StoreOption) *session.Store {
	t.Helper()
	return mustCreateNamedFileTestSessionAt(t, root, "ws", root, options...)
}

func mustCreateNamedFileTestSession(t *testing.T, workspaceContainerName string, workspaceRoot string, options ...session.StoreOption) *session.Store {
	t.Helper()
	return mustCreateNamedFileTestSessionAt(t, t.TempDir(), workspaceContainerName, workspaceRoot, options...)
}

func mustCreateNamedFileTestSessionAt(t *testing.T, root string, workspaceContainerName string, workspaceRoot string, options ...session.StoreOption) *session.Store {
	t.Helper()
	store := createRuntimeTestSession(t, runtimeTestSessionPersistence, root, workspaceContainerName, workspaceRoot, options...)
	initializeTestEventLog(t, store)
	return store
}

func createRuntimeTestSession(t *testing.T, persistence *sessiontest.Persistence, root, workspaceContainerName, workspaceRoot string, options ...session.StoreOption) *session.Store {
	t.Helper()
	store, err := session.Create(root, workspaceContainerName, workspaceRoot, sessioncontract.SessionCategoryMain, append(persistence.Options(), options...)...)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	return store
}

func initializeTestEventLog(t *testing.T, store *session.Store) {
	t.Helper()
	sessiontest.WriteEventLogHeaderFixture(t, store, session.EventLogHeader{
		Contract: session.EventLogContract,
		Version:  session.EventLogVersionV1,
	})
}

func mustOpenFileTestSession(t *testing.T, dir string) *session.Store {
	t.Helper()
	store, err := runtimeTestSessionPersistence.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	return store
}

func mustNewTestEngine(t *testing.T, store *session.Store, client llm.Client, registry *tools.Registry, cfg Config) *Engine {
	t.Helper()
	if cfg.GlobalConfigDir == "" {
		cfg.GlobalConfigDir = t.TempDir()
	}
	if cfg.ProjectWorkspaceContextReader == nil {
		cfg.ProjectWorkspaceContextReader = newRuntimeTestProjectWorkspaceContextReader(t, store)
	}
	if cfg.Model == "" {
		cfg.Model = "gpt-6-sol"
	}
	if cfg.ContextWindowTokens <= 0 {
		settings := config.DefaultOnboardingSettings()
		if meta, ok := llm.LookupModelMetadata(cfg.Model); ok && meta.ContextWindowTokens > 0 {
			settings.ModelContextWindow = meta.ContextWindowTokens
		}
		cfg.ContextWindowTokens = settings.ModelContextWindow
	}
	if cfg.AutoCompactTokenLimit <= 0 {
		cfg.AutoCompactTokenLimit = cfg.ContextWindowTokens * 95 / 100
	}
	if cfg.EffectiveContextWindowPercent <= 0 || cfg.EffectiveContextWindowPercent > 100 {
		cfg.EffectiveContextWindowPercent = 95
	}
	var engine *Engine
	if cfg.SubmitAgentSteer == nil {
		// This fixture owns a standalone Engine. Authority-backed submission is
		// exercised by the Session runtime integration tests.
		cfg.SubmitAgentSteer = func(ctx context.Context, steer AgentSteer) error {
			_, err := engine.QueueAgentSteer(ctx, steer, nil)
			return err
		}
	}
	eventLog := mustMaterializeTestEventLog(t, store)
	engine, err := New(store, eventLog, client, registry, cfg)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	engine.compactionRuntimeState().SetManualCompactionEligible(true)
	t.Cleanup(func() {
		if closeErr := engine.Close(); closeErr != nil && !errors.Is(closeErr, ErrEngineClosed) {
			t.Errorf("close engine: %v", closeErr)
		}
	})
	return engine
}

func holdActiveTestRun(t *testing.T, engine *Engine, kind ActiveKind) (string, func()) {
	t.Helper()
	started := make(chan string, 1)
	release := make(chan struct{})
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer cancel()
		done <- withActiveTestRunContext(t, ctx, engine, kind, func(_ context.Context, stepID string) error {
			started <- stepID
			<-release
			return nil
		})
	}()
	finish := sync.OnceFunc(func() {
		close(release)
		if err := <-done; err != nil {
			t.Errorf("finish active test Step: %v", err)
		}
	})
	select {
	case stepID := <-started:
		t.Cleanup(finish)
		return stepID, finish
	case err := <-done:
		t.Fatalf("start active test Step: %v", err)
		return "", nil
	case <-time.After(runtimeTestSynchronizationTimeout):
		cancel()
		close(release)
		t.Fatalf("timed out waiting for active test Step (%s)", kind)
		return "", nil
	}
}

func steerInActiveTestRun(t *testing.T, engine *Engine, intents ...steeringIntent) error {
	t.Helper()
	return withActiveTestRun(t, engine, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
		return engine.steer(stepID, intents...)
	})
}

func generateInActiveTestRun(
	t *testing.T,
	ctx context.Context,
	engine *Engine,
	client llm.Client,
	request llm.Request,
) (llm.Response, error) {
	t.Helper()
	var response llm.Response
	err := withActiveTestRunContext(t, ctx, engine, ActiveKindUserTurn, func(runCtx context.Context, stepID string) error {
		candidate, err := engine.generateWithRetryClient(runCtx, stepID, newObservedModelClient(client), request, llm.StreamCallbacks{}, nil)
		response = candidate.response
		return err
	})
	return response, err
}

func runReviewerSuggestionsInActiveTestRun(
	t *testing.T,
	ctx context.Context,
	engine *Engine,
	client llm.Client,
) (reviewerSuggestionsResult, error) {
	t.Helper()
	var prepared preparedReviewerRequest
	err := withActiveTestRunContext(t, ctx, engine, ActiveKindUserTurn, func(runCtx context.Context, stepID string) error {
		var err error
		prepared, err = engine.prepareReviewerRequest(runCtx, stepID, newObservedModelClient(client))
		return err
	})
	if err != nil {
		return reviewerSuggestionsResult{}, err
	}
	result := engine.runReviewer(ctx, prepared)
	return result.suggestions, result.err
}

func runStepLoopInActiveTestRun(
	t *testing.T,
	ctx context.Context,
	engine *Engine,
) (llm.Message, error) {
	t.Helper()
	var message llm.Message
	err := withActiveTestRunContext(t, ctx, engine, ActiveKindUserTurn, func(runCtx context.Context, stepID string) error {
		var runErr error
		message, runErr = engine.runStepLoop(runCtx, stepID)
		return runErr
	})
	return message, err
}

func mustMaterializeTestEventLog(
	t *testing.T,
	store *session.Store,
) session.MaterializedEventLog {
	t.Helper()
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize event log: %v", err)
	}
	return eventLog
}

func collectTestEventRecords(store *session.Store) ([]testPersistedEvent, error) {
	if store == nil {
		return nil, errors.New("session store is required")
	}
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		return nil, err
	}
	records := make([]testPersistedEvent, 0)
	err = eventLog.WalkRecords(func(record session.EventRecord) error {
		records = append(records, testPersistedEvent{
			Kind: string(mustSessionEventKind(record)), Record: record,
		})
		return nil
	})
	return records, err
}

func persistedMessageForTest(t *testing.T, event testPersistedEvent) llm.Message {
	t.Helper()
	record, ok := mustSessionEventPayload(event.Record).(session.MessageRecord)
	if !ok {
		t.Fatalf("event %q payload type = %T, want session.MessageRecord", event.Kind, mustSessionEventPayload(event.Record))
	}
	message, err := llmMessageFromSessionRecord(record)
	if err != nil {
		t.Fatalf("restore message record: %v", err)
	}
	return message
}

func persistedLocalEntryForTest(t *testing.T, event testPersistedEvent) storedLocalEntry {
	t.Helper()
	record, ok := mustSessionEventPayload(event.Record).(session.LocalEntryRecord)
	if !ok {
		t.Fatalf("event %q payload type = %T, want session.LocalEntryRecord", event.Kind, mustSessionEventPayload(event.Record))
	}
	entry, err := storedLocalEntryFromSessionRecord(record)
	if err != nil {
		t.Fatalf("restore local entry record: %v", err)
	}
	return entry
}

func persistedToolCompletionForTest(t *testing.T, event testPersistedEvent) storedToolCompletion {
	t.Helper()
	record, ok := mustSessionEventPayload(event.Record).(session.ToolCompletionRecord)
	if !ok {
		t.Fatalf("event %q payload type = %T, want session.ToolCompletionRecord", event.Kind, mustSessionEventPayload(event.Record))
	}
	completion, err := storedToolCompletionFromSessionRecord(record)
	if err != nil {
		t.Fatalf("restore tool completion record: %v", err)
	}
	return completion
}

func persistedHistoryReplacementForTest(t *testing.T, event testPersistedEvent) historyReplacementPayload {
	t.Helper()
	record, ok := mustSessionEventPayload(event.Record).(session.HistoryReplacementRecord)
	if !ok {
		t.Fatalf("event %q payload type = %T, want session.HistoryReplacementRecord", event.Kind, mustSessionEventPayload(event.Record))
	}
	replacement, err := historyReplacementPayloadFromSessionRecord(record)
	if err != nil {
		t.Fatalf("restore history replacement record: %v", err)
	}
	return replacement
}

func mustAppendTestEvent(t *testing.T, store *session.Store, stepID string, payload any) session.EventRecord {
	t.Helper()
	event, _, err := appendTestEvent(t, store, stepID, payload)
	if err != nil {
		t.Fatalf("append typed test event: %v", err)
	}
	return event
}

func appendTestEvent(
	t *testing.T,
	store *session.Store,
	stepID string,
	payload any,
) (session.EventRecord, session.CommitReceipt, error) {
	t.Helper()
	var record session.EventRecordPayload
	switch value := payload.(type) {
	case llm.Message:
		adapted, err := sessionMessageRecordFromLLM(value)
		if err != nil {
			return session.EventRecord{}, session.CommitReceipt{}, err
		}
		record = adapted
	case historyReplacementPayload:
		if value.Engine == "compaction" {
			value.Engine = "local"
		}
		if value.Mode == "" {
			value.Mode = string(compactionModeAuto)
		}
		adapted, err := sessionHistoryReplacementRecordFromRuntime(value)
		if err != nil {
			return session.EventRecord{}, session.CommitReceipt{}, err
		}
		record = adapted
	case storedLocalEntry:
		adapted, err := sessionLocalEntryRecordFromRuntime(value)
		if err != nil {
			return session.EventRecord{}, session.CommitReceipt{}, err
		}
		record = adapted
	case persistedCacheRequestObserved:
		adapted, err := sessionCacheRequestRecordFromRuntime(value)
		if err != nil {
			return session.EventRecord{}, session.CommitReceipt{}, err
		}
		record = adapted
	case persistedCacheResponseObserved:
		adapted, err := sessionCacheResponseRecordFromRuntime(value)
		if err != nil {
			return session.EventRecord{}, session.CommitReceipt{}, err
		}
		record = adapted
	case transcript.CacheWarning:
		adapted, err := sessionCacheWarningRecordFromRuntime(value)
		if err != nil {
			return session.EventRecord{}, session.CommitReceipt{}, err
		}
		record = adapted
	case storedToolCompletion:
		result := tools.Result{
			CallID:        value.CallID,
			Name:          toolspec.ID(value.Name),
			Output:        value.Output,
			IsError:       value.IsError,
			Summary:       textutil.Pointer(value.Summary),
			CondensedText: textutil.Pointer(value.CondensedText),
			Presentation:  value.Presentation,
		}
		adapted, err := sessionToolCompletionRecordFromRuntime(result, value.ProviderItems)
		if err != nil {
			return session.EventRecord{}, session.CommitReceipt{}, err
		}
		record = adapted
	case session.ReviewerFeedbackRecord:
		record = value
	case session.ReviewerErrorRecord:
		record = value
	case map[string]any:
		body, err := json.Marshal(value)
		if err != nil {
			return session.EventRecord{}, session.CommitReceipt{}, err
		}
		var completion storedToolCompletion
		if err := json.Unmarshal(body, &completion); err != nil {
			return session.EventRecord{}, session.CommitReceipt{}, err
		}
		if len(completion.ProviderItems) == 0 {
			completion.ProviderItems = []llm.ResponseItem{{
				Type:   llm.ResponseItemTypeFunctionCallOutput,
				CallID: (*string)(textutil.Value(completion.CallID)),
				Name:   textutil.Value(completion.Name),
				Output: completion.Output,
			}}
		}
		return appendTestEvent(t, store, stepID, completion)
	default:
		return session.EventRecord{}, session.CommitReceipt{},
			fmt.Errorf("unsupported typed test event payload %T", payload)
	}
	event, receipt, err := mustMaterializeTestEventLog(t, store).AppendRecord(&stepID, record)
	return event, receipt, err
}

func appendTestCompactionHistoryReplacement(
	t *testing.T,
	store *session.Store,
	stepID string,
	payload historyReplacementPayload,
) (session.EventRecord, session.CommitReceipt, error) {
	t.Helper()
	record, err := sessionHistoryReplacementRecordFromRuntime(payload)
	if err != nil {
		return session.EventRecord{}, session.CommitReceipt{}, err
	}
	return mustMaterializeTestEventLog(t, store).AppendHistoryReplacement(
		&stepID,
		record,
	)
}

func mustNewFakeToolEngine(t *testing.T, store *session.Store, client llm.Client, cfg Config, toolIDs ...toolspec.ID) *Engine {
	t.Helper()
	handlers := make([]tools.HandlerRegistration, 0, len(toolIDs))
	for _, id := range toolIDs {
		handlers = append(handlers, tools.HandlerRegistration{ID: id, Handler: fakeTool{name: id}})
	}
	return mustNewTestEngine(t, store, client, newTestToolRegistry(t, handlers...), cfg)
}

func mustNewExecTestEngine(t *testing.T, store *session.Store, client llm.Client, cfg Config) *Engine {
	t.Helper()
	return mustNewTestEngine(t, store, client, newTestToolRegistry(t, tools.HandlerRegistration{
		ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand, out: mustJSON("done")},
	}), cfg)
}

func mustNewHandoffTestEngine(t *testing.T, store *session.Store, client llm.Client, cfg Config) *Engine {
	t.Helper()
	if cfg.CompactionMode == "" {
		cfg.CompactionMode = "local"
	}
	cfg.EnabledTools = []toolspec.ID{toolspec.ToolExecCommand, toolspec.ToolTriggerHandoff}
	return mustNewExecTestEngine(t, store, client, cfg)
}

func mustNewWorkflowTestEngine(t *testing.T, store *session.Store, client llm.Client, workflowCfg *workflowruntime.CurrentNodeExecutionConfig, cfg Config) *Engine {
	t.Helper()
	toolIDs := []toolspec.ID{toolspec.ToolExecCommand}
	seen := map[toolspec.ID]bool{toolspec.ToolExecCommand: true}
	for _, id := range cfg.EnabledTools {
		if id == toolspec.ToolCompleteNode || id == toolspec.ToolWebSearch || seen[id] {
			continue
		}
		seen[id] = true
		toolIDs = append(toolIDs, id)
	}
	engine := mustNewFakeToolEngine(t, store, client, cfg, toolIDs...)
	publishTestWorkflowExecution(t, engine, workflowCfg)
	return engine
}

func publishTestWorkflowExecution(t *testing.T, engine *Engine, workflowCfg *workflowruntime.CurrentNodeExecutionConfig) {
	t.Helper()
	if workflowCfg == nil {
		t.Fatal("workflow execution config is required")
	}
	if binder, ok := workflowCfg.Controller.(interface {
		bindWorkflowCompletionEngine(*Engine)
	}); ok {
		binder.bindWorkflowCompletionEngine(engine)
	}
	if workflowCfg.ScopeID.IsZero() {
		workflowCfg.ScopeID = runtimeids.NewExecutionScopeID()
	}
	instructions := &workflowCfg.Instructions
	if instructions.CurrentNode.TaskID == "" && instructions.CurrentNode.NodeID == "" {
		reference, err := workflow.NewCurrentNodeReference("test-task", "test-current-node", nil)
		if err != nil {
			t.Fatalf("create test current node reference: %v", err)
		}
		instructions.CurrentNode = reference
	} else if err := instructions.CurrentNode.Validate(); err != nil {
		t.Fatalf("invalid test current node reference: %v", err)
	}
	binding, err := engine.BindCurrentNodeExecution(workflowCfg)
	if err != nil {
		t.Fatalf("bind workflow execution: %v", err)
	}
	t.Cleanup(func() {
		if err := binding.Close(); err != nil && !errors.Is(err, ErrEngineClosed) {
			t.Errorf("close workflow execution binding: %v", err)
		}
	})
}

func publishTestWorkflowAgentAssociation(t *testing.T, engine *Engine, workflowCfg *workflowruntime.CurrentNodeExecutionConfig) {
	t.Helper()
	publishTestWorkflowExecution(t, engine, workflowCfg)
}

func mustTestCurrentNodeReference(t *testing.T, taskID string, nodeID string, branchKey *workflow.TransitionBranchKey) workflow.CurrentNodeReference {
	t.Helper()
	reference, err := workflow.NewCurrentNodeReference(workflow.TaskID(taskID), workflow.NodeID(nodeID), branchKey)
	if err != nil {
		t.Fatalf("NewCurrentNodeReference: %v", err)
	}
	return reference
}

func mustSetWorktreeReminderState(t *testing.T, store *session.Store, state session.WorktreeReminderState) session.WorktreeReminderState {
	t.Helper()
	if err := store.SetWorktreeReminderState(&state); err != nil {
		t.Fatalf("SetWorktreeReminderState: %v", err)
	}
	persisted := store.Meta().WorktreeReminder
	if persisted == nil {
		t.Fatal("worktree reminder state was not persisted")
	}
	return *session.CloneWorktreeReminderState(persisted)
}

func testWorktreeReminderState(mode session.WorktreeReminderMode, branch, worktreePath, workspaceRoot, effectiveCWD string) session.WorktreeReminderState {
	return session.WorktreeReminderState{
		Mode: mode,
		WorktreeContext: session.WorktreeContext{
			Branch:        session.OptionalWorktreeBranch(branch),
			WorktreePath:  worktreePath,
			WorkspaceRoot: workspaceRoot,
			EffectiveCwd:  effectiveCWD,
		},
	}
}

func finalTextResponse(content string) llm.Response {
	return llm.Response{
		Assistant: llm.Message{Role: llm.RoleAssistant, Phase: textutil.Value(llm.MessagePhaseFinal), Content: textutil.Value(content)},
		Usage:     llm.Usage{WindowTokens: 200000},
	}
}

func finalOutputItemResponse(content string) llm.Response {
	return llm.Response{
		Assistant: llm.Message{Role: llm.RoleAssistant, Phase: textutil.Value(llm.MessagePhaseFinal), Content: textutil.Value(content)},
		OutputItems: []llm.ResponseItem{{
			Type:    llm.ResponseItemTypeMessage,
			Role:    textutil.Value(llm.RoleAssistant),
			Phase:   textutil.Value(llm.MessagePhaseFinal),
			Content: textutil.Value(content),
		}},
		Usage: llm.Usage{WindowTokens: 200000},
	}
}

func commentaryResponse(content string, toolCalls ...llm.ToolCall) llm.Response {
	return llm.Response{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.OptionalTrimmedString(content), Phase: textutil.Value(llm.MessagePhaseCommentary), ToolCalls: toolCalls},
		ToolCalls: toolCalls,
		Usage:     llm.Usage{WindowTokens: 200000},
	}
}

func assertModelCallCount(t *testing.T, client *fakeClient, want int) {
	t.Helper()
	if len(client.calls) != want {
		t.Fatalf("model calls = %d, want %d", len(client.calls), want)
	}
}

func messageContent(message llm.Message) string {
	if message.Content == nil {
		panic("test expected message content to be present")
	}
	return *message.Content
}
