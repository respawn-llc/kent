package runtimecontrol

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"core/internal/testharness/requestfixture"
	testharness "core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/attentionnotify"
	"core/server/leases"
	"core/server/llm"
	"core/server/registry"
	"core/server/runtimeview"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	servicecontract "core/shared/apicontract"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	resourcepb "core/shared/protoapi/gen/kent/api/resource"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/textutil"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func mustRuntimeControlStepID(t *testing.T) runtimeids.StepID {
	t.Helper()
	id, err := runtimeids.ParseStepID("22222222-2222-4222-8222-222222222222")
	if err != nil {
		t.Fatalf("ParseStepID: %v", err)
	}
	return id
}

type liveWatchPromptSourceStub struct {
	items  []runtimeview.PendingPromptSnapshot
	listed chan struct{}
}

func (s liveWatchPromptSourceStub) ListPendingPrompts(string) []runtimeview.PendingPromptSnapshot {
	if s.listed != nil {
		select {
		case s.listed <- struct{}{}:
		default:
		}
	}
	return append([]runtimeview.PendingPromptSnapshot(nil), s.items...)
}

type failingLiveWatchAttention struct{ err error }

func (f failingLiveWatchAttention) SubscribeAttentionNotifications(context.Context, *emptypb.Empty) (servicecontract.AttentionNotificationSubscription, error) {
	return nil, f.err
}

type liveWatchMutablePromptSource struct {
	mu     sync.RWMutex
	items  []runtimeview.PendingPromptSnapshot
	listed chan struct{}
}

func (s *liveWatchMutablePromptSource) ListPendingPrompts(string) []runtimeview.PendingPromptSnapshot {
	s.mu.RLock()
	items := append([]runtimeview.PendingPromptSnapshot(nil), s.items...)
	s.mu.RUnlock()
	if s.listed != nil {
		select {
		case s.listed <- struct{}{}:
		default:
		}
	}
	return items
}

func (s *liveWatchMutablePromptSource) set(items ...runtimeview.PendingPromptSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = append([]runtimeview.PendingPromptSnapshot(nil), items...)
}

func liveWatchQuestionSnapshot(toolCallID, stepID, question string, createdAt time.Time) runtimeview.PendingPromptSnapshot {
	return runtimeview.PendingPromptSnapshot{
		Request: tools.AskQuestionRequest{
			ToolCallID: runtimeids.ToolCallID(toolCallID), StepID: stepID, Question: question,
		},
		CreatedAt: createdAt,
	}
}

func liveWatchAccessApprovalSnapshot(toolCallID, stepID, question string, createdAt time.Time) runtimeview.PendingPromptSnapshot {
	return runtimeview.PendingPromptSnapshot{
		Request: tools.AskQuestionRequest{
			ToolCallID: runtimeids.ToolCallID(toolCallID), StepID: stepID, Question: question, Approval: true,
			ApprovalOptions: []tools.AskQuestionApprovalOption{
				{Decision: tools.AskQuestionApprovalDecisionDeny},
				{Decision: tools.AskQuestionApprovalDecisionAllowOnce},
			},
			AccessTargets: []tools.FileAccessTarget{{RequestedPath: "/outside", ResolvedPath: "/outside"}},
		},
		CreatedAt: createdAt,
	}
}

type liveWatchObservedAttention struct {
	servicecontract.AttentionNotificationService
	subscribed chan struct{}
	receiving  chan struct{}
	once       sync.Once
}

func (s *liveWatchObservedAttention) SubscribeAttentionNotifications(ctx context.Context, req *emptypb.Empty) (servicecontract.AttentionNotificationSubscription, error) {
	sub, err := s.AttentionNotificationService.SubscribeAttentionNotifications(ctx, req)
	if s.subscribed != nil {
		s.once.Do(func() { close(s.subscribed) })
	}
	if err == nil && s.receiving != nil {
		sub = &liveWatchObservedSubscription{AttentionNotificationSubscription: sub, receiving: s.receiving}
	}
	return sub, err
}

type liveWatchObservedSubscription struct {
	servicecontract.AttentionNotificationSubscription
	receiving chan struct{}
	once      sync.Once
}

func (s *liveWatchObservedSubscription) Next(ctx context.Context) (*taskpb.AttentionNotificationEvent, error) {
	s.once.Do(func() { close(s.receiving) })
	return s.AttentionNotificationSubscription.Next(ctx)
}

type liveWatchBlockingClient struct {
	started chan struct{}
	once    sync.Once
}

func newLiveWatchBlockingClient() *liveWatchBlockingClient {
	return &liveWatchBlockingClient{started: make(chan struct{})}
}

func (c *liveWatchBlockingClient) Generate(ctx context.Context, _ llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	c.once.Do(func() { close(c.started) })
	<-ctx.Done()
	return llm.Response{}, context.Cause(ctx)
}

func (c *liveWatchBlockingClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true}, nil
}

