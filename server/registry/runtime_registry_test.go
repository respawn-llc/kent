package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	testharness "core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/attentionnotify"
	"core/server/llm"
	"core/server/runtimeview"
	"core/server/sessionruntime"
	askquestion "core/server/tools"
	"core/shared/clientui"
	"core/shared/protoapi"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/textutil"
	"core/shared/workflowcontract"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

type registryRuntimeFakeClient struct{}

type registryBlockingClient struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newRegistryBlockingClient() *registryBlockingClient {
	return &registryBlockingClient{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (c *registryBlockingClient) Generate(ctx context.Context, _ llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	c.once.Do(func() { close(c.started) })
	select {
	case <-ctx.Done():
		return llm.Response{}, context.Cause(ctx)
	case <-c.release:
		return llm.Response{}, nil
	}
}

func (c *registryBlockingClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{ProviderID: "fake", SupportsResponsesAPI: true}, nil
}

type registryRetention chan struct{}

func (retention registryRetention) Close() error {
	close(retention)
	return nil
}

const (
	registryTestStepID = "22222222-2222-4222-8222-222222222222"
)

func registryTestResourceRef(sessionID string) runtimeids.SessionResourceRef {
	id, err := runtimeids.ParseSessionID(sessionID)
	if err != nil {
		panic(err)
	}
	ref := runtimeids.NewSessionResourceRef(id, 1)

	return ref
}

func registryTestResource(ref runtimeids.SessionResourceRef) sessionruntime.AgentResourceDescriptor {
	return sessionruntime.AgentResourceDescriptor{Ref: ref, State: sessionruntime.AgentResourceReady}
}

func projectPendingPromptForTest(registry *RuntimeRegistry, sessionID string, request askquestion.AskQuestionRequest) {
	projectPendingPromptResourceForTest(registry, registryTestResourceRef(sessionID), runtimeids.NewExecutionScopeID(), request, time.Now().UTC())
}

func resolvePendingPromptForTest(registry *RuntimeRegistry, sessionID string, requestID string) {
	for _, prompt := range registry.ListPendingPrompts(sessionID) {
		if prompt.Request.ToolCallID == runtimeids.ToolCallID(requestID) {
			resolvePendingPromptResourceForTest(registry, registry.authorityEntryBySession(sessionID).ref, prompt.ScopeID, requestID)
			return
		}
	}
	panic("pending prompt not found")
}

func projectPendingPromptResourceForTest(
	registry *RuntimeRegistry,
	resource runtimeids.SessionResourceRef,
	scopeID runtimeids.ExecutionScopeID,
	request askquestion.AskQuestionRequest,
	createdAt time.Time,
) {
	id := resource.SessionID().String()
	entry := registry.authorityEntryByRef(resource)
	if entry == nil {
		return
	}
	entry.publicationMu.Lock()
	if !entry.ready() {
		entry.publicationMu.Unlock()
		return
	}
	if batch := request.QuestionBatch; batch != nil && (entry.batch == nil || entry.batch.stepID != batch.StepID) {
		if err := entry.prepareBatch(batch.StepID, batch.BatchToolCallIDs); err != nil {
			panic(err)
		}
	}
	snapshot, admitted := entry.beginPrompt(scopeID, request, createdAt)
	if admitted {
		publishPendingPrompt(entry.sessionFeed, id, snapshot, pendingPromptEventPending)
		registry.publishPromptAttention(entry, snapshot)
	}
	entry.publicationMu.Unlock()
	if admitted {
		_ = registry.publishCurrentRuntimeActivity(entry)
	}
}

func resolvePendingPromptResourceForTest(
	registry *RuntimeRegistry,
	resource runtimeids.SessionResourceRef,
	scopeID runtimeids.ExecutionScopeID,
	requestID string,
) {
	id := resource.SessionID().String()
	entry := registry.authorityEntryByRef(resource)
	if entry == nil {
		return
	}
	entry.publicationMu.Lock()
	snapshot, resolved := entry.completePrompt(scopeID, requestID)
	if resolved {
		registry.finishQuestionBatchIfIdle(entry)
	}
	entry.publicationMu.Unlock()
	if resolved {
		registry.publishPromptResolution(entry, id, snapshot)
		_ = registry.publishCurrentRuntimeActivity(entry)
	}
}

func (registryRuntimeFakeClient) Generate(context.Context, llm.Request, llm.StreamCallbacks) (llm.Response, error) {
	return llm.Response{}, nil
}

func (registryRuntimeFakeClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{ProviderID: "fake", SupportsResponsesAPI: true}, nil
}

func registerResource(t *testing.T, registry *RuntimeRegistry, ref runtimeids.SessionResourceRef, engine *runtime.Engine) {
	t.Helper()
	if err := registry.ResourceReady(
		context.Background(),
		registryTestResource(ref),
		engine,
		func() (io.Closer, error) { return make(registryRetention), nil },
	); err != nil {
		t.Fatalf("register authority runtime resource %v: %v", ref, err)
	}
}

func registerReady(t *testing.T, registry *RuntimeRegistry, sessionID string, engine *runtime.Engine) {
	registerResource(t, registry, registryTestResourceRef(sessionID), engine)
}

func closeRuntime(registry *RuntimeRegistry, sessionID string, _ *runtime.Engine) {
	_ = registry.ResourceDraining(context.Background(), registryTestResource(registryTestResourceRef(sessionID)))
}

func TestSessionCatalogRouteReadFailureAllowsRegistrationRetry(t *testing.T) {
	root := t.TempDir()
	store := testharness.OpenStore(t, root)
	s := newRegistryTestSession(t, root, "workspace", t.TempDir())
	log, err := s.MaterializeEventLog()
	if err != nil {
		t.Fatal(err)
	}
	engine, err := runtime.New(s, log, registryRuntimeFakeClient{}, askquestion.NewRegistry(), runtime.Config{
		Model: "gpt-6-sol", ThinkingLevel: "medium", ProjectWorkspaceContextReader: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	registry := NewRuntimeRegistry(store).WithSessionGroupPublisher(func(context.Context, string, workflowcontract.SessionGroupEntry) error {
		return nil
	})
	ref := registryTestResourceRef(engine.SessionID())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ready := func(ctx context.Context) error {
		return registry.ResourceReady(ctx, registryTestResource(ref), engine, func() (io.Closer, error) {
			return make(registryRetention), nil
		})
	}
	if err := ready(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("registration after a canceled route read returned %v", err)
	}
	if err := ready(t.Context()); !errors.Is(err, sessioncontract.ErrSessionNotFound) {
		t.Fatalf("registration with a missing route returned %v", err)
	}
	testharness.ImportSessionProjectWorkspaceContext(t, store, s)
	registerResource(t, registry, ref, engine)
	closeRuntime(registry, engine.SessionID(), engine)
}

func TestSubscribeSessionTranscriptFailsExecutionTargetResolution(t *testing.T) {
	registry := NewRuntimeRegistry(nil)
	engine := newRegistryTestRuntime(t, nil)
	watching := make(registryRetention)
	if err := registry.ResourceReady(t.Context(), registryTestResource(registryTestResourceRef(engine.SessionID())), engine, func() (io.Closer, error) {
		return watching, nil
	}); err != nil {
		t.Fatal(err)
	}
	registry.WithExecutionTargetResolver(func(context.Context, string) (*worktreepb.SessionExecutionTarget, error) {
		return nil, errors.New("execution target unavailable")
	})

	if _, err := registry.SubscribeSessionTranscript(context.Background(), &transcriptpb.SubscribeRequest{
		SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: engine.SessionID()}},
	}); err == nil {
		t.Fatal("subscription succeeded despite execution-target resolution failure")
	}
	select {
	case <-watching:
	default:
		t.Fatal("failed hydration kept watching Runtime")
	}
}

func TestSubscriptionAndPromptResolutionWithPendingPromptDoNotDeadlock(t *testing.T) {
	registry := NewRuntimeRegistry(nil)
	engine := newRegistryTestRuntime(t, nil)
	ref := registryTestResourceRef(engine.SessionID())
	registerResource(t, registry, ref, engine)
	scopeID := runtimeids.NewExecutionScopeID()
	projectPendingPromptResourceForTest(registry, ref, scopeID, askquestion.AskQuestionRequest{
		ToolCallID: "ask-1",
		StepID:     registryTestStepID,
		Question:   "Continue?",
	}, time.Now().UTC())

	hydrationResolverStarted := make(chan struct{})
	releaseHydrationResolver := make(chan struct{})
	registry.WithExecutionTargetResolver(func(context.Context, string) (*worktreepb.SessionExecutionTarget, error) {
		close(hydrationResolverStarted)
		<-releaseHydrationResolver
		return nil, nil
	})
	type subscriptionResult struct {
		sub serverapi.TranscriptSubscription
		err error
	}
	subscriptionDone := make(chan subscriptionResult, 1)
	go func() {
		sub, err := registry.SubscribeSessionTranscript(context.Background(), &transcriptpb.SubscribeRequest{
			SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: engine.SessionID()}},
		})
		subscriptionDone <- subscriptionResult{sub: sub, err: err}
	}()
	<-hydrationResolverStarted
	resolutionDone := make(chan struct{})
	go func() {
		resolvePendingPromptResourceForTest(registry, ref, scopeID, "ask-1")
		close(resolutionDone)
	}()
	close(releaseHydrationResolver)
	result := <-subscriptionDone
	if result.err != nil {
		t.Fatalf("subscribe: %v", result.err)
	}
	defer func() { _ = result.sub.Close() }()
	if message := nextTranscriptMessage(t, result.sub); message.Event.GetHydration() == nil {
		t.Fatalf("first message = %+v, want hydration", message)
	}
	var resolved bool
	for !resolved {
		message, err := result.sub.Next(context.Background())
		if err != nil {
			t.Fatalf("read after hydration: %v", err)
		}
		if message.Event.GetPrompt() != nil {
			prompt := message.Event.GetPrompt()
			resolved = prompt.Status == transcriptpb.PromptStatus_PROMPT_STATUS_RESOLVED
		}
	}
	<-resolutionDone
}

