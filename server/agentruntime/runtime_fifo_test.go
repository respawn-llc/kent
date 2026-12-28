package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"core/server/agentruntime/internal/eiq"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	"core/shared/clientui"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/textutil"
	"core/shared/toolspec"
)

func TestAgentStepBoundaryDrainsEveryAcceptedSteerBeforeNextRequest(t *testing.T) {
	first := commentaryResponse("working", llm.ToolCall{
		ID:    "boundary-tool",
		Name:  string(toolspec.ToolExecCommand),
		Input: json.RawMessage(`{"command":"true"}`),
	})
	client, requestStarted, releaseRequest := newGatedHookClient(first, finalTextResponse("done"))
	engine := mustNewTestEngine(
		t,
		mustCreateTestSession(t),
		client,
		newTestToolRegistry(t, tools.HandlerRegistration{
			ID:      toolspec.ToolExecCommand,
			Handler: fakeTool{name: toolspec.ToolExecCommand},
		}),
		Config{Model: "gpt-6-sol"},
	)

	runDone := make(chan error, 1)
	go func() {
		_, err := engine.SubmitUserMessage(t.Context(), "start")
		runDone <- err
	}()
	<-requestStarted

	texts := []string{"first steer", "second steer", "third steer"}
	expectedMessages := make([]string, 0, len(texts))
	steerDone := make(chan error, len(texts))
	for _, text := range texts {
		steer := NewAgentSteer(runtimeids.SessionIdentity{ID: runtimeids.NewSessionID()}, text)
		expectedMessages = append(expectedMessages, messageContent(steer.Message()))
		go func() {
			_, _, accepted, err := engine.QueueSteerForActiveRun(t.Context(), runtimeids.NewQueueItemID().String(), "", &steer, QueueInputOwner{}, nil)
			if err == nil && !accepted {
				err = errors.New("Agent Steer was not accepted")
			}
			steerDone <- err
		}()
	}
	for range texts {
		if err := <-steerDone; err != nil {
			t.Fatalf("accept Agent Steer: %v", err)
		}
	}
	if pending := pendingWorkTestSnapshot(t, engine); len(pending.Items) != len(texts) {
		t.Fatalf("Pending Work before boundary = %+v, want every accepted Steer", pending.Items)
	}
	releaseRequest()
	if err := <-runDone; err != nil {
		t.Fatalf("Agent Turn: %v", err)
	}

	client.mu.Lock()
	requests := append([]llm.Request(nil), client.calls...)
	client.mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("provider requests = %d, want 2", len(requests))
	}
	found := make(map[string]bool, len(expectedMessages))
	for _, message := range requestMessages(requests[1]) {
		if message.Role == llm.RoleDeveloper &&
			message.MessageType != nil &&
			*message.MessageType == llm.MessageTypeAgentSteer {
			found[messageContent(message)] = true
		}
	}
	for _, message := range expectedMessages {
		if !found[message] {
			t.Fatalf("next provider request omitted an accepted Agent Steer: %+v", requestMessages(requests[1]))
		}
	}
	if pending := pendingWorkTestSnapshot(t, engine); len(pending.Items) != 0 {
		t.Fatalf("Pending Work after next request = %+v, want empty", pending.Items)
	}
}