type liveWatchReleasableFinalClient struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newLiveWatchReleasableFinalClient() *liveWatchReleasableFinalClient {
	return &liveWatchReleasableFinalClient{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (c *liveWatchReleasableFinalClient) Generate(ctx context.Context, _ llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	c.once.Do(func() { close(c.started) })
	select {
	case <-c.release:
		return llm.Response{
			Assistant: llm.Message{
				Role:    llm.RoleAssistant,
				Content: textutil.Value("done"),
				Phase:   textutil.Value(llm.MessagePhaseFinal),
			},
			Usage: llm.Usage{WindowTokens: 200000},
		}, nil
	case <-ctx.Done():
		return llm.Response{}, context.Cause(ctx)
	}
}

func (c *liveWatchReleasableFinalClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true}, nil
}

func TestLiveWatchReturnsInitialPendingQuestionWhenNoRunIsActive(t *testing.T) {
	store, _, service := newRuntimeControlTestService(t, nil, nil, runtime.Config{})
	sessionID := store.Meta().SessionID
	attention := registry.NewRuntimeRegistry(service.metadata).WithAttentionNotifications(attentionnotify.NewBroker(), testharness.SessionNavigationBinding)
	service.WithLiveWatchPromptSources(
		liveWatchPromptSourceStub{items: []runtimeview.PendingPromptSnapshot{{
			Request:   tools.AskQuestionRequest{ToolCallID: "ask-1", StepID: mustRuntimeControlStepID(t).String(), Question: "Continue?"},
			CreatedAt: time.Now().UTC(),
		}}},
		attention,
	)

	response, err := service.LiveWatch(context.Background(), &promptpb.LiveWatchRequest{SessionId: requestfixture.Selector(t, sessionID)})
	if err != nil {
		t.Fatalf("LiveWatch: %v", err)
	}
	if response.Outcome.GetQuestion() == nil ||
		response.Outcome.GetQuestion().GetAsk() == nil ||
		response.Outcome.GetQuestion().GetAsk().ToolCallId != "ask-1" {
		t.Fatalf("LiveWatch response = %+v", response)
	}
}

func TestLiveWatchDistinguishesIdleExcludedPromptsFromNoPrompts(t *testing.T) {
	stepID := mustRuntimeControlStepID(t).String()
	now := time.Unix(100, 0).UTC()
	for _, test := range []struct {
		name     string
		prompts  []runtimeview.PendingPromptSnapshot
		excluded []promptpb.ObservationPromptKind
		wantErr  error
	}{
		{
			name:    "empty projection",
			wantErr: serverapi.ErrRuntimeNoActiveRun,
		},
		{
			name: "only excluded prompts",
			prompts: []runtimeview.PendingPromptSnapshot{
				liveWatchQuestionSnapshot("ask-1", stepID, "Continue?", now),
				liveWatchAccessApprovalSnapshot("approval-1", stepID, "Allow access?", now.Add(time.Second)),
			},
			excluded: []promptpb.ObservationPromptKind{
				promptpb.ObservationPromptKind_OBSERVATION_PROMPT_KIND_QUESTION,
				promptpb.ObservationPromptKind_OBSERVATION_PROMPT_KIND_APPROVAL,
			},
			wantErr: serverapi.ErrRuntimeWatchPromptsExcluded,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, _, service := newRuntimeControlTestService(t, nil, nil, runtime.Config{})
			attention := registry.NewRuntimeRegistry(service.metadata).WithAttentionNotifications(
				attentionnotify.NewBroker(), testharness.SessionNavigationBinding,
			)
			service.WithLiveWatchPromptSources(liveWatchPromptSourceStub{items: test.prompts}, attention)

			_, err := service.LiveWatch(t.Context(), &promptpb.LiveWatchRequest{
				SessionId:           requestfixture.Selector(t, store.Meta().SessionID),
				ExcludedPromptKinds: append([]promptpb.ObservationPromptKind(nil), test.excluded...),
			})
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("LiveWatch error = %v, want %v", err, test.wantErr)
			}
			if test.wantErr == serverapi.ErrRuntimeWatchPromptsExcluded &&
				errors.Is(err, serverapi.ErrRuntimeNoActiveRun) {
				t.Fatalf("LiveWatch error = %v, must distinguish excluded prompts from an empty projection", err)
			}
			var target *serverapi.SessionTargetError
			if !errors.As(err, &target) || target.SessionID() == nil ||
				target.SessionID().String() != store.Meta().SessionID {
				t.Fatalf("LiveWatch error target = %v, want the watched Session", target)
			}
		})
	}
}