func TestRuntimeReadModelPublicationWaitsForHydrationAdmission(t *testing.T) {
	registry := NewRuntimeRegistry(nil)
	engine := newRegistryTestRuntime(t, nil)
	registerReady(t, registry, engine.SessionID(), engine)
	update, err := registry.RuntimeReadModelFeedSnapshot(context.Background(), engine.SessionID())
	if err != nil {
		t.Fatalf("read runtime model: %v", err)
	}
	hydrationResolverStarted := make(chan struct{})
	releaseHydrationResolver := make(chan struct{})
	registry.WithExecutionTargetResolver(func(context.Context, string) (*worktreepb.SessionExecutionTarget, error) {
		close(hydrationResolverStarted)
		<-releaseHydrationResolver
		return nil, nil
	})
	subscriptionDone := make(chan error, 1)
	go func() {
		_, subscribeErr := registry.SubscribeSessionTranscript(context.Background(), &transcriptpb.SubscribeRequest{
			SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: engine.SessionID()}},
		})
		subscriptionDone <- subscribeErr
	}()
	<-hydrationResolverStarted

	entry := registry.authorityEntryBySession(engine.SessionID())
	if entry == nil {
		t.Fatal("authority entry missing")
	}
	publicationAttempted := make(chan struct{})
	publicationDone := make(chan struct{})
	go func() {
		if entry.sessionFeed.mu.TryLock() {
			entry.sessionFeed.mu.Unlock()
			t.Error("sequencer was not held by hydration builder")
		}
		close(publicationAttempted)
		registry.PublishRuntimeReadModelUpdate(engine.SessionID(), update)
		close(publicationDone)
	}()
	<-publicationAttempted
	select {
	case <-publicationDone:
		t.Fatal("runtime read-model publication passed hydration admission")
	default:
	}
	close(releaseHydrationResolver)
	if err := <-subscriptionDone; err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	<-publicationDone
}

func newRegistryTestRuntime(t *testing.T, onEvent func(runtime.Event)) *runtime.Engine {
	t.Helper()
	return newRegistryRuntime(t, registryRuntimeFakeClient{}, askquestion.NewRegistry(), runtime.Config{Model: "gpt-6-sol", ThinkingLevel: "medium"}, func(_ *runtime.Engine, evt runtime.Event) {
		if onEvent != nil {
			onEvent(evt)
		}
	})
}

func newRegistryRuntime(t *testing.T, client llm.Client, toolRegistry *askquestion.Registry, cfg runtime.Config, onEvent func(*runtime.Engine, runtime.Event)) *runtime.Engine {
	t.Helper()
	store := newRegistryTestSession(t, t.TempDir(), "workspace", t.TempDir())
	if cfg.ProjectWorkspaceContextReader == nil {
		metadataStore := testharness.OpenStore(t, filepath.Dir(store.Dir()))
		testharness.ImportSessionProjectWorkspaceContext(t, metadataStore, store)
		cfg.ProjectWorkspaceContextReader = metadataStore
	}
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize event log: %v", err)
	}
	var engine *runtime.Engine
	cfg.OnEvent = func(evt runtime.Event) {
		if onEvent != nil {
			onEvent(engine, evt)
		}
	}
	engine, err = runtime.New(store, eventLog, client, toolRegistry, cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	return engine
}