func TestAgentStepBoundaryDrainsSteersAcceptedWhileFollowingRequestIsPreparing(t *testing.T) {
	persistence := sessiontest.NewMemoryPersistence(session.EventLogVersionV1)
	gate := sessiontest.NewPersistenceGate(persistence)
	root := t.TempDir()
	store := createRuntimeTestSession(t, persistence, root, "ws", root, session.WithPersistenceObserver(gate))
	first := commentaryResponse("working", llm.ToolCall{
		ID:    "live-tail-boundary-tool",
		Name:  string(toolspec.ToolExecCommand),
		Input: json.RawMessage(`{"command":"true"}`),
	})
	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	followingRequestStarted := make(chan struct{})
	releaseFollowingRequest := make(chan struct{})
	client := &hookClient{response: first}
	client.beforeReturn = func() error {
		close(requestStarted)
		<-releaseRequest
		client.mu.Lock()
		client.response = finalTextResponse("done")
		client.beforeReturn = func() error {
			client.mu.Lock()
			client.beforeReturn = nil
			client.mu.Unlock()
			close(followingRequestStarted)
			<-releaseFollowingRequest
			return nil
		}
		client.mu.Unlock()
		return nil
	}
	var releaseRequestOnce sync.Once
	releaseInitialRequest := func() {
		releaseRequestOnce.Do(func() { close(releaseRequest) })
	}
	var releaseFollowingRequestOnce sync.Once
	releaseNextRequest := func() {
		releaseFollowingRequestOnce.Do(func() { close(releaseFollowingRequest) })
	}
	t.Cleanup(releaseInitialRequest)
	t.Cleanup(releaseNextRequest)
	engine := mustNewTestEngine(
		t,
		store,
		client,
		newTestToolRegistry(t, tools.HandlerRegistration{
			ID:      toolspec.ToolExecCommand,
			Handler: fakeTool{name: toolspec.ToolExecCommand},
		}),
		Config{Model: "gpt-6-sol"},
	)

	runDone := make(chan error, 1)
	go func() {
		_, err := engine.SubmitUserMessage(t.Context(), "start")
		runDone <- err
	}()
	<-requestStarted

	queueSteer := func(text string, beforeQueue func() error) (<-chan error, string) {
		t.Helper()
		done := make(chan error, 1)
		steer := NewAgentSteer(runtimeids.SessionIdentity{ID: runtimeids.NewSessionID()}, text)
		go func() {
			_, _, accepted, queueErr := engine.QueueSteerForActiveRun(t.Context(), runtimeids.NewQueueItemID().String(), "", &steer, QueueInputOwner{}, func(commit func() (bool, error)) (bool, error) {
				if beforeQueue != nil {
					if err := beforeQueue(); err != nil {
						return false, err
					}
				}
				return commit()
			})
			if queueErr == nil && !accepted {
				queueErr = errors.New("Agent Steer was not accepted")
			}
			done <- queueErr
		}()
		return done, messageContent(steer.Message())
	}

	type persistenceBlock struct {
		entered <-chan struct{}
		release func()
	}
	persistenceBlockReady := make(chan persistenceBlock, 1)
	firstSteerDone, firstSteerMessage := queueSteer("first steer", func() error {
		persistenceObservations := 0
		entered, release := gate.BlockWhen(func(session.PersistedStoreSnapshot) bool {
			persistenceObservations++
			// The first observation commits the tool result and first Steer.
			// The second prepares durable state for the following request.
			return persistenceObservations == 2
		})
		persistenceBlockReady <- persistenceBlock{entered: entered, release: release}
		return nil
	})
	block := <-persistenceBlockReady
	t.Cleanup(block.release)
	if err := <-firstSteerDone; err != nil {
		t.Fatalf("accept first Agent Steer: %v", err)
	}
	releaseInitialRequest()
	<-block.entered

	secondSteerDone, secondSteerMessage := queueSteer("second steer", nil)
	secondSteerErr := <-secondSteerDone
	thirdSteerDone, thirdSteerMessage := queueSteer("third steer", nil)
	thirdSteerErr := <-thirdSteerDone
	block.release()
	<-followingRequestStarted

	client.mu.Lock()
	requests := append([]llm.Request(nil), client.calls...)
	client.mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("provider requests at following boundary = %d, want 2", len(requests))
	}
	var actualSteers []string
	for _, message := range requestMessages(requests[1]) {
		if message.Role == llm.RoleDeveloper &&
			message.MessageType != nil &&
			*message.MessageType == llm.MessageTypeAgentSteer {
			actualSteers = append(actualSteers, messageContent(message))
		}
	}
	expectedSteers := []string{firstSteerMessage, secondSteerMessage, thirdSteerMessage}
	if !slices.Equal(actualSteers, expectedSteers) {
		t.Fatalf("following provider request Steers = %+v, want %+v", actualSteers, expectedSteers)
	}

	releaseNextRequest()
	if secondSteerErr != nil {
		t.Fatalf("accept second Agent Steer: %v", secondSteerErr)
	}
	if thirdSteerErr != nil {
		t.Fatalf("accept third Agent Steer: %v", thirdSteerErr)
	}
	if err := <-runDone; err != nil {
		t.Fatalf("Agent Turn: %v", err)
	}
	waitEngineLifecycleTasks(t, engine)

	if pending := pendingWorkTestSnapshot(t, engine); len(pending.Items) != 0 {
		t.Fatalf("Pending Work after following request = %+v, want empty", pending.Items)
	}
}