func TestLiveWatchFiltersMixedInitialPendingPrompts(t *testing.T) {
	stepID := mustRuntimeControlStepID(t).String()
	firstCreatedAt := time.Unix(100, 0).UTC()
	question := liveWatchQuestionSnapshot("ask-1", stepID, "Continue?", firstCreatedAt)
	approval := liveWatchAccessApprovalSnapshot("approval-1", stepID, "Allow access?", firstCreatedAt.Add(time.Second))
	for _, test := range []struct {
		name         string
		prompts      []runtimeview.PendingPromptSnapshot
		excluded     promptpb.ObservationPromptKind
		wantQuestion bool
	}{
		{
			name:         "exclude earliest Question and return Approval",
			prompts:      []runtimeview.PendingPromptSnapshot{question, approval},
			excluded:     promptpb.ObservationPromptKind_OBSERVATION_PROMPT_KIND_QUESTION,
			wantQuestion: false,
		},
		{
			name: "exclude earliest Approval and return Question",
			prompts: []runtimeview.PendingPromptSnapshot{
				liveWatchAccessApprovalSnapshot("approval-1", stepID, "Allow access?", firstCreatedAt),
				liveWatchQuestionSnapshot("ask-1", stepID, "Continue?", firstCreatedAt.Add(time.Second)),
			},
			excluded:     promptpb.ObservationPromptKind_OBSERVATION_PROMPT_KIND_APPROVAL,
			wantQuestion: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, _, service := newRuntimeControlTestService(t, nil, nil, runtime.Config{})
			attention := registry.NewRuntimeRegistry(service.metadata).WithAttentionNotifications(
				attentionnotify.NewBroker(), testharness.SessionNavigationBinding,
			)
			service.WithLiveWatchPromptSources(liveWatchPromptSourceStub{items: test.prompts}, attention)

			response, err := service.LiveWatch(t.Context(), &promptpb.LiveWatchRequest{
				SessionId: requestfixture.Selector(t, store.Meta().SessionID),
				ExcludedPromptKinds: []promptpb.ObservationPromptKind{
					test.excluded,
				},
			})
			if err != nil {
				t.Fatalf("LiveWatch: %v", err)
			}
			question := response.Outcome.GetQuestion()
			if question == nil {
				t.Fatalf("LiveWatch outcome = %+v, want an eligible prompt", response.Outcome)
			}
			gotQuestion := question.GetAsk() != nil
			if gotQuestion != test.wantQuestion {
				t.Fatalf("LiveWatch prompt = %+v, want Question=%v", question, test.wantQuestion)
			}
		})
	}
}

func TestLiveWatchSurfacesAttentionStreamFailureWhileRunIsBlocked(t *testing.T) {
	client := newLiveWatchBlockingClient()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{})
	broker := attentionnotify.NewBroker()
	attention := registry.NewRuntimeRegistry(service.metadata).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	observed := &liveWatchObservedAttention{
		AttentionNotificationService: attention,
		subscribed:                   make(chan struct{}),
	}
	service.WithLiveWatchPromptSources(liveWatchPromptSourceStub{}, observed)

	runDone := make(chan error, 1)
	go func() {
		_, err := service.SubmitUserTurn(context.Background(), runtimeControlUserTurnRequest(store, "watch-stream-loss", "hello"))
		runDone <- err
	}()
	<-client.started

	watchDone := make(chan error, 1)
	go func() {
		_, err := service.LiveWatch(context.Background(), &promptpb.LiveWatchRequest{SessionId: requestfixture.Selector(t, store.Meta().SessionID)})
		watchDone <- err
	}()
	<-observed.subscribed

	streamErr := errors.New("attention stream failed while blocked")
	broker.Close(streamErr)
	if err := <-watchDone; !errors.Is(err, streamErr) {
		t.Fatalf("LiveWatch error = %v, want stream failure", err)
	}
	if err := engine.Interrupt(); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	select {
	case <-runDone:
	}
}

func TestLiveWatchPromptWakeWinsWhileRunIsBlocked(t *testing.T) {
	for _, targetKind := range []string{"session_prompt", "workflow_task"} {
		t.Run(targetKind, func(t *testing.T) {
			client := newLiveWatchBlockingClient()
			fixture := startLiveWatchFixture(t, client, client.started, nil, nil)
			now := time.Now().UTC()
			fixture.prompts.set(liveWatchQuestionSnapshot(
				"ask-1", mustRuntimeControlStepID(t).String(), "Continue?", now,
			))
			target := liveWatchSessionPromptTarget(fixture.sessionID)
			if targetKind == "workflow_task" {
				target.Target = &taskpb.AttentionNotificationTarget_WorkflowTask{WorkflowTask: &taskpb.WorkflowTaskAttentionTarget{
					WorkflowId: runtimeids.NewWorkflowID().String(),
					TaskId:     "task-1",
					SessionId:  new(fixture.sessionID.String()),
					Focus: &taskpb.AttentionNotificationTaskFocus{Focus: &taskpb.AttentionNotificationTaskFocus_Question{
						Question: &taskpb.QuestionFocus{AskIds: []string{"ask-1"}},
					}},
				}}
			}
			publishLiveWatchPromptNotification(t, fixture.broker, target, taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION, "ask-1", now)
			observed := fixture.observe(t)
			if observed.err != nil || observed.response.GetOutcome().GetQuestion().GetAsk().GetToolCallId() != "ask-1" {
				t.Fatalf("LiveWatch result = %+v, want pending Question", observed)
			}
		})
	}
}

func TestLiveWatchIgnoresPromptNotificationsForOtherSessions(t *testing.T) {
	client := newLiveWatchBlockingClient()
	fixture := startLiveWatchFixture(t, client, client.started, nil, nil)
	now := time.Now().UTC()
	fixture.prompts.set(liveWatchQuestionSnapshot(
		"ask-1", mustRuntimeControlStepID(t).String(), "Continue?", now,
	))
	otherSession := runtimeids.NewSessionID().String()
	notification := &taskpb.AttentionNotificationID{Kind: taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION, Value: &taskpb.AttentionNotificationID_Uuid{Uuid: "other-ask"}}
	if err := fixture.broker.PublishResolved(&otherSession, notification, now); err != nil {
		t.Fatalf("PublishResolved: %v", err)
	}
	streamErr := errors.New("attention stream interrupted")
	fixture.broker.Close(streamErr)
	observed := fixture.observe(t)
	if !errors.Is(observed.err, streamErr) {
		t.Fatalf("LiveWatch result = %+v, want stream interruption without a prompt wake", observed)
	}
}