func TestAuthorityRuntimeDrainClosesSubscriptionsAndWatching(t *testing.T) {
	for _, terminal := range []string{"drain", "close", "cancel", "overflow"} {
		t.Run(terminal, func(t *testing.T) {
			registry := NewRuntimeRegistry(nil)
			engine := newRegistryTestRuntime(t, nil)
			watching := make(registryRetention)
			ref := registryTestResourceRef(engine.SessionID())
			if err := registry.ResourceReady(context.Background(), registryTestResource(ref), engine, func() (io.Closer, error) {
				return watching, nil
			}); err != nil {
				t.Fatalf("register authority runtime resource: %v", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			sub, err := registry.SubscribeSessionTranscript(ctx, &transcriptpb.SubscribeRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: engine.SessionID()}}})
			if err != nil {
				t.Fatalf("subscribe authority transcript: %v", err)
			}
			wantErr := io.EOF
			switch terminal {
			case "drain":
				if err := registry.ResourceDraining(context.Background(), registryTestResource(ref)); err != nil {
					t.Fatalf("drain authority runtime resource: %v", err)
				}
			case "close":
				if err := sub.Close(); err != nil {
					t.Fatal(err)
				}
			case "cancel":
				cancel()
				wantErr = context.Canceled
			case "overflow":
				for range transcriptSubscriptionBufferSize + 1 {
					if err := registry.PublishSessionStatus(engine.SessionID()); err != nil {
						t.Fatal(err)
					}
				}
				wantErr = serverapi.ErrStreamGap
			}
			select {
			case <-watching:
			case <-time.After(time.Second):
				t.Fatal("terminal subscription kept watching Runtime")
			}
			var lastMessage *transcriptpb.Message
			var nextErr error
			for nextErr == nil {
				var message *transcriptpb.Message
				message, nextErr = sub.Next(context.Background())
				if nextErr == nil {
					lastMessage = message
				}
			}
			if !errors.Is(nextErr, wantErr) {
				t.Fatalf("subscription close error = %v, want %v", nextErr, wantErr)
			}
			if terminal != "drain" {
				return
			}
			if lastMessage == nil || lastMessage.Event == nil {
				t.Fatalf("no transcript message was delivered before EOF")
			}
			if lastMessage.Event.GetRuntimeReadModelUpdate() == nil ||
				lastMessage.Event.GetRuntimeReadModelUpdate().Activity.State != runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE {
				t.Fatalf("last transcript message before EOF = %+v, want unavailable runtime read-model update", lastMessage)
			}
		})
	}
}

func TestSessionTranscriptSubscriptionEstablishmentMayFinishWithTerminalDrain(t *testing.T) {
	registry := NewRuntimeRegistry(nil)
	engine := newRegistryTestRuntime(t, nil)
	ref := registryTestResourceRef(engine.SessionID())
	registerResource(t, registry, ref, engine)
	hydrationResolverStarted := make(chan struct{})
	releaseHydrationResolver := make(chan struct{})
	registry.WithExecutionTargetResolver(func(context.Context, string) (*worktreepb.SessionExecutionTarget, error) {
		close(hydrationResolverStarted)
		<-releaseHydrationResolver
		return nil, nil
	})
	type subscriptionResult struct {
		sub serverapi.TranscriptSubscription
		err error
	}
	subscriptionDone := make(chan subscriptionResult, 1)
	go func() {
		sub, err := registry.SubscribeSessionTranscript(t.Context(), &transcriptpb.SubscribeRequest{
			SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: engine.SessionID()}},
		})
		subscriptionDone <- subscriptionResult{sub: sub, err: err}
	}()
	<-hydrationResolverStarted
	drainDone := make(chan error, 1)
	go func() {
		drainDone <- registry.ResourceDraining(t.Context(), registryTestResource(ref))
	}()
	close(releaseHydrationResolver)

	result := <-subscriptionDone
	if result.err != nil {
		t.Fatalf("SubscribeSessionTranscript: %v", result.err)
	}
	defer func() { _ = result.sub.Close() }()
	var last *transcriptpb.Message
	var versions []*runtimepb.ReadModelVersion
	for {
		message, err := result.sub.Next(t.Context())
		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("terminal subscription error = %v, want EOF", err)
			}
			break
		}
		if update := message.Event.GetHydration().GetRuntimeReadModelUpdate(); update != nil {
			versions = append(versions, update.Version)
		} else if update := message.Event.GetRuntimeReadModelUpdate(); update != nil {
			versions = append(versions, update.Version)
		}
		last = message
	}
	if last == nil || last.Event.GetRuntimeReadModelUpdate() == nil ||
		last.Event.GetRuntimeReadModelUpdate().Activity.State != runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE {
		t.Fatalf("last message before EOF = %+v, want unavailable Runtime Activity", last)
	}
	for _, prior := range versions[:len(versions)-1] {
		if !protoapi.ReadModelVersionNewerThan(last.Event.GetRuntimeReadModelUpdate().Version, prior) {
			t.Fatalf("terminal activity version %v superseded by %v", last.Event.GetRuntimeReadModelUpdate().Version, prior)
		}
	}
	if err := <-drainDone; err != nil {
		t.Fatalf("ResourceDraining: %v", err)
	}
}