func TestWorktreeTransitionRunsBeforeQueuedHumanProviderTurn(t *testing.T) {
	toolCall := llm.ToolCall{
		ID:    "hold-preceding-step",
		Name:  string(toolspec.ToolExecCommand),
		Input: json.RawMessage(`{"command":"pwd"}`),
	}
	client := &fakeClient{responses: []llm.Response{
		commentaryResponse("working", toolCall),
		finalTextResponse("done"),
	}}
	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})
	engine := mustNewTestEngine(
		t,
		mustCreateFileTestSession(t),
		client,
		newTestToolRegistry(t, tools.HandlerRegistration{
			ID: toolspec.ToolExecCommand,
			Handler: blockingTool{
				name:    toolspec.ToolExecCommand,
				started: toolStarted,
				release: releaseTool,
			},
		}),
		Config{Model: "gpt-6-sol"},
	)

	initialDone := make(chan error, 1)
	go func() {
		_, err := engine.SubmitUserMessage(t.Context(), "start")
		initialDone <- err
	}()
	<-toolStarted

	humanApplying := make(chan struct{})
	releaseHumanApplication := make(chan struct{})
	humanDone := make(chan error, 1)
	go func() {
		_, _, accepted, err := engine.QueueSteerForActiveRun(
			t.Context(), runtimeids.NewQueueItemID().String(), "queued human turn", nil, QueueInputOwner{},
			func(commit func() (bool, error)) (bool, error) {
				close(humanApplying)
				<-releaseHumanApplication
				return commit()
			},
		)
		if err == nil && !accepted {
			err = errors.New("queued Human input was not accepted")
		}
		humanDone <- err
	}()
	<-humanApplying

	transitionStarted := make(chan struct{})
	transitionScheduled := make(chan struct{})
	releaseTransition := make(chan struct{})
	transitionDone := make(chan error, 1)
	go func() {
		transitionDone <- engine.RunExecutionTargetTransition(t.Context(), func() { close(transitionScheduled) }, func() error {
			close(transitionStarted)
			<-releaseTransition
			return nil
		})
	}()
	close(releaseHumanApplication)
	if err := <-humanDone; err != nil {
		t.Fatalf("accept queued Human input: %v", err)
	}
	<-transitionScheduled
	close(releaseTool)

	<-transitionStarted
	if got := fakeClientCallCount(client); got != 1 {
		t.Fatal("queued Human provider turn started while the Worktree transition held eligibility")
	}

	close(releaseTransition)
	if err := <-transitionDone; err != nil {
		t.Fatalf("Worktree transition: %v", err)
	}
	if err := <-initialDone; err != nil {
		t.Fatalf("preceding Agent turn: %v", err)
	}
	waitEngineLifecycleTasks(t, engine)
	if got := fakeClientCallCount(client); got != 2 {
		t.Fatal("queued Human provider turn did not start after the Worktree transition")
	}
}

func TestWorktreeTransitionWaitsForActiveAgentStepBoundary(t *testing.T) {
	synctest.Test(t, testWorktreeTransitionWaitsForActiveAgentStepBoundary)
}

type indeterminateTargetError struct{ error }

func (indeterminateTargetError) WorktreeTransitionIndeterminate() {}

func TestIndeterminateWorktreeRetiresBeforeQueuedTransition(t *testing.T) {
	synctest.Test(t, testIndeterminateWorktreeRetiresBeforeQueuedTransition)
}

func testIndeterminateWorktreeRetiresBeforeQueuedTransition(t *testing.T) {
	engine := pendingWorkTestEngine(t, Config{
		Model:                 "gpt-6-sol",
		LifecycleRuntimeAbort: func() error { return ErrEngineClosed },
	})
	release := pendingWorkTestHoldStep(t, engine, ActiveKindUserTurn)
	started := make(chan struct{}, 1)
	mutation := make(chan eiq.Deferred[bool], 1)
	leave := runtimeinput.PendingWorkWorktreeTransition{Transition: runtimeinput.PendingWorkWorktreeTransitionLeave}
	_, err := engine.ScheduleWorktreeTransition(t.Context(), clientui.NewWorktreeTransitionID(), leave, func(ctx context.Context) error {
		return engine.ApplyWorktreeTransitionTerminal(ctx, func(context.Context, *session.WorktreeReminderState) error {
			deferred, _ := sendIntent(engine, eiq.AutoCompaction[runtimeReducer](false))
			mutation <- deferred
			return indeterminateTargetError{errors.New("target rollback failed")}
		})
	})
	pendingWorkTestNoError(t, err)
	_, err = engine.ScheduleWorktreeTransition(t.Context(), clientui.NewWorktreeTransitionID(), leave, func(context.Context) error {
		started <- struct{}{}
		return nil
	})
	pendingWorkTestNoError(t, err)
	release()
	waitEngineLifecycleTasks(t, engine)
	synctest.Wait()
	if engine.ChatSnapshot().StreamingError == "" {
		t.Fatal("retirement hid the target rollback failure")
	}
	if _, err := (<-mutation).Await(t.Context()); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("mutation queued behind failed rollback: %v", err)
	}
	select {
	case <-started:
		t.Fatal("queued transition ran against an indeterminate target")
	default:
	}
}