func TestLiveWatchFindsPendingPromptAfterResolutionInTheSelectedSession(t *testing.T) {
	client := newLiveWatchBlockingClient()
	fixture := startLiveWatchFixture(t, client, client.started, nil, nil)
	now := time.Now().UTC()
	fixture.prompts.set(liveWatchQuestionSnapshot(
		"remaining-ask", mustRuntimeControlStepID(t).String(), "Continue?", now,
	))
	sessionID := fixture.sessionID.String()
	notification := &taskpb.AttentionNotificationID{Kind: taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION, Value: &taskpb.AttentionNotificationID_Uuid{Uuid: "resolved-ask"}}
	if err := fixture.broker.PublishResolved(&sessionID, notification, now); err != nil {
		t.Fatalf("PublishResolved: %v", err)
	}
	observed := fixture.observe(t)
	if observed.err != nil || observed.response.GetOutcome().GetQuestion().GetAsk().GetToolCallId() != "remaining-ask" {
		t.Fatalf("LiveWatch result = %+v, want the remaining pending Question", observed)
	}
}

func TestLiveWatchWaitsPastExcludedNotificationForEligiblePrompt(t *testing.T) {
	client := newLiveWatchBlockingClient()
	excludedKinds := []promptpb.ObservationPromptKind{
		promptpb.ObservationPromptKind_OBSERVATION_PROMPT_KIND_QUESTION,
	}
	fixture := startLiveWatchFixture(t, client, client.started, nil, excludedKinds)
	stepID := mustRuntimeControlStepID(t).String()
	now := time.Unix(100, 0).UTC()
	ask := liveWatchQuestionSnapshot("ask-1", stepID, "Continue?", now)
	approval := liveWatchAccessApprovalSnapshot("approval-1", stepID, "Allow access?", now.Add(time.Second))
	fixture.prompts.set(ask)
	fixture.publishPrompt(t, taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION, "ask-1", now)
	fixture.waitForProjection(t)

	fixture.prompts.set(ask, approval)
	fixture.publishPrompt(t, taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_APPROVAL, "approval-1", now.Add(time.Second))
	observed := fixture.observe(t)
	question := observed.response.GetOutcome().GetQuestion()
	if observed.err != nil || question == nil || question.GetApproval() == nil ||
		question.GetApproval().ToolCallId != "approval-1" {
		t.Fatalf("LiveWatch result = %+v, want newly pending eligible Approval", observed)
	}
}

func publishLiveWatchPromptNotification(
	t *testing.T,
	broker *attentionnotify.Broker,
	target *taskpb.AttentionNotificationTarget,
	kind taskpb.AttentionNotificationKind,
	promptID string,
	occurredAt time.Time,
) {
	t.Helper()
	notification := &taskpb.AttentionNotification{
		Id:         &taskpb.AttentionNotificationID{Kind: kind, Value: &taskpb.AttentionNotificationID_Uuid{Uuid: promptID}},
		OccurredAt: timestamppb.New(occurredAt),
		Revision:   1,
		Target:     target,
	}
	switch kind {
	case taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION:
		notification.State = &taskpb.AttentionNotification_Question{Question: &attentionpb.QuestionState{Preview: "pending", DisplayCount: 1}}
	case taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_APPROVAL:
		notification.State = &taskpb.AttentionNotification_Approval{Approval: &attentionpb.ApprovalState{}}
	default:
		t.Fatalf("unsupported prompt notification kind %q", kind)
	}
	if err := broker.PublishPending(notification); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}
}

func liveWatchSessionPromptTarget(id runtimeids.SessionID) *taskpb.AttentionNotificationTarget {
	return &taskpb.AttentionNotificationTarget{
		Target: &taskpb.AttentionNotificationTarget_SessionPrompt{SessionPrompt: &taskpb.SessionPromptAttentionTarget{
			ProjectId: "project-1", SessionId: id.String(),
		}},
	}
}

type liveWatchFixtureResult struct {
	response *promptpb.LiveWatchSuccess
	err      error
}

type liveWatchFixture struct {
	sessionID runtimeids.SessionID
	service   *Service
	persisted *sessiontest.Persistence
	ctx       context.Context
	prompts   *liveWatchMutablePromptSource
	broker    *attentionnotify.Broker
	watchDone chan liveWatchFixtureResult
	runDone   chan error
	interrupt func() error
	completed bool
}

func startLiveWatchFixture(
	t *testing.T,
	model llm.Client,
	started <-chan struct{},
	initialPrompts []runtimeview.PendingPromptSnapshot,
	excluded []promptpb.ObservationPromptKind,
) *liveWatchFixture {
	t.Helper()
	fixture := startLiveObservationRun(t, model, started, initialPrompts)
	ctx := fixture.ctx
	sessionSelector := requestfixture.Selector(t, fixture.sessionID.String())
	go func() {
		response, err := fixture.service.LiveWatch(ctx, &promptpb.LiveWatchRequest{
			SessionId:           sessionSelector,
			ExcludedPromptKinds: append([]promptpb.ObservationPromptKind(nil), excluded...),
		})
		fixture.watchDone <- liveWatchFixtureResult{response: response, err: err}
	}()
	fixture.waitForProjection(t)
	return fixture
}