func TestSessionSettingPublicationWithoutRegistryIsNoOp(t *testing.T) {
	var registry *RuntimeRegistry
	for _, feedback := range []*transcriptpb.SessionSettingFeedback{nil, {}} {
		if err := registry.PublishSessionSettingFeedback(runtimeids.NewSessionID().String(), feedback); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSessionSettingPublicationBatchesAuthoritativeStateBeforeFeedback(t *testing.T) {
	registry := NewRuntimeRegistry(nil)
	store := newRegistryTestSession(t, t.TempDir(), "workspace", t.TempDir())
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		t.Fatal(err)
	}
	engine, err := runtime.New(store, eventLog, registryRuntimeFakeClient{}, askquestion.NewRegistry(), runtime.Config{Model: "gpt-6-sol", ThinkingLevel: "medium"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	registerReady(t, registry, engine.SessionID(), engine)
	subscription, err := registry.SubscribeSessionTranscript(t.Context(), &transcriptpb.SubscribeRequest{
		SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: engine.SessionID()}},
	})
	if err != nil {
		t.Fatalf("SubscribeSessionTranscript: %v", err)
	}
	if message := nextTranscriptMessage(t, subscription); message.Event.GetHydration() == nil {
		t.Fatalf("first message payload = %T, want hydration", message.Event.Payload)
	}

	name := "renamed"
	if err := store.SetName(&name); err != nil {
		t.Fatal(err)
	}
	feedback := &transcriptpb.SessionSettingFeedback{
		Changed: true, Value: &transcriptpb.SessionSettingFeedback_SessionName{SessionName: &emptypb.Empty{}},
	}
	if err := registry.PublishSessionSettingFeedback(engine.SessionID(), feedback); err != nil {
		t.Fatal(err)
	}
	state := nextTranscriptMessage(t, subscription)
	publishedFeedback := nextTranscriptMessage(t, subscription)
	if state.Event.GetSessionIdentity() == nil ||
		publishedFeedback.Event.GetSessionSettingFeedback() == nil ||
		publishedFeedback.Sequence != state.Sequence+1 ||
		!proto.Equal(publishedFeedback.Event.GetSessionSettingFeedback(), feedback) {
		t.Fatalf("setting publication order = state %+v, feedback %+v", state, publishedFeedback)
	}

	enabled := false
	if _, _, err := engine.SetAutoCompactionEnabled(t.Context(), enabled); err != nil {
		t.Fatal(err)
	}
	for _, feedback := range []*transcriptpb.SessionSettingFeedback{
		{Value: &transcriptpb.SessionSettingFeedback_AutoCompaction{AutoCompaction: enabled}},
		{Value: &transcriptpb.SessionSettingFeedback_Thinking{Thinking: "medium"}},
		{Value: &transcriptpb.SessionSettingFeedback_FastMode{FastMode: false}},
		{Value: &transcriptpb.SessionSettingFeedback_Supervisor{Supervisor: "off"}},
		{Value: &transcriptpb.SessionSettingFeedback_Questions{Questions: false}},
	} {
		for _, changed := range []bool{false, true} {
			feedback.Changed = changed
			if err := registry.PublishSessionSettingFeedback(engine.SessionID(), feedback); err != nil {
				t.Fatal(err)
			}
			state = nextTranscriptMessage(t, subscription)
			publishedFeedback = nextTranscriptMessage(t, subscription)
			if state.Event.GetSessionStatus() == nil ||
				publishedFeedback.Event.GetSessionSettingFeedback() == nil ||
				publishedFeedback.Sequence != state.Sequence+1 ||
				!proto.Equal(publishedFeedback.Event.GetSessionSettingFeedback(), feedback) {
				t.Fatalf("setting publication order = state %+v, feedback %+v", state, publishedFeedback)
			}
		}
	}
	for _, invalid := range []*transcriptpb.SessionSettingFeedback{
		nil,
		{},
		{Value: &transcriptpb.SessionSettingFeedback_Thinking{Thinking: " medium "}},
		{Value: &transcriptpb.SessionSettingFeedback_Supervisor{Supervisor: "unknown"}},
	} {
		if err := registry.PublishSessionSettingFeedback(engine.SessionID(), invalid); err == nil {
			t.Fatalf("invalid feedback %v accepted", invalid)
		}
	}
}

func TestSessionTranscriptSubscriptionWaitsForReplacementRuntime(t *testing.T) {
	engine := newRegistryTestRuntime(t, nil)
	synctest.Test(t, func(t *testing.T) {
		registry := NewRuntimeRegistry(nil)
		sessionID, err := runtimeids.ParseSessionID(engine.SessionID())
		if err != nil {
			t.Fatalf("parse runtime Session ID: %v", err)
		}
		firstRef := runtimeids.NewSessionResourceRef(sessionID, 1)

		registerResource(t, registry, firstRef, engine)
		first := subscribeTranscriptForTest(t, registry, engine.SessionID())
		_ = nextTranscriptMessage(t, first)
		if err := registry.ResourceDraining(context.Background(), registryTestResource(firstRef)); err != nil {
			t.Fatalf("drain first runtime resource: %v", err)
		}
		for {
			if _, err := first.Next(context.Background()); err != nil {
				if !errors.Is(err, io.EOF) {
					t.Fatalf("first subscription close error = %v, want EOF", err)
				}
				break
			}
		}

		type subscribeResult struct {
			sub serverapi.TranscriptSubscription
			err error
		}
		result := make(chan subscribeResult, 1)
		subscribeCtx, cancelSubscribe := context.WithCancel(context.Background())
		defer cancelSubscribe()
		go func() {
			sub, err := registry.SubscribeSessionTranscript(
				subscribeCtx,
				&transcriptpb.SubscribeRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: engine.SessionID()}}},
			)
			result <- subscribeResult{sub: sub, err: err}
		}()
		synctest.Wait()
		select {
		case got := <-result:
			t.Fatalf("replacement subscription returned before runtime wake: %+v", got)
		default:
		}

		secondRef := runtimeids.NewSessionResourceRef(sessionID, 2)

		registerResource(t, registry, secondRef, engine)
		t.Cleanup(func() {
			_ = registry.ResourceDraining(context.Background(), registryTestResource(secondRef))
		})
		got := <-result
		if got.err != nil {
			t.Fatalf("replacement subscription: %v", got.err)
		}
		replacement := got.sub
		defer func() { _ = replacement.Close() }()
		if hydration := nextTranscriptMessage(t, replacement); hydration.Event.GetHydration() == nil {
			t.Fatalf("replacement first message = %+v, want hydration", hydration)
		}
	})
}

func TestSessionTranscriptSubscriptionRacingInitialRuntimeReadyHydrates(t *testing.T) {
	engine := newRegistryTestRuntime(t, nil)
	synctest.Test(t, func(t *testing.T) {
		registry := NewRuntimeRegistry(nil)
		type subscribeResult struct {
			sub serverapi.TranscriptSubscription
			err error
		}
		result := make(chan subscribeResult, 1)
		subscribeCtx, cancelSubscribe := context.WithCancel(context.Background())
		defer cancelSubscribe()
		go func() {
			sub, err := registry.SubscribeSessionTranscript(
				subscribeCtx,
				&transcriptpb.SubscribeRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: engine.SessionID()}}},
			)
			result <- subscribeResult{sub: sub, err: err}
		}()
		synctest.Wait()
		select {
		case got := <-result:
			t.Fatalf("initial subscription returned before runtime wake: %+v", got)
		default:
		}

		registerReady(t, registry, engine.SessionID(), engine)
		t.Cleanup(func() {
			_ = registry.ResourceDraining(
				context.Background(),
				registryTestResource(registryTestResourceRef(engine.SessionID())),
			)
		})
		got := <-result
		if got.err != nil {
			t.Fatalf("initial subscription after runtime wake: %v", got.err)
		}
		subscription := got.sub
		defer func() { _ = subscription.Close() }()
		if hydration := nextTranscriptMessage(t, subscription); hydration.Event.GetHydration() == nil {
			t.Fatalf("initial first message = %+v, want hydration", hydration)
		}
	})
}

func TestSessionTranscriptSubscriptionWaitStopsWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		registry := NewRuntimeRegistry(nil)
		sessionID := runtimeids.NewSessionID().String()
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			_, err := registry.SubscribeSessionTranscript(
				ctx,
				&transcriptpb.SubscribeRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: sessionID}}},
			)
			result <- err
		}()
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("unavailable transcript subscription returned before cancellation: %v", err)
		default:
		}

		cancel()
		err := <-result
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled transcript subscription error = %v, want context cancellation", err)
		}
	})
}