func testWorktreeTransitionWaitsForActiveAgentStepBoundary(t *testing.T) {
	toolCall := llm.ToolCall{
		ID:    "hold-active-step",
		Name:  string(toolspec.ToolExecCommand),
		Input: json.RawMessage(`{"command":"pwd"}`),
	}
	client := &fakeClient{responses: []llm.Response{
		commentaryResponse("working", toolCall),
		finalTextResponse("done"),
	}}
	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})
	engine := mustNewTestEngine(
		t,
		mustCreateFileTestSession(t),
		client,
		newTestToolRegistry(t, tools.HandlerRegistration{
			ID: toolspec.ToolExecCommand,
			Handler: blockingTool{
				name:    toolspec.ToolExecCommand,
				started: toolStarted,
				release: releaseTool,
			},
		}),
		Config{Model: "gpt-6-sol"},
	)

	initialDone := make(chan error, 1)
	go func() {
		_, err := engine.SubmitUserMessage(t.Context(), "start")
		initialDone <- err
	}()
	<-toolStarted

	transitionStarted := make(chan struct{})
	releaseTransition := make(chan struct{})
	transitionDone := make(chan error, 1)
	go func() {
		transitionDone <- engine.RunExecutionTargetTransition(t.Context(), nil, func() error {
			close(transitionStarted)
			<-releaseTransition
			return nil
		})
	}()
	synctest.Wait()
	select {
	case <-transitionStarted:
		t.Fatal("Worktree transition preempted the active Agent Step")
	default:
	}

	close(releaseTool)
	<-transitionStarted
	if got := fakeClientCallCount(client); got != 1 {
		t.Fatalf("ordinary provider continuation started before Worktree: calls=%d", got)
	}

	queuedCtx, cancel := context.WithCancel(t.Context())
	queuedDone := make(chan error, 1)
	go func() {
		queuedDone <- engine.RunExecutionTargetTransition(queuedCtx, cancel, func() error {
			return errors.New("canceled transition executed")
		})
	}()
	if err := <-queuedDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel queued transition: %v", err)
	}
	synctest.Wait()
	if got := fakeClientCallCount(client); got != 1 {
		t.Errorf("canceling a later transition resumed the provider during Worktree: calls=%d", got)
	}

	close(releaseTransition)
	if err := <-transitionDone; err != nil {
		t.Fatalf("Worktree transition: %v", err)
	}
	if err := <-initialDone; err != nil {
		t.Fatalf("active Agent turn: %v", err)
	}
	if got := fakeClientCallCount(client); got != 2 {
		t.Fatalf("ordinary provider continuation calls=%d, want 2 after Worktree", got)
	}
}

func newHeldReviewerWorktreeEngine(t *testing.T, mainClient llm.Client) (*Engine, <-chan struct{}) {
	t.Helper()
	reviewerClient, reviewerStarted, releaseReviewer := newGatedHookClient(
		llm.Response{
			Assistant: llm.Message{
				Role:    llm.RoleAssistant,
				Content: textutil.Value(`{"suggestions":[]}`),
			},
			Usage: llm.Usage{WindowTokens: 200000},
		},
		llm.Response{},
	)
	engine := mustNewTestEngine(
		t,
		mustCreateFileTestSession(t),
		mainClient,
		tools.NewRegistry(),
		Config{
			Model: "gpt-6-sol",
			Reviewer: ReviewerConfig{
				Frequency:     "all",
				Model:         "gpt-6-sol",
				ThinkingLevel: "low",
				Client:        reviewerClient,
			},
		},
	)
	t.Cleanup(func() {
		releaseReviewer()
		waitEngineLifecycleTasks(t, engine)
	})
	return engine, reviewerStarted
}

func TestWorktreeTransitionRunsWhileReviewerIsActive(t *testing.T) {
	engine, reviewerStarted := newHeldReviewerWorktreeEngine(
		t,
		&fakeClient{responses: []llm.Response{finalTextResponse("done")}},
	)
	if _, err := engine.SubmitUserMessage(t.Context(), "start Reviewer"); err != nil {
		t.Fatalf("SubmitUserMessage: %v", err)
	}
	<-reviewerStarted

	transitionRan := false
	err := engine.RunExecutionTargetTransition(t.Context(), nil, func() error {
		transitionRan = true
		return nil
	})
	if err != nil {
		t.Fatalf("RunWorktreeTransition: %v", err)
	}
	if !transitionRan {
		t.Fatal("Worktree transition did not run while Reviewer was active")
	}
}