func startLiveObservationRun(t *testing.T, model llm.Client, started <-chan struct{}, initialPrompts []runtimeview.PendingPromptSnapshot) *liveWatchFixture {
	t.Helper()
	persisted := newRuntimeControlTestPersistence()
	store, engine, service := newRuntimeControlTestServiceWithPersistence(t, persisted, model, nil, runtime.Config{}, nil, nil)
	runDone := make(chan error, 1)
	go func() {
		_, err := service.SubmitUserTurn(
			context.Background(),
			runtimeControlUserTurnRequest(store, "watch-fixture", "hello"),
		)
		runDone <- err
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	fixture := &liveWatchFixture{
		sessionID: mustRuntimeControlSessionID(t, store.Meta().SessionID),
		service:   service,
		persisted: persisted,
		ctx:       ctx,
		prompts: &liveWatchMutablePromptSource{
			items:  append([]runtimeview.PendingPromptSnapshot(nil), initialPrompts...),
			listed: make(chan struct{}, 5),
		},
		broker:    attentionnotify.NewBroker(),
		watchDone: make(chan liveWatchFixtureResult, 1),
		runDone:   runDone,
		interrupt: engine.Interrupt,
	}
	t.Cleanup(func() {
		cancel()
		if fixture.completed {
			return
		}
		select {
		case <-fixture.runDone:
			fixture.completed = true
			return
		default:
		}
		if err := fixture.interrupt(); err != nil {
			t.Errorf("Interrupt Run: %v", err)
		}
		select {
		case <-fixture.runDone:
			fixture.completed = true
		case <-time.After(3 * time.Second):
			t.Error("Run did not stop")
		}
	})
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatalf("Run did not reach the model: %v", ctx.Err())
	}

	attention := registry.NewRuntimeRegistry(service.metadata).WithAttentionNotifications(
		fixture.broker, testharness.SessionNavigationBinding,
	)
	service.WithLiveWatchPromptSources(fixture.prompts, attention)
	return fixture
}

func TestLiveWaitRejectsCycleThroughEarlierResourceWait(t *testing.T) {
	fixture, caller := startLiveRunWithResourceWait(t)
	_, err := fixture.service.LiveWait(fixture.ctx, &runtimepb.LiveWaitRequest{
		SessionId: requestfixture.Selector(t, fixture.sessionID.String()), CallerSessionId: new(caller.String()),
	})
	assertPossibleObservationCycle(t, err, caller, fixture.sessionID)
	owner := fixture.service.authority.Leases()
	if pool := owner.Inspect("test-lab"); len(pool.Queue) != 1 || pool.Queue[0].Session.ID != fixture.sessionID {
		t.Fatalf("resource wait was not preserved: %+v", pool)
	}
}

func TestLiveWaitBlocksResourceCycleUntilObservationCanceled(t *testing.T) {
	fixture, caller := startLiveRunWithResourceWait(t)
	owner := fixture.service.authority.Leases()
	if !owner.Cancel(fixture.sessionID, "test-lab") {
		t.Fatal("cancel setup resource wait")
	}
	ctx, cancel := context.WithCancel(fixture.ctx)
	defer cancel()
	done := make(chan error, 1)
	selector := requestfixture.Selector(t, fixture.sessionID.String())
	go func() {
		_, err := fixture.service.LiveWait(ctx, &runtimepb.LiveWaitRequest{
			SessionId: selector, CallerSessionId: new(caller.String()), Force: true,
		})
		done <- err
	}()

	// The forced observation can register even if an earlier probe has queued.
	wait := time.Minute
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		claim := owner.Claim(runtimeids.SessionIdentity{ID: fixture.sessionID}, "test-lab", leases.Options{Wait: &wait})
		if claim.Pending == nil {
			if len(claim.Cycle) != 2 {
				t.Fatalf("resource wait did not report the observation cycle: %+v", claim)
			}
			break
		}
		if !owner.Cancel(fixture.sessionID, "test-lab") {
			t.Fatal("cancel resource wait probe")
		}
		select {
		case err := <-done:
			t.Fatalf("LiveWait returned before cancellation: %v", err)
		case <-fixture.ctx.Done():
			t.Fatalf("resource wait did not detect the observation: %v", fixture.ctx.Err())
		case <-ticker.C:
		}
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled LiveWait = %v", err)
		}
	case <-fixture.ctx.Done():
		t.Fatalf("LiveWait did not return after cancellation: %v", fixture.ctx.Err())
	}
	retry := owner.Claim(runtimeids.SessionIdentity{ID: fixture.sessionID}, "test-lab", leases.Options{Wait: &wait})
	if retry.Pending == nil {
		t.Fatalf("retried resource wait should queue behind the original holder: %+v", retry)
	}
}

func TestLiveWatchRejectsCycleThroughEarlierResourceWait(t *testing.T) {
	fixture, caller := startLiveRunWithResourceWait(t)
	_, err := fixture.service.LiveWatch(fixture.ctx, &promptpb.LiveWatchRequest{
		SessionId: requestfixture.Selector(t, fixture.sessionID.String()), CallerSessionId: new(caller.String()),
	})
	assertPossibleObservationCycle(t, err, caller, fixture.sessionID)
}