func TestSessionTranscriptSubscriptionBoundaryRejectsMissingSession(t *testing.T) {
	err := protoapi.Validate(&transcriptpb.SubscribeRequest{})
	if err == nil {
		t.Fatal("missing Session subscription did not fail")
	}
}

func TestAuthorityRuntimeDrainCannotRestoreAggregateActivityAfterTerminalState(t *testing.T) {
	registry := NewRuntimeRegistry(nil)
	engine := newRegistryTestRuntime(t, nil)
	ref := registryTestResourceRef(engine.SessionID())
	if err := registry.ResourceReady(context.Background(), registryTestResource(ref), engine, func() (io.Closer, error) {
		return make(registryRetention), nil
	}); err != nil {
		t.Fatalf("register authority runtime resource: %v", err)
	}
	sub := subscribeTranscriptForTest(t, registry, engine.SessionID())
	defer func() { _ = sub.Close() }()
	_ = nextTranscriptMessage(t, sub)
	notifications := make(chan bool, 3)
	registry.SetSleepObserver(func(active bool) { notifications <- active })
	defer registry.SetSleepObserver(nil)

	if err := registry.ResourceDraining(context.Background(), registryTestResource(ref)); err != nil {
		t.Fatalf("drain authority runtime resource: %v", err)
	}
	if active := receiveSleepObserverState(t, notifications); !active {
		t.Fatal("expected draining runtime to activate aggregate activity")
	}
	if active := receiveSleepObserverState(t, notifications); active {
		t.Fatal("expected terminal runtime state to clear aggregate activity")
	}

	publishRunState(registry, engine.SessionID(), true)
	assertNoSleepObserverState(t, notifications)
}

func TestAuthorityEventFeedProjectsExactResourceGeneration(t *testing.T) {
	registry := NewRuntimeRegistry(nil)
	engine := newRegistryTestRuntime(t, nil)
	ref := registryTestResourceRef(engine.SessionID())
	registerReady(t, registry, engine.SessionID(), engine)
	t.Cleanup(func() { closeRuntime(registry, engine.SessionID(), engine) })
	sub := subscribeTranscriptForTest(t, registry, engine.SessionID())
	t.Cleanup(func() { _ = sub.Close() })
	_ = nextTranscriptMessage(t, sub)

	staleRef := runtimeids.NewSessionResourceRef(ref.SessionID(), ref.Generation()+1)

	registry.PublishAuthorityRuntimeEvent(staleRef, runtime.Event{
		Kind:                       runtime.EventAssistantMessage,
		StepID:                     textutil.Value(registryTestStepID),
		Message:                    llm.Message{Role: llm.RoleAssistant, Phase: textutil.Value(llm.MessagePhaseFinal), Content: textutil.Value("stale authority event")},
		CommittedTranscriptChanged: true,
	})
	registry.PublishAuthorityRuntimeEvent(ref, runtime.Event{
		Kind:                       runtime.EventAssistantMessage,
		StepID:                     textutil.Value(registryTestStepID),
		Message:                    llm.Message{Role: llm.RoleAssistant, Phase: textutil.Value(llm.MessagePhaseFinal), Content: textutil.Value("authority event")},
		CommittedTranscriptChanged: true,
		CommittedProvenance:        &runtime.TranscriptCommittedRowProvenance{EventSequence: 1},
	})
	message := nextTranscriptMessage(t, sub)
	if message.Event.GetCommittedRow() == nil {
		t.Fatalf("authority event projection = %+v", message)
	}

	outcome := clientui.WorktreeTransitionOutcome{
		OperationID: clientui.NewWorktreeTransitionID(),
		Transition:  clientui.WorktreeTransitionEnter,
		State:       clientui.WorktreeTransitionCompleted,
	}
	registry.PublishWorktreeTransitionOutcome(engine.SessionID(), outcome)

	message = nextTranscriptMessageOfKind[*transcriptpb.Event_WorktreeTransitionOutcome](t, sub)
	projected := message.Event.GetWorktreeTransitionOutcome()
	if projected.OperationId != outcome.OperationID.String() {
		t.Fatalf("worktree transition projection = %+v, want %+v", projected, outcome)
	}

	dirtyCount := 2
	failed := clientui.WorktreeTransitionOutcome{
		OperationID: clientui.NewWorktreeTransitionID(),
		Transition:  clientui.WorktreeTransitionDelete,
		State:       clientui.WorktreeTransitionFailed,
		Failure: &clientui.WorktreeTransitionFailure{
			Diagnostic: "delete precondition",
			DeletePrecondition: &clientui.WorktreeDirtyState{
				Kind:           clientui.WorktreeDirtyStateDirty,
				DirtyFileCount: &dirtyCount,
			},
		},
	}
	registry.PublishWorktreeTransitionOutcome(engine.SessionID(), failed)
	message = nextTranscriptMessageOfKind[*transcriptpb.Event_WorktreeTransitionOutcome](t, sub)
	projected = message.Event.GetWorktreeTransitionOutcome()
	if projected.DeletePrecondition == nil ||
		projected.DeletePrecondition.DirtyState.Kind != worktreepb.DirtyStateKind_DIRTY_STATE_DIRTY ||
		projected.DeletePrecondition.DirtyState.DirtyFileCount == nil ||
		*projected.DeletePrecondition.DirtyState.DirtyFileCount != int32(dirtyCount) {
		t.Fatalf("typed delete precondition projection = %+v, want dirty count %d", projected, dirtyCount)
	}
}