func nonOverlappingStepLifecycle() StepLifecycle {
	var mu sync.Mutex
	var active bool
	return func(_ string, snapshot RunSnapshot) error {
		mu.Lock()
		defer mu.Unlock()
		running := snapshot.Status == RunStatusRunning
		if running == active {
			return errors.New("overlapping or unpaired external Engine Step")
		}
		active = running
		return nil
	}
}

func TestWorktreeTransitionUsesReviewerFollowUpStepAtToolBoundary(t *testing.T) {
	synctest.Test(t, testWorktreeTransitionUsesReviewerFollowUpStepAtToolBoundary)
}

func testWorktreeTransitionUsesReviewerFollowUpStepAtToolBoundary(t *testing.T) {
	toolCall := llm.ToolCall{
		ID:    "reviewer-follow-up-tool",
		Name:  string(toolspec.ToolExecCommand),
		Input: json.RawMessage(`{"command":"pwd"}`),
	}
	mainClient := &fakeClient{responses: []llm.Response{
		finalTextResponse("initial"),
		commentaryResponse("applying review", toolCall),
		finalTextResponse("review applied"),
	}}
	reviewerClient := &fakeClient{responses: []llm.Response{{
		Assistant: llm.Message{
			Role:    llm.RoleAssistant,
			Content: textutil.Value(`{"suggestions":["apply correction"]}`),
		},
		Usage: llm.Usage{WindowTokens: 200000},
	}}}
	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})
	engine := mustNewTestEngine(
		t,
		mustCreateFileTestSession(t),
		mainClient,
		newTestToolRegistry(t, tools.HandlerRegistration{
			ID: toolspec.ToolExecCommand,
			Handler: blockingTool{
				name:    toolspec.ToolExecCommand,
				started: toolStarted,
				release: releaseTool,
			},
		}),
		Config{
			Model:         "gpt-6-sol",
			StepLifecycle: nonOverlappingStepLifecycle(),
			Reviewer: ReviewerConfig{
				Frequency:     "all",
				Model:         "gpt-6-sol",
				ThinkingLevel: "low",
				Client:        reviewerClient,
			},
		},
	)
	var releaseToolOnce sync.Once
	releaseHeldTool := func() { releaseToolOnce.Do(func() { close(releaseTool) }) }
	t.Cleanup(func() {
		releaseHeldTool()
		waitEngineLifecycleTasks(t, engine)
	})

	if _, err := engine.SubmitUserMessage(t.Context(), "start Reviewer follow-up"); err != nil {
		t.Fatalf("SubmitUserMessage: %v", err)
	}
	<-toolStarted
	if got := engine.ReviewerActivity(); got != runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_ADDRESSING_FEEDBACK {
		t.Fatalf("Reviewer activity completed before its follow-up tool boundary: %q", got)
	}

	transitionRan := false
	transitionDone := make(chan error, 1)
	go func() {
		transitionDone <- engine.RunExecutionTargetTransition(t.Context(), nil, func() error {
			transitionRan = true
			return nil
		})
	}()
	synctest.Wait()
	select {
	case err := <-transitionDone:
		t.Fatalf("Worktree transition completed before the Reviewer follow-up tool boundary: %v", err)
	default:
	}

	releaseHeldTool()
	if err := <-transitionDone; err != nil {
		t.Fatalf("Worktree transition failed at Reviewer follow-up boundary: %v", err)
	}
	if !transitionRan {
		t.Fatal("Worktree transition callback did not run")
	}
	waitEngineLifecycleTasks(t, engine)
	if got := engine.ReviewerActivity(); got != runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE {
		t.Fatal("Reviewer activity remained active after its follow-up completed")
	}
}

func TestQueuedAutoCompactionUpdatesReportChangesInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engine := pendingWorkTestEngine(t, Config{Model: "gpt-6-sol"})
		release := pendingWorkTestHoldStep(t, engine, ActiveKindUserTurn)
		for _, update := range []struct{ enabled, changed bool }{{false, true}, {false, false}, {true, true}} {
			go func() {
				changed, enabled, err := engine.SetAutoCompactionEnabled(t.Context(), update.enabled)
				if err != nil || changed != update.changed || enabled != update.enabled {
					t.Errorf("set %+v: changed=%v enabled=%v err=%v", update, changed, enabled, err)
				}
			}()
			synctest.Wait()
		}
		release()
		synctest.Wait()
		if !engine.AutoCompactionEnabled() {
			t.Error("last queued setting did not take effect")
		}
	})
}