func TestLiveWatchReturnsPendingQuestionBeforeCycleAdmission(t *testing.T) {
	fixture, caller := startLiveRunWithResourceWait(t)
	fixture.prompts.set(liveWatchQuestionSnapshot("ask-1", mustRuntimeControlStepID(t).String(), "Continue?", time.Now()))
	result, err := fixture.service.LiveWatch(fixture.ctx, &promptpb.LiveWatchRequest{
		SessionId: requestfixture.Selector(t, fixture.sessionID.String()), CallerSessionId: new(caller.String()),
	})
	if err != nil || result.GetOutcome().GetQuestion().GetAsk().GetToolCallId() != "ask-1" {
		t.Fatalf("LiveWatch = %v, %v; want the pending Question", result, err)
	}
}

func TestLiveWatchBlocksResourceCycleUntilObservationCanceled(t *testing.T) {
	for _, test := range []struct {
		name  string
		force bool
	}{
		{name: "ordinary observation"},
		{name: "forced observation", force: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, caller := startLiveRunWithResourceWait(t)
			owner := fixture.service.authority.Leases()
			if !test.force {
				owner.Cancel(fixture.sessionID, "test-lab")
			}
			receiving := make(chan struct{})
			fixture.service.WithLiveWatchPromptSources(fixture.prompts, &liveWatchObservedAttention{
				AttentionNotificationService: fixture.service.attention,
				receiving:                    receiving,
			})
			ctx, cancel := context.WithCancel(fixture.ctx)
			t.Cleanup(cancel)
			selector := requestfixture.Selector(t, fixture.sessionID.String())
			go func() {
				response, err := fixture.service.LiveWatch(ctx, &promptpb.LiveWatchRequest{
					SessionId: selector, CallerSessionId: new(caller.String()), Force: test.force,
				})
				fixture.watchDone <- liveWatchFixtureResult{response: response, err: err}
			}()
			select {
			case <-receiving:
			case result := <-fixture.watchDone:
				t.Fatalf("LiveWatch returned before blocking: %+v", result)
			case <-fixture.ctx.Done():
				t.Fatalf("LiveWatch did not start receiving: %v", fixture.ctx.Err())
			}
			if test.force && !owner.Cancel(fixture.sessionID, "test-lab") {
				t.Fatal("forced Watch displaced the earlier resource wait")
			}

			wait := time.Minute
			claim := owner.Claim(runtimeids.SessionIdentity{ID: fixture.sessionID}, "test-lab", leases.Options{Wait: &wait})
			if claim.Pending != nil || len(claim.Cycle) != 2 {
				t.Fatalf("new resource wait should close the cycle: %+v", claim)
			}
			cancel()
			if observed := fixture.observe(t); !errors.Is(observed.err, context.Canceled) {
				t.Fatalf("canceled LiveWatch = %+v", observed)
			}
			retry := owner.Claim(runtimeids.SessionIdentity{ID: fixture.sessionID}, "test-lab", leases.Options{Wait: &wait})
			if retry.Pending == nil {
				t.Fatalf("retried resource wait should queue behind the original holder: %+v", retry)
			}
		})
	}
}

func assertPossibleObservationCycle(t *testing.T, err error, caller, target runtimeids.SessionID) {
	t.Helper()
	var failure *serverapi.ResourceError
	if !errors.As(err, &failure) || failure.Details.GetKind() != resourcepb.FailureKind_FAILURE_KIND_POSSIBLE_DEADLOCK {
		t.Fatalf("observation error = %v, want possible deadlock", err)
	}
	edges := failure.Details.GetCycle().GetEdges()
	if len(edges) != 2 || edges[0].GetFrom().GetSessionId() != caller.String() ||
		edges[0].GetTo().GetSessionId() != target.String() || edges[0].Resource != nil ||
		edges[1].GetFrom().GetSessionId() != target.String() || edges[1].GetTo().GetSessionId() != caller.String() ||
		edges[1].GetResource() != "test-lab" {
		t.Fatalf("observation cycle = %v, want the observation and resource wait", edges)
	}
}

func startLiveRunWithResourceWait(t *testing.T) (*liveWatchFixture, runtimeids.SessionID) {
	t.Helper()
	client := newLiveWatchBlockingClient()
	fixture := startLiveObservationRun(t, client, client.started, nil)
	owner := fixture.service.authority.Leases()
	caller := fixture.persistedCaller(t)
	if claim := owner.Claim(runtimeids.SessionIdentity{ID: caller}, "test-lab", leases.Options{}); claim.Grant == nil {
		t.Fatalf("claim by caller: %+v", claim)
	}
	wait := time.Minute
	if claim := owner.Claim(runtimeids.SessionIdentity{ID: fixture.sessionID}, "test-lab", leases.Options{Wait: &wait}); claim.Pending == nil {
		t.Fatalf("wait by observed Session: %+v", claim)
	}
	t.Cleanup(func() { owner.Cancel(fixture.sessionID, "test-lab") })
	return fixture, caller
}

func (f *liveWatchFixture) persistedCaller(t *testing.T) runtimeids.SessionID {
	t.Helper()
	store := newRuntimeControlTestStore(t, f.persisted)
	return mustRuntimeControlSessionID(t, store.Meta().SessionID)
}