func TestTranscriptHydrationRetiresStepOwnedStateWhenCanonicalRuntimeBecomesIdle(t *testing.T) {
	registry := NewRuntimeRegistry(nil)
	engine := newRegistryTestRuntime(t, nil)
	ref := registryTestResourceRef(engine.SessionID())
	registerReady(t, registry, engine.SessionID(), engine)
	t.Cleanup(func() { closeRuntime(registry, engine.SessionID(), engine) })

	publishRunState(registry, engine.SessionID(), true)
	if err := registry.PublishAuthorityRuntimeEvent(ref, runtime.Event{
		Kind:   runtime.EventRunStateChanged,
		StepID: textutil.Value(registryTestStepID),
		RunState: &runtime.RunState{
			ActiveKind: runtime.ActiveKindUserTurn,
			Status:     runtime.RunStatusRunning,
			StartedAt:  time.Now().UTC(),
		},
	}); err != nil {
		t.Fatalf("publish running step state: %v", err)
	}
	if err := registry.PublishAuthorityRuntimeEvent(ref, runtime.Event{
		Kind:   runtime.EventReasoningDelta,
		StepID: textutil.Value(registryTestStepID),
		ReasoningDelta: &llm.ReasoningSummaryDelta{
			SourceCoordinate: &llm.ReasoningSourceCoordinate{
				OutputIndex: func() *int64 { value := int64(0); return &value }(),
				PartIndex:   func() *int64 { value := int64(0); return &value }(),
			},
			ItemIdentity: func() *llm.ReasoningItemIdentity {
				part := int64(0)
				return &llm.ReasoningItemIdentity{ItemID: "planning", PartIndex: &part}
			}(),
			Text: "Planning the next action",
		},
		ReasoningTraceIdentity: &runtime.TranscriptReasoningTraceIdentity{
			Provider: func() *llm.ReasoningItemIdentity {
				part := int64(0)
				return &llm.ReasoningItemIdentity{ItemID: "planning", PartIndex: &part}
			}(),
		},
	}); err != nil {
		t.Fatalf("publish active reasoning: %v", err)
	}
	if err := registry.PublishAuthorityRuntimeEvent(ref, runtime.Event{
		Kind:       runtime.EventCompactionStarted,
		StepID:     textutil.Value(registryTestStepID),
		Compaction: &runtime.CompactionStatus{Mode: "auto", Count: 1},
	}); err != nil {
		t.Fatalf("publish active compaction: %v", err)
	}
	if err := registry.PublishAuthorityRuntimeEvent(ref, runtime.Event{
		Kind:   runtime.EventToolCallStarted,
		StepID: textutil.Value(registryTestStepID),
		ToolCall: &runtime.TranscriptLiveToolStart{
			StepID: registryTestStepID, ToolCallID: "tool-1", ToolName: "exec_command",
		},
	}); err != nil {
		t.Fatalf("publish in-flight tool: %v", err)
	}
	publishRunState(registry, engine.SessionID(), false)

	sub := subscribeTranscriptForTest(t, registry, engine.SessionID())
	defer func() { _ = sub.Close() }()
	hydration := nextTranscriptMessage(t, sub)
	payload := hydration.Event.GetHydration()
	if payload.RuntimeReadModelUpdate.Activity.ActiveStep != nil {
		t.Fatalf(
			"hydrated active step = %+v, want none after canonical runtime became idle",
			payload.RuntimeReadModelUpdate.Activity.ActiveStep,
		)
	}
	if payload.ActiveThinkingStatus != nil || len(payload.ActiveReasoningTraces) != 0 {
		t.Fatalf(
			"hydrated active reasoning = status %+v traces %+v, want none after canonical runtime became idle",
			payload.ActiveThinkingStatus, payload.ActiveReasoningTraces,
		)
	}
	if payload.ActiveCompaction != nil {
		t.Fatalf(
			"hydrated active compaction = %+v, want none after canonical runtime became idle",
			payload.ActiveCompaction,
		)
	}
	if len(payload.InFlightTools) != 0 {
		t.Fatalf(
			"hydrated in-flight tools = %+v, want none after canonical runtime became idle",
			payload.InFlightTools,
		)
	}
}

func TestExecutionPromptProjectionRetainsExactAuthorityGeneration(t *testing.T) {
	registry := NewRuntimeRegistry(nil)
	engine := newRegistryTestRuntime(t, nil)
	sessionID := engine.SessionIdentity().ID
	predecessor := registryTestResourceRef(sessionID.String())
	successor := runtimeids.NewSessionResourceRef(sessionID, 2)

	predecessorScope := runtimeids.NewExecutionScopeID()
	successorScope := runtimeids.NewExecutionScopeID()
	request := askquestion.AskQuestionRequest{ToolCallID: "ask-1", StepID: registryTestStepID, Question: "Proceed?"}

	registerResource(t, registry, predecessor, engine)
	projectPendingPromptResourceForTest(registry, predecessor, predecessorScope, request, time.Now().UTC())
	if err := registry.ResourceDraining(context.Background(), registryTestResource(predecessor)); err != nil {
		t.Fatalf("drain predecessor: %v", err)
	}
	registerResource(t, registry, successor, engine)
	t.Cleanup(func() { _ = registry.ResourceDraining(context.Background(), registryTestResource(successor)) })
	projectPendingPromptResourceForTest(registry, successor, successorScope, request, time.Now().UTC())
	projectPendingPromptResourceForTest(registry, predecessor, predecessorScope, request, time.Now().UTC())
	resolvePendingPromptResourceForTest(registry, predecessor, predecessorScope, string(request.ToolCallID))

	items := registry.ListPendingPrompts(sessionID.String())
	if len(items) != 1 || registry.authorityEntryBySession(sessionID.String()).ref != successor || items[0].ScopeID != successorScope {
		t.Fatalf("pending prompts after stale resolution = %+v, want exact successor", items)
	}
}

func TestResourceDrainingResolvesPendingPromptBeforeClosingStreams(t *testing.T) {
	broker := attentionnotify.NewBroker()
	registry := NewRuntimeRegistry(testharness.OpenStore(t, t.TempDir())).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	engine := newRegistryTestRuntime(t, nil)
	ref := registryTestResourceRef(engine.SessionID())
	registerResource(t, registry, ref, engine)

	transcriptSub := subscribeTranscriptForTest(t, registry, engine.SessionID())
	defer func() { _ = transcriptSub.Close() }()
	_ = nextTranscriptMessage(t, transcriptSub)
	attentionSub, err := registry.SubscribeSessionAttentionNotifications(
		context.Background(),
		&attentionpb.SubscribeRequest{SessionId: engine.SessionID()},
	)
	if err != nil {
		t.Fatalf("subscribe session attention notifications: %v", err)
	}
	defer func() { _ = attentionSub.Close() }()

	scopeID := runtimeids.NewExecutionScopeID()
	request := askquestion.AskQuestionRequest{
		ToolCallID: "ask-draining",
		StepID:     registryTestStepID,
		Question:   "Proceed?",
	}
	projectPendingPromptResourceForTest(registry, ref, scopeID, request, time.Now().UTC())
	pendingTranscript := nextTranscriptMessageOfKind[*transcriptpb.Event_Prompt](t, transcriptSub)
	pendingPrompt := pendingTranscript.Event.GetPrompt()
	if pendingPrompt.Status != transcriptpb.PromptStatus_PROMPT_STATUS_PENDING ||
		pendingPrompt.GetQuestion().ToolCallId != "ask-draining" {
		t.Fatalf("pending transcript prompt = %+v", pendingPrompt)
	}
	pendingAttention := nextRegistryAttentionEvent(t, attentionSub)
	if pendingAttention.GetPending() == nil {
		t.Fatalf("pending attention event = %+v", pendingAttention)
	}

	if err := registry.ResourceDraining(context.Background(), registryTestResource(ref)); err != nil {
		t.Fatalf("drain resource: %v", err)
	}

	resolvedTranscript := nextTranscriptMessageOfKind[*transcriptpb.Event_Prompt](t, transcriptSub)
	resolvedPrompt := resolvedTranscript.Event.GetPrompt()
	if resolvedPrompt.Status != transcriptpb.PromptStatus_PROMPT_STATUS_RESOLVED ||
		resolvedPrompt.GetQuestion().ToolCallId != "ask-draining" {
		t.Fatalf("resolved transcript prompt = %+v", resolvedPrompt)
	}
	resolvedAttention, err := attentionSub.Next(t.Context())
	if err != nil {
		t.Fatalf("next resolved attention event: %v", err)
	}
	if resolvedAttention.GetResolved() == nil ||
		resolvedAttention.GetResolved().Id.Kind != attentionpb.Kind_ATTENTION_KIND_QUESTION ||
		resolvedAttention.GetResolved().Id.Uuid != "ask-draining" {
		t.Fatalf("resolved attention event = %+v", resolvedAttention)
	}
	if prompts := registry.ListPendingPrompts(engine.SessionID()); len(prompts) != 0 {
		t.Fatalf("pending prompts after draining = %+v, want none", prompts)
	}

	resolvePendingPromptResourceForTest(registry, ref, scopeID, string(request.ToolCallID))
}