func TestEngineDefersOrdinaryRuntimeMutationUntilProtectedStepFinishes(t *testing.T) {
	synctest.Test(t, testEngineDefersOrdinaryRuntimeMutationUntilProtectedStepFinishes)
}

func testEngineDefersOrdinaryRuntimeMutationUntilProtectedStepFinishes(t *testing.T) {
	engine := mustNewTestEngine(
		t,
		mustCreateFileTestSession(t),
		&fakeClient{},
		tools.NewRegistry(),
		Config{Model: "gpt-6-sol"},
	)
	stepStarted := make(chan struct{})
	releaseStep := make(chan struct{})
	stepDone := make(chan error, 1)
	go func() {
		stepDone <- engine.RunWhenIdle(t.Context(), ActiveKindUserTurn, func() error {
			close(stepStarted)
			<-releaseStep
			return nil
		})
	}()
	<-stepStarted

	mutationDone := make(chan error, 1)
	go func() {
		mutationDone <- engine.ReportOperatorFeedback(t.Context(), OperatorFeedback{Kind: FeedbackCommandInfo, Text: "after boundary", NoticeID: "notice"})
	}()
	synctest.Wait()
	select {
	case err := <-mutationDone:
		t.Fatalf("ordinary Runtime mutation completed during protected Step: %v", err)
	default:
	}

	close(releaseStep)
	if err := <-stepDone; err != nil {
		t.Fatalf("finish protected Agent Step: %v", err)
	}
	if err := <-mutationDone; err != nil {
		t.Fatalf("apply Runtime mutation at boundary: %v", err)
	}
	entries := engine.ChatSnapshot().Entries
	if len(entries) != 1 || entries[0].Text != "after boundary" {
		t.Fatalf("post-boundary transcript = %+v", entries)
	}
}

func TestActiveSessionRuntimeFIFOsAreIndependent(t *testing.T) {
	first := mustNewTestEngine(
		t,
		mustCreateFileTestSession(t),
		&fakeClient{},
		tools.NewRegistry(),
		Config{Model: "gpt-6-sol"},
	)
	second := mustNewTestEngine(
		t,
		mustCreateFileTestSession(t),
		&fakeClient{},
		tools.NewRegistry(),
		Config{Model: "gpt-6-sol", SupportedThinkingValues: []string{"low"}},
	)
	err := first.ApplyWorktreeTransitionTerminal(t.Context(), func(context.Context, *session.WorktreeReminderState) error {
		return second.SetThinkingLevel(t.Context(), "low")
	})
	if err != nil {
		t.Fatalf("second Session Runtime mutation: %v", err)
	}
}

func TestEngineAppliesStreamingStateAndItsEventAsOneOrderedMutation(t *testing.T) {
	synctest.Test(t, testEngineAppliesStreamingStateAndItsEventAsOneOrderedMutation)
}

func testEngineAppliesStreamingStateAndItsEventAsOneOrderedMutation(t *testing.T) {
	engine := mustNewTestEngine(
		t,
		mustCreateFileTestSession(t),
		&fakeClient{},
		tools.NewRegistry(),
		Config{Model: "gpt-6-sol"},
	)
	stepStarted := make(chan struct{})
	releaseStep := make(chan struct{})
	stepDone := make(chan error, 1)
	go func() {
		stepDone <- engine.RunWhenIdle(t.Context(), ActiveKindUserTurn, func() error {
			close(stepStarted)
			<-releaseStep
			return nil
		})
	}()
	<-stepStarted

	mutationDone := make(chan struct{})
	go func() {
		engine.SetStreamingError("ordered error")
		close(mutationDone)
	}()
	synctest.Wait()
	select {
	case <-mutationDone:
		t.Fatal("streaming mutation completed during protected Step")
	default:
	}
	if got := engine.ChatSnapshot().StreamingError; got != "" {
		t.Fatalf("streaming error applied before its ordered event: %q", got)
	}

	close(releaseStep)
	if err := <-stepDone; err != nil {
		t.Fatalf("finish protected Agent Step: %v", err)
	}
	<-mutationDone
	if got := engine.ChatSnapshot().StreamingError; got != "ordered error" {
		t.Fatalf("streaming error = %q, want ordered error", got)
	}
}