func (f *liveWatchFixture) waitForProjection(t *testing.T) {
	t.Helper()
	select {
	case <-f.prompts.listed:
	case <-f.ctx.Done():
		t.Fatalf("pending-prompt projection did not complete: %v", f.ctx.Err())
	}
}

func (f *liveWatchFixture) publishPrompt(
	t *testing.T,
	kind taskpb.AttentionNotificationKind,
	promptID string,
	occurredAt time.Time,
) {
	t.Helper()
	publishLiveWatchPromptNotification(t, f.broker, liveWatchSessionPromptTarget(f.sessionID), kind, promptID, occurredAt)
}

func (f *liveWatchFixture) observe(t *testing.T) liveWatchFixtureResult {
	t.Helper()
	select {
	case result := <-f.watchDone:
		return result
	case <-f.ctx.Done():
		t.Fatalf("LiveWatch did not return: %v", f.ctx.Err())
		return liveWatchFixtureResult{}
	}
}

func (f *liveWatchFixture) waitForRun(t *testing.T) error {
	t.Helper()
	select {
	case err := <-f.runDone:
		f.completed = true
		return err
	case <-f.ctx.Done():
		t.Fatalf("Run did not finish: %v", f.ctx.Err())
		return nil
	}
}

func TestLiveWatchReturnsTerminalResultAfterBothPromptKindsExcluded(t *testing.T) {
	client := newLiveWatchReleasableFinalClient()
	now := time.Unix(100, 0).UTC()
	stepID := mustRuntimeControlStepID(t).String()
	fixture := startLiveWatchFixture(
		t,
		client,
		client.started,
		[]runtimeview.PendingPromptSnapshot{
			liveWatchQuestionSnapshot("ask-1", stepID, "Continue?", now),
			liveWatchAccessApprovalSnapshot("approval-1", stepID, "Allow access?", now.Add(time.Second)),
		},
		[]promptpb.ObservationPromptKind{
			promptpb.ObservationPromptKind_OBSERVATION_PROMPT_KIND_QUESTION,
			promptpb.ObservationPromptKind_OBSERVATION_PROMPT_KIND_APPROVAL,
		},
	)
	close(client.release)
	observed := fixture.observe(t)
	final := observed.response.GetOutcome().GetFinalAnswer()
	if observed.err != nil || final == nil || final.GetResult() != "done" {
		t.Fatalf("LiveWatch result = %+v, want terminal final answer", observed)
	}
	if err := fixture.waitForRun(t); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func mustRuntimeControlSessionID(t *testing.T, raw string) runtimeids.SessionID {
	t.Helper()
	id, err := runtimeids.ParseSessionID(raw)
	if err != nil {
		t.Fatalf("ParseSessionID: %v", err)
	}
	return id
}

func TestLiveWatchCancellationWhileRunIsBlocked(t *testing.T) {
	client := newLiveWatchBlockingClient()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{})
	runDone := make(chan error, 1)
	go func() {
		_, err := service.SubmitUserTurn(context.Background(), runtimeControlUserTurnRequest(store, "watch-cancel", "hello"))
		runDone <- err
	}()
	<-client.started

	broker := attentionnotify.NewBroker()
	attention := registry.NewRuntimeRegistry(service.metadata).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	observed := &liveWatchObservedAttention{
		AttentionNotificationService: attention,
		subscribed:                   make(chan struct{}),
	}
	service.WithLiveWatchPromptSources(liveWatchPromptSourceStub{}, observed)
	ctx, cancel := context.WithCancel(context.Background())
	watchDone := make(chan error, 1)
	go func() {
		_, err := service.LiveWatch(ctx, &promptpb.LiveWatchRequest{SessionId: requestfixture.Selector(t, store.Meta().SessionID)})
		watchDone <- err
	}()
	<-observed.subscribed
	cancel()
	if err := <-watchDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("LiveWatch error = %v, want context cancellation", err)
	}
	if err := engine.Interrupt(); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	select {
	case <-runDone:
	}
}