func TestPromptProjectionPreservesOrderedAccessTargets(t *testing.T) {
	targets := []clientui.FileAccessTarget{{RequestedPath: "alias/first", ResolvedPath: "/outside/target"}, {RequestedPath: "alias/second", ResolvedPath: "/outside/target"}}
	for _, eventType := range []pendingPromptEventType{pendingPromptEventPending, pendingPromptEventResolved} {
		got, err := transcriptPendingPromptFromSnapshot(runtimeids.NewSessionID().String(), runtimeview.PendingPromptSnapshot{
			CreatedAt: time.Now().UTC(),
			Request: askquestion.AskQuestionRequest{
				ToolCallID: "approval-1", StepID: registryTestStepID, Approval: true, AccessTargets: targets,
				ApprovalOptions: []askquestion.AskQuestionApprovalOption{{Decision: askquestion.AskQuestionApprovalDecision(clientui.ApprovalDecisionAllowOnce)}},
			},
		}, eventType)
		if err != nil {
			t.Fatal(err)
		}
		actual := got.GetApproval().AccessTargets
		if len(actual) != len(targets) {
			t.Fatalf("%v prompt access targets = %+v, want %+v", eventType, actual, targets)
		}
		for i, target := range targets {
			if actual[i].RequestedPath != target.RequestedPath || actual[i].ResolvedPath != target.ResolvedPath {
				t.Fatalf("%v prompt access target %d = %+v, want %+v", eventType, i, actual[i], target)
			}
		}
	}
}

func TestRuntimeRegistryAggregatesSleepObserverAcrossAuthorityResources(t *testing.T) {
	registry := NewRuntimeRegistry(nil)
	engineA := newRegistryTestRuntime(t, nil)
	engineB := newRegistryTestRuntime(t, nil)
	sessionA := engineA.SessionID()
	sessionB := engineB.SessionID()
	registerReady(t, registry, sessionA, engineA)
	registerReady(t, registry, sessionB, engineB)
	t.Cleanup(func() { closeRuntime(registry, sessionA, engineA) })
	t.Cleanup(func() { closeRuntime(registry, sessionB, engineB) })
	notifications := make(chan bool, 2)
	registry.SetSleepObserver(func(active bool) { notifications <- active })
	defer registry.SetSleepObserver(nil)

	publishRunState(registry, sessionA, true)
	publishRunState(registry, sessionB, true)
	publishRunState(registry, sessionA, false)
	if active := receiveSleepObserverState(t, notifications); !active {
		t.Fatal("expected aggregate active notification")
	}
	assertNoSleepObserverState(t, notifications)
	publishRunState(registry, sessionB, false)
	if active := receiveSleepObserverState(t, notifications); active {
		t.Fatal("expected aggregate idle notification")
	}
}

func receiveSleepObserverState(t *testing.T, notifications <-chan bool) bool {
	t.Helper()
	return <-notifications
}

func assertNoSleepObserverState(t *testing.T, notifications <-chan bool) {
	t.Helper()
	select {
	case active := <-notifications:
		t.Fatalf("unexpected sleep observer notification: %v", active)
	default:
	}
}

func publishRunState(registry *RuntimeRegistry, sessionID string, running bool) {
	activity := &runtimepb.Activity{
		State:          runtimepb.ActivityState_RUNTIME_ACTIVITY_REGISTERED_IDLE,
		Reviewer:       runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE,
		QueueAccepting: true,
	}
	if running {
		stepID, err := runtimeids.ParseStepID(registryTestStepID)
		if err != nil {
			panic(err)
		}
		activity = &runtimepb.Activity{
			State:    runtimepb.ActivityState_RUNTIME_ACTIVITY_RUNNING,
			Reviewer: runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE,
			ActiveStep: &runtimepb.ActiveStep{
				StepId:     stepID.String(),
				ActiveKind: runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_USER_TURN,
			},
			QueueAccepting: true,
		}
	}
	update, err := registry.RuntimeReadModelFeedSnapshot(context.Background(), sessionID)
	if err != nil {
		panic(fmt.Sprintf("build Runtime Read Model test update for Session %q: %v", sessionID, err))
	}
	update.Activity = activity
	registry.PublishRuntimeReadModelUpdate(sessionID, update)
}

func TestActiveRuntimeActivitySnapshotsExcludeRegisteredIdlePopulation(t *testing.T) {
	registry := NewRuntimeRegistry(nil)
	for range 500 {
		engine := newRegistryTestRuntime(t, nil)
		registerReady(t, registry, engine.SessionID(), engine)
	}
	runningEngine, runningDone := startRegistryBlockingRuntime(t, registry)
	questionEngine, questionDone := startRegistryBlockingRuntime(t, registry)
	projectPendingPromptForTest(registry, questionEngine.SessionID(), askquestion.AskQuestionRequest{
		ToolCallID: "question-active-snapshot",
		StepID:     registryTestStepID,
		Question:   "Continue?",
	})

	snapshots, err := registry.ActiveRuntimeActivitySnapshots(context.Background())
	if err != nil {
		t.Fatalf("ActiveRuntimeActivitySnapshots: %v", err)
	}
	wantIDs := []string{runningEngine.SessionID(), questionEngine.SessionID()}
	slices.Sort(wantIDs)
	if len(snapshots) != len(wantIDs) {
		t.Fatalf("snapshots = %+v, want only %v", snapshots, wantIDs)
	}
	for index, snapshot := range snapshots {
		if snapshot.SessionID != wantIDs[index] {
			t.Fatalf("snapshots = %+v, want sorted IDs %v", snapshots, wantIDs)
		}
		if !protoapi.RuntimeActivityActiveForControl(snapshot.Activity) {
			t.Fatalf("snapshot %q is not active: %+v", snapshot.SessionID, snapshot.Activity)
		}
	}

	closeRegistryBlockingRuntime(t, runningEngine, runningDone)
	closeRegistryBlockingRuntime(t, questionEngine, questionDone)
}