func TestForegroundShellReleasesRuntimeFIFOAfterScheduling(t *testing.T) {
	synctest.Test(t, testForegroundShellReleasesRuntimeFIFOAfterScheduling)
}

func testForegroundShellReleasesRuntimeFIFOAfterScheduling(t *testing.T) {
	handler := &heldRuntimeShell{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	engine := mustNewTestEngine(
		t,
		mustCreateFileTestSession(t),
		&fakeClient{},
		newTestToolRegistry(t, tools.HandlerRegistration{
			ID:      toolspec.ToolExecCommand,
			Handler: handler,
		}),
		Config{Model: "gpt-6-sol", SupportedThinkingValues: []string{"low"}},
	)

	release := sync.OnceFunc(func() { close(handler.release) })
	t.Cleanup(release)

	shellDone := make(chan error, 1)
	go func() {
		err := executeTestShell(t.Context(), engine, "pwd")
		shellDone <- err
	}()
	synctest.Wait()
	<-handler.started

	settingDone := make(chan error, 1)
	go func() {
		settingDone <- engine.SetThinkingLevel(t.Context(), "low")
	}()
	if err := <-settingDone; err != nil {
		t.Fatalf("apply setting while shell is held: %v", err)
	}

	release()
	if err := <-shellDone; err != nil {
		t.Fatalf("foreground shell: %v", err)
	}
}

func TestWorktreeTerminalEffectReentersAtTheCurrentRuntimeTail(t *testing.T) {
	synctest.Test(t, testWorktreeTerminalEffectReentersAtTheCurrentRuntimeTail)
}

func TestWorktreeTerminalRunsUntilOwnerFinishesDuringClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engine := pendingWorkTestEngine(t, Config{Model: "gpt-6-sol"})
		caller, cancel := context.WithCancel(t.Context())
		closed := make(chan error, 1)
		err := engine.ApplyWorktreeTransitionTerminal(caller, func(terminal context.Context, _ *session.WorktreeReminderState) error {
			cancel()
			if err := context.Cause(terminal); err != nil {
				t.Errorf("caller canceled admitted worktree commit: %v", err)
			}
			queued := make(chan error, 1)
			go func() {
				queued <- engine.ApplyWorktreeTransitionTerminal(t.Context(), func(context.Context, *session.WorktreeReminderState) error { return nil })
			}()
			synctest.Wait()
			go func() { closed <- engine.Close() }()
			<-terminal.Done()
			if err := <-queued; !errors.Is(err, ErrEngineClosed) {
				t.Errorf("queued worktree commit during close: %v", err)
			}
			synctest.Wait()
			select {
			case err := <-closed:
				t.Fatalf("engine closed during worktree commit: %v", err)
			default:
			}
			return context.Cause(terminal)
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("worktree commit cancellation: %v", err)
		}
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
	})
}

func testWorktreeTerminalEffectReentersAtTheCurrentRuntimeTail(t *testing.T) {
	engine := mustNewTestEngine(
		t,
		mustCreateFileTestSession(t),
		&fakeClient{},
		tools.NewRegistry(),
		Config{Model: "gpt-6-sol"},
	)
	transitionStarted := make(chan struct{})
	releaseTransition := make(chan struct{})
	terminalApplied := make(chan struct{})
	transitionDone := make(chan error, 1)
	go func() {
		transitionDone <- engine.RunExecutionTargetTransition(t.Context(), nil, func() error {
			close(transitionStarted)
			<-releaseTransition
			return engine.ApplyWorktreeTransitionTerminal(t.Context(), func(context.Context, *session.WorktreeReminderState) error {
				close(terminalApplied)
				return nil
			})
		})
	}()
	<-transitionStarted

	err := engine.ApplyWorktreeTransitionTerminal(t.Context(), func(context.Context, *session.WorktreeReminderState) error {
		close(releaseTransition)
		synctest.Wait()
		select {
		case <-terminalApplied:
			t.Fatal("Worktree terminal effect bypassed the current Runtime tail")
		default:
		}

		return nil
	})
	if err != nil {
		t.Fatalf("later Runtime mutation: %v", err)
	}
	if err := <-transitionDone; err != nil {
		t.Fatalf("Worktree transition: %v", err)
	}
}