func TestLiveWatchTerminalCompletionWinsWhileRunIsBlocked(t *testing.T) {
	client := newLiveWatchReleasableFinalClient()
	fixture := startLiveWatchFixture(t, client, client.started, nil, nil)
	close(client.release)
	observed := fixture.observe(t)
	if observed.err != nil || observed.response.GetOutcome().GetFinalAnswer() == nil {
		t.Fatalf("LiveWatch result = %+v, want final answer", observed)
	}
	if err := fixture.waitForRun(t); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestLiveWatchReturnsInterruptedOutcomeWhenRunStops(t *testing.T) {
	client := newLiveWatchBlockingClient()
	store, _, service := newRuntimeControlTestService(t, client, nil, runtime.Config{})
	promptProjectionStarted := make(chan struct{}, 1)
	runDone := make(chan error, 1)
	go func() {
		_, err := service.SubmitUserTurn(context.Background(), runtimeControlUserTurnRequest(store, "watch-interrupt", "hello"))
		runDone <- err
	}()
	<-client.started

	broker := attentionnotify.NewBroker()
	attention := registry.NewRuntimeRegistry(service.metadata).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	observed := &liveWatchObservedAttention{
		AttentionNotificationService: attention,
		subscribed:                   make(chan struct{}),
	}
	service.WithLiveWatchPromptSources(liveWatchPromptSourceStub{listed: promptProjectionStarted}, observed)
	watchDone := make(chan *promptpb.LiveWatchSuccess, 1)
	watchErr := make(chan error, 1)
	go func() {
		response, err := service.LiveWatch(context.Background(), &promptpb.LiveWatchRequest{SessionId: requestfixture.Selector(t, store.Meta().SessionID)})
		watchDone <- response
		watchErr <- err
	}()
	<-observed.subscribed
	select {
	case <-promptProjectionStarted:
	}

	stopResponse, err := service.LiveStop(context.Background(), &runtimepb.LiveStopRequest{
		SessionId: requestfixture.Selector(t, store.Meta().SessionID),
	})
	if err != nil {
		t.Fatalf("LiveStop: %v", err)
	}
	if stopResponse.Status != runtimepb.LiveStopStatus_RUNTIME_LIVE_STOP_STATUS_STOPPED {
		t.Fatalf("LiveStop status = %q, want %q", stopResponse.Status, runtimepb.LiveStopStatus_RUNTIME_LIVE_STOP_STATUS_STOPPED)
	}
	if err := <-watchErr; err != nil {
		t.Fatalf("LiveWatch: %v", err)
	}
	response := <-watchDone
	if response.Outcome.GetInterrupted() == nil ||
		response.Outcome.GetInterrupted().Reason != string(runtime.RunStatusInterrupted) ||
		response.Outcome.GetInterrupted().Diagnostic == nil {
		t.Fatalf("LiveWatch outcome = %+v, want interrupted failure", response.Outcome)
	}
	select {
	case <-runDone:
	}
}

func TestLiveWatchSurfacesCanceledAttentionStreamWhileRunIsBlocked(t *testing.T) {
	client := newLiveWatchBlockingClient()
	store, engine, service := newRuntimeControlTestService(t, client, nil, runtime.Config{})
	runDone := make(chan error, 1)
	go func() {
		_, err := service.SubmitUserTurn(context.Background(), runtimeControlUserTurnRequest(store, "watch-stream-canceled", "hello"))
		runDone <- err
	}()
	<-client.started

	broker := attentionnotify.NewBroker()
	attention := registry.NewRuntimeRegistry(service.metadata).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	observed := &liveWatchObservedAttention{
		AttentionNotificationService: attention,
		subscribed:                   make(chan struct{}),
	}
	service.WithLiveWatchPromptSources(liveWatchPromptSourceStub{}, observed)
	watchErr := make(chan error, 1)
	go func() {
		_, err := service.LiveWatch(context.Background(), &promptpb.LiveWatchRequest{SessionId: requestfixture.Selector(t, store.Meta().SessionID)})
		watchErr <- err
	}()
	<-observed.subscribed

	broker.Close(context.Canceled)
	if err := <-watchErr; !errors.Is(err, serverapi.ErrStreamFailed) || errors.Is(err, context.Canceled) {
		t.Fatalf("LiveWatch error = %v, want canceled attention stream", err)
	}
	if err := engine.Interrupt(); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	select {
	case <-runDone:
	}
}

func TestLiveWatchSurfacesAttentionStreamFailureBeforeArbitration(t *testing.T) {
	store, _, service := newRuntimeControlTestService(t, nil, nil, runtime.Config{})
	streamErr := errors.New("attention stream failed")
	service.WithLiveWatchPromptSources(liveWatchPromptSourceStub{}, failingLiveWatchAttention{err: streamErr})

	_, err := service.LiveWatch(context.Background(), &promptpb.LiveWatchRequest{SessionId: requestfixture.Selector(t, store.Meta().SessionID)})
	if !errors.Is(err, streamErr) {
		t.Fatalf("LiveWatch error = %v, want attention stream failure", err)
	}
}

func TestLiveWatchResultClassifiesTypedTerminalStates(t *testing.T) {
	id := runtimeids.NewSessionID()
	cases := []struct {
		name       string
		result     runtime.LiveRunResult
		err        error
		failure    func(*promptpb.LiveWatchOutcome) *promptpb.LiveWatchFailure
		reason     string
		diagnostic string
	}{
		{"no final", runtime.LiveRunResult{NoFinalReason: runtime.LiveRunNoFinalAnswerReasonGoalLoop}, runtime.ErrLiveRunNoFinalAnswer, (*promptpb.LiveWatchOutcome).GetNoFinalResult, "", ""},
		{"interrupted", runtime.LiveRunResult{Status: runtime.RunStatusInterrupted, Error: errors.New("stop detail")}, errors.New("terminal"), (*promptpb.LiveWatchOutcome).GetInterrupted, "interrupted", "stop detail"},
		{"error", runtime.LiveRunResult{Status: runtime.RunStatusFailed, Error: errors.New("failure detail")}, errors.New("terminal"), (*promptpb.LiveWatchOutcome).GetExecutionError, "terminal", "failure detail"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response, err := liveWatchResult(id, textutil.Value("session"), tc.result, tc.err)
			if err != nil {
				t.Fatalf("result = %+v, err = %v", response, err)
			}
			failure := tc.failure(response.Outcome)
			if failure == nil {
				t.Fatalf("unexpected terminal outcome: %+v", response.Outcome)
			}
			if tc.reason == "" {
				return
			}
			if failure.Reason != tc.reason ||
				failure.Diagnostic == nil || *failure.Diagnostic != tc.diagnostic {
				t.Fatalf("failure = %+v", failure)
			}
		})
	}
}