func TestRuntimeReadModelPublicationRejectsProvablyOlderUpdate(t *testing.T) {
	registry := NewRuntimeRegistry(nil)
	engine := newRegistryTestRuntime(t, nil)
	registerReady(t, registry, engine.SessionID(), engine)

	newer := registryTestReadModelUpdate(t, 2, runtimepb.ActivityState_RUNTIME_ACTIVITY_RUNNING)
	registry.PublishRuntimeReadModelUpdate(engine.SessionID(), newer)
	subscription, err := registry.SubscribeSessionTranscript(context.Background(), &transcriptpb.SubscribeRequest{
		SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: engine.SessionID()}},
	})
	if err != nil {
		t.Fatalf("SubscribeSessionTranscript: %v", err)
	}
	if _, err := subscription.Next(context.Background()); err != nil {
		t.Fatalf("read hydration: %v", err)
	}

	older := registryTestReadModelUpdate(t, 1, runtimepb.ActivityState_RUNTIME_ACTIVITY_REGISTERED_IDLE)
	registry.PublishRuntimeReadModelUpdate(engine.SessionID(), older)

	view, ok := registry.RuntimeMainViewSnapshot(engine.SessionID())
	if !ok || !protoapi.ReadModelVersionsEqual(view.Version, newer.Version) || view.Activity.State != runtimepb.ActivityState_RUNTIME_ACTIVITY_RUNNING {
		t.Fatalf("Runtime Main View = %+v, %t; want newer running publication", view, ok)
	}
	snapshots, err := registry.ActiveRuntimeActivitySnapshots(context.Background())
	if err != nil {
		t.Fatalf("ActiveRuntimeActivitySnapshots: %v", err)
	}
	if len(snapshots) != 1 || snapshots[0].SessionID != engine.SessionID() {
		t.Fatalf("active snapshots = %+v, want only %q", snapshots, engine.SessionID())
	}
	if err := subscription.Close(); err != nil {
		t.Fatal(err)
	}
	if message, err := subscription.Next(t.Context()); !errors.Is(err, io.EOF) {
		t.Fatalf("stale update message = %+v, error = %v; want no publication", message, err)
	}
}

func TestRuntimeActivitySnapshotsDoNotShareActiveStep(t *testing.T) {
	registry := NewRuntimeRegistry(nil)
	engine := newRegistryTestRuntime(t, nil)
	registerReady(t, registry, engine.SessionID(), engine)
	update := registryTestReadModelUpdate(t, 2, runtimepb.ActivityState_RUNTIME_ACTIVITY_RUNNING)
	registry.PublishRuntimeReadModelUpdate(engine.SessionID(), update)

	view, ok := registry.RuntimeMainViewSnapshot(engine.SessionID())
	if !ok || view.Activity.ActiveStep == nil ||
		view.Activity.ActiveStep.StepId != registryTestStepID {
		t.Fatalf("Runtime Main View = %+v, %t; want active step", view, ok)
	}
	view.Activity.ActiveStep.ActiveKind = runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_BACKGROUND
	again, ok := registry.RuntimeMainViewSnapshot(engine.SessionID())
	if !ok || again.Activity.ActiveStep == nil ||
		again.Activity.ActiveStep.ActiveKind != runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_USER_TURN {
		t.Fatalf("Runtime Main View after caller mutation = %+v, %t", again, ok)
	}

	snapshots, err := registry.ActiveRuntimeActivitySnapshots(context.Background())
	if err != nil {
		t.Fatalf("ActiveRuntimeActivitySnapshots: %v", err)
	}
	if len(snapshots) != 1 || snapshots[0].Activity.ActiveStep == nil ||
		snapshots[0].Activity.ActiveStep.StepId != registryTestStepID {
		t.Fatalf("active snapshots = %+v, want one active step", snapshots)
	}
	snapshots[0].Activity.ActiveStep.ActiveKind = runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_BACKGROUND
	againSnapshots, err := registry.ActiveRuntimeActivitySnapshots(context.Background())
	if err != nil {
		t.Fatalf("ActiveRuntimeActivitySnapshots after mutation: %v", err)
	}
	if len(againSnapshots) != 1 || againSnapshots[0].Activity.ActiveStep == nil ||
		againSnapshots[0].Activity.ActiveStep.ActiveKind != runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_USER_TURN {
		t.Fatalf("active snapshots after caller mutation = %+v", againSnapshots)
	}
}

func registryTestReadModelUpdate(
	t *testing.T,
	sequence uint64,
	state runtimepb.ActivityState,
) *runtimepb.ReadModelUpdate {
	t.Helper()
	version := protoapi.NewReadModelVersion("registry-publication-test", 1, sequence)
	activity := &runtimepb.Activity{
		State:          state,
		Reviewer:       runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE,
		QueueAccepting: true,
	}
	if state == runtimepb.ActivityState_RUNTIME_ACTIVITY_RUNNING {
		stepID, err := runtimeids.ParseStepID(registryTestStepID)
		if err != nil {
			t.Fatalf("ParseStepID: %v", err)
		}
		activity.ActiveStep = &runtimepb.ActiveStep{
			StepId:     stepID.String(),
			ActiveKind: runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_USER_TURN,
		}
	}
	return &runtimepb.ReadModelUpdate{Version: version, Activity: activity}
}

func startRegistryBlockingRuntime(t *testing.T, registry *RuntimeRegistry) (*runtime.Engine, <-chan error) {
	t.Helper()
	client := newRegistryBlockingClient()
	engine := newRegistryRuntime(
		t,
		client,
		askquestion.NewRegistry(),
		runtime.Config{Model: "gpt-6-sol", ThinkingLevel: "medium"},
		func(engine *runtime.Engine, evt runtime.Event) {
			if err := registry.PublishAuthorityRuntimeEvent(registryTestResourceRef(engine.SessionID()), evt); err != nil {
				t.Errorf("PublishAuthorityRuntimeEvent: %v", err)
			}
		},
	)
	registerReady(t, registry, engine.SessionID(), engine)
	done := make(chan error, 1)
	go func() {
		_, err := engine.SubmitUserMessage(context.Background(), "work")
		done <- err
	}()
	<-client.started
	if err := registry.publishCurrentRuntimeActivity(registry.authorityEntryBySession(engine.SessionID())); err != nil {
		t.Fatalf("publish active runtime: %v", err)
	}
	t.Cleanup(func() {
		select {
		case <-client.release:
		default:
			close(client.release)
		}
	})
	return engine, done
}

func closeRegistryBlockingRuntime(t *testing.T, engine *runtime.Engine, done <-chan error) {
	t.Helper()
	if _, err := engine.TryInterruptActiveRun(); err != nil {
		t.Fatalf("TryInterruptActiveRun: %v", err)
	}
	err := <-done
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("SubmitUserMessage: %v", err)
	}
}