func TestManualCompactionReleasesRuntimeFIFOAfterScheduling(t *testing.T) {
	client := &heldRuntimeCompactionClient{
		fakeCompactionClient: &fakeCompactionClient{
			compactionResponses: []llm.CompactionResponse{{
				OutputItems: []llm.ResponseItem{llm.ResponseItem{
					Type:             llm.ResponseItemTypeCompaction,
					EncryptedContent: textutil.Value("checkpoint"),
				}},
				Usage: llm.Usage{WindowTokens: 200000},
			}},
		},
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	engine := mustNewTestEngine(
		t,
		mustCreateFileTestSession(t),
		client,
		tools.NewRegistry(),
		Config{Model: "gpt-6-sol", SupportedThinkingValues: []string{"low"}},
	)
	engine.compaction.SetManualCompactionEligible(true)

	compactionDone := make(chan error, 1)
	go func() {
		compactionDone <- requestManualCompaction(engine, t.Context(), "")
	}()
	if err := <-compactionDone; err != nil {
		t.Fatalf("schedule manual compaction: %v", err)
	}
	<-client.started
	if err := engine.SetThinkingLevel(t.Context(), "low"); err != nil {
		t.Fatalf("apply setting while manual compaction is held: %v", err)
	}
	close(client.release)
}

func TestSteersAcceptedDuringCompactionFullyDrainIntoTheFollowingAgentStep(t *testing.T) {
	client := &heldRuntimeCompactionClient{
		fakeCompactionClient: &fakeCompactionClient{
			compactionResponses: []llm.CompactionResponse{{
				OutputItems: []llm.ResponseItem{llm.ResponseItem{
					Type:             llm.ResponseItemTypeCompaction,
					EncryptedContent: textutil.Value("checkpoint"),
				}},
				Usage: llm.Usage{WindowTokens: 200000},
			}},
			responses: []llm.Response{finalTextResponse("done")},
		},
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	engine := mustNewTestEngine(
		t,
		mustCreateFileTestSession(t),
		client,
		tools.NewRegistry(),
		Config{Model: "gpt-6-sol", SupportedThinkingValues: []string{"low"}},
	)
	engine.compaction.SetManualCompactionEligible(true)

	if err := requestManualCompaction(engine, t.Context(), ""); err != nil {
		t.Fatalf("schedule manual compaction: %v", err)
	}
	<-client.started

	texts := []string{"first steer", "second steer", "third steer"}
	for _, text := range texts {
		if _, err := engine.Steer(t.Context(), text, nil); err != nil {
			t.Fatalf("accept %q during compaction: %v", text, err)
		}
	}
	if pending := pendingWorkTestSnapshot(t, engine); len(pending.Items) != len(texts) {
		t.Fatalf("Pending Work during compaction = %+v, want every accepted Steer", pending.Items)
	}

	close(client.release)
	waitEngineLifecycleTasks(t, engine)

	client.mu.Lock()
	requests := append([]llm.Request(nil), client.calls...)
	client.mu.Unlock()
	if len(requests) != 1 {
		t.Fatalf("post-compaction provider requests = %d, want 1", len(requests))
	}
	var actual []string
	for _, message := range requestMessages(requests[0]) {
		if message.Role == llm.RoleUser {
			actual = append(actual, messageContent(message))
		}
	}
	if !slices.Equal(actual, texts) {
		t.Fatalf("post-compaction human messages = %q, want distinct ordered messages %q", actual, texts)
	}
	if pending := pendingWorkTestSnapshot(t, engine); len(pending.Items) != 0 {
		t.Fatalf("Pending Work after post-compaction request = %+v, want empty", pending.Items)
	}
}

type heldRuntimeShell struct {
	started  chan struct{}
	release  chan struct{}
	returned chan struct{}
}

func (h *heldRuntimeShell) Call(ctx context.Context, call tools.Call) (tools.Result, error) {
	close(h.started)
	select {
	case <-h.release:
		if h.returned != nil {
			close(h.returned)
		}
		return tools.Result{
			CallID: call.ID,
			Name:   toolspec.ToolExecCommand,
			Output: []byte(`"done"`),
		}, nil
	case <-ctx.Done():
		return tools.Result{}, context.Cause(ctx)
	}
}

type heldRuntimeCompactionClient struct {
	*fakeCompactionClient
	started  chan struct{}
	release  chan struct{}
	onCancel func()
}

func (c *heldRuntimeCompactionClient) Compact(
	ctx context.Context,
	request llm.CompactionRequest,
) (llm.CompactionResponse, error) {
	close(c.started)
	select {
	case <-c.release:
		return c.fakeCompactionClient.Compact(ctx, request)
	case <-ctx.Done():
		if c.onCancel != nil {
			c.onCancel()
		}
		return llm.CompactionResponse{}, context.Cause(ctx)
	}
}
