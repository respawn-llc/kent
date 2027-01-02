package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/authmanager"
	"core/server/llm"
	"core/server/runtimewire"
	"core/server/sessionstore"
	"core/shared/config"
	"core/shared/protoapi"
	chatpb "core/shared/protoapi/gen/kent/api/chat"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
)

type catalogGeneration struct {
	reply chan llm.Response
}

type catalogCompaction struct {
	ctx   context.Context
	reply chan error
}

type catalogCompactionClient struct {
	generations chan catalogGeneration
	compactions chan catalogCompaction
}

func (c *catalogCompactionClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{ProviderID: "openai", SupportsResponsesAPI: true, SupportsResponsesCompact: true}, nil
}

func (c *catalogCompactionClient) Generate(ctx context.Context, _ llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	call := catalogGeneration{reply: make(chan llm.Response, 1)}
	select {
	case c.generations <- call:
	case <-ctx.Done():
		return llm.Response{}, context.Cause(ctx)
	}
	select {
	case response := <-call.reply:
		return response, nil
	case <-ctx.Done():
		return llm.Response{}, context.Cause(ctx)
	}
}

func (c *catalogCompactionClient) Compact(ctx context.Context, _ llm.CompactionRequest) (llm.CompactionResponse, error) {
	call := catalogCompaction{ctx: ctx, reply: make(chan error, 1)}
	select {
	case c.compactions <- call:
	case <-ctx.Done():
		return llm.CompactionResponse{}, context.Cause(ctx)
	}
	select {
	case err := <-call.reply:
		if err != nil {
			return llm.CompactionResponse{}, err
		}
		return llm.CompactionResponse{
			OutputItems: []llm.ResponseItem{{
				Type: llm.ResponseItemTypeCompaction, ID: new("checkpoint"), EncryptedContent: new("summary"),
			}},
			Usage: llm.Usage{
				InputTokens: new(1_000), OutputTokens: new(100), WindowTokens: 400_000,
				ContextUsage: &llm.ContextUsage{Tokens: 1_000, MeasurementPoint: llm.ContextMeasurementInput},
			},
		}, nil
	case <-ctx.Done():
		return llm.CompactionResponse{}, context.Cause(ctx)
	}
}

func catalogFinalResponse(tokens int) llm.Response {
	return llm.Response{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: new("done"), Phase: new(llm.MessagePhaseFinal)},
		Usage: llm.Usage{
			InputTokens: &tokens, OutputTokens: new(100), WindowTokens: 400_000,
			ContextUsage: &llm.ContextUsage{Tokens: tokens, MeasurementPoint: llm.ContextMeasurementInput},
		},
	}
}

func TestSessionCatalogEagerCompactionOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		goal    bool
		outcome string
	}{
		{"completed-group/success", false, "success"},
		{"completed-group/failure", false, "failure"},
		{"completed-group/interrupt", false, "interrupt"},
		{"retained-goal/success", true, "success"},
		{"retained-goal/interrupt", true, "interrupt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testCatalogCompaction(t, tc.goal, false, tc.outcome)
		})
	}
}

func TestSessionCatalogStandaloneCompactionAndMaintenance(t *testing.T) {
	for _, outcome := range []string{"success", "failure", "interrupt"} {
		t.Run(outcome, func(t *testing.T) {
			testCatalogCompaction(t, false, true, outcome)
		})
	}
}

func TestSessionCatalogStandaloneCompactionPreparationFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	f := newCatalogDeliveryFixture(t, nil)
	f.status(t, projectpb.SessionStatus_SESSION_STATUS_IDLE)
	agentsPath := filepath.Join(f.workspace, "AGENTS.md")
	h := f.startWith(t, ctx, func(ctx context.Context, engine *runtime.Engine) error {
		// A fresh Runtime has not yet prepared its base meta context.
		// Introduce a real read failure after opening the Runtime.
		if err := os.Mkdir(agentsPath, 0o700); err != nil {
			return err
		}
		if !engine.WorkflowContinuationCompactionRequired() {
			return errors.New("fresh Session does not require continuation compaction")
		}
		return engine.CompactContextForWorkflowContinuation(ctx)
	})
	err := h.Wait(ctx)
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Path != agentsPath || pathErr.Op != "read" {
		t.Fatalf("standalone compaction did not fail while reading base context: %v", err)
	}
	f.status(t, projectpb.SessionStatus_SESSION_STATUS_ERROR)
	f.retire(t, ctx)
	f.status(t, projectpb.SessionStatus_SESSION_STATUS_ERROR)
}

func TestSessionCatalogRejectedCompactionPreservesOutcome(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		name := "idle"
		want := projectpb.SessionStatus_SESSION_STATUS_IDLE
		if interrupt {
			name = "stopped"
			want = projectpb.SessionStatus_SESSION_STATUS_STOPPED
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			first, entered, release := catalogDeliveryBarrier(nil)
			f := newCatalogDeliveryFixture(t, nil, first)
			defer release()
			if interrupt {
				h := f.start(t, ctx)
				requireCatalogProviderEntry(t, ctx, h, entered)
				waiter := f.capture(t, ctx)
				f.interrupt(t, ctx)
				requireCatalogDeliveryRun(t, waiter, runtime.RunStatusInterrupted)
				if err := h.Wait(ctx); !errors.Is(err, context.Canceled) {
					t.Fatalf("initial execution result: %v", err)
				}
			}
			f.status(t, want)
			h := f.startWith(t, ctx, func(ctx context.Context, engine *runtime.Engine) error {
				return engine.CompactContextAdmissionWithAcceptance(ctx, runtimeinput.ManualCompactionAdmission{}, nil)
			})
			if err := h.Wait(ctx); !errors.Is(err, runtime.ErrManualCompactionTooSoon) {
				t.Fatalf("manual compaction admission: %v; want too-soon rejection", err)
			}
			f.status(t, want)
			f.retire(t, ctx)
			f.status(t, want)
		})
	}
}

func TestSessionCatalogRetainedGoalBetweenSteps(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		name := "continuation"
		if interrupt {
			name = "interrupt"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			first, firstStarted, firstRelease := catalogDeliveryBarrier(nil)
			next, nextStarted, nextRelease := catalogDeliveryBarrier(nil)
			gap := testsetup.NewStartBarrier()
			var armed atomic.Bool
			var f *catalogDeliveryFixture
			f = newCatalogDeliveryFixture(t, func(event runtime.Event) {
				if !armed.Load() || event.Kind != runtime.EventRuntimeActivityChanged {
					return
				}
				view, resident := f.registry.RuntimeMainViewSnapshot(f.id.String())
				if resident && view.GetActivity().GetActiveStep() == nil && armed.CompareAndSwap(true, false) {
					// OnEvent runs after the Registry feed. The finalized Step
					// has released its boundary, but the Goal loop cannot
					// proceed to its next Step until this callback returns.
					_ = gap.ArriveAndWait(ctx)
				}
			}, first, next)
			defer firstRelease()
			defer nextRelease()
			defer gap.Unblock()
			h := f.startWith(t, ctx, func(ctx context.Context, engine *runtime.Engine) error {
				if _, err := engine.ApplyGoal(ctx, runtime.CurrentGoalSet{Objective: "finish work", Actor: session.GoalActorUser}, runtime.GoalStartOrContinue); err != nil {
					return err
				}
				return engine.WaitForGoalLoop(ctx)
			})
			requireCatalogProviderEntry(t, ctx, h, firstStarted)
			original := f.capture(t, ctx)
			var firstStep runtimeids.StepID
			if err := f.authority.WithCurrentRuntime(ctx, f.id, func(_ context.Context, engine *runtime.Engine) error {
				active := engine.ActiveStepSnapshot()
				if active == nil || active.ActiveKind != runtime.ActiveKindGoalLoop {
					return errors.New("first generation did not belong to a Goal Step")
				}
				var err error
				firstStep, err = runtimeids.ParseStepID(active.StepID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			armed.Store(true)
			firstRelease()
			if !catalogDeliveryWait(t, gap.Entered(), "finalized Goal Step before continuation") {
				t.FailNow()
			}
			var held *runtime.LiveRunWaitHandle
			if err := f.authority.WithCurrentRuntime(ctx, f.id, func(ctx context.Context, engine *runtime.Engine) error {
				if active := engine.ActiveStepSnapshot(); active != nil || !engine.GoalLoopRunning() {
					return errors.New("barrier did not hold a live Goal continuation without an active Step")
				}
				var err error
				held, err = engine.CaptureActiveRunResult()
				return err
			}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-nextStarted:
				t.Fatal("next Goal Step reached its provider before the gap was observed")
			default:
			}
			f.status(t, projectpb.SessionStatus_SESSION_STATUS_WORKING)
			if interrupt {
				f.interrupt(t, ctx)
				before := requireCatalogDeliveryRun(t, original, runtime.RunStatusInterrupted)
				during := requireCatalogDeliveryRun(t, held, runtime.RunStatusInterrupted)
				if before.GroupID != during.GroupID || before.StepID != firstStep || during.StepID != firstStep {
					t.Fatal("Stop did not interrupt the same retained Live Run group in the gap")
				}
				f.status(t, projectpb.SessionStatus_SESSION_STATUS_STOPPED)
				return
			}
			gap.Unblock()
			if !catalogDeliveryWait(t, nextStarted, "continued Goal provider entry") {
				t.FailNow()
			}
			continued := f.capture(t, ctx)
			if err := f.authority.WithCurrentRuntime(ctx, f.id, func(ctx context.Context, engine *runtime.Engine) error {
				_, err := engine.ApplyGoal(ctx, runtime.CurrentGoalStatus{Status: session.GoalStatusComplete, Actor: session.GoalActorUser}, runtime.GoalPreserveRuntime)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			nextRelease()
			if err := h.Wait(ctx); err != nil {
				t.Fatal(err)
			}
			results := make([]runtime.LiveRunResult, 0, 3)
			for _, waiter := range []*runtime.LiveRunWaitHandle{original, held, continued} {
				result, err := waiter.Wait(t.Context())
				if result.Status != runtime.RunStatusCompleted || (err != nil && !errors.Is(err, runtime.ErrLiveRunNoFinalAnswer)) {
					t.Fatalf("continued Goal Live Run = %+v, %v; want completion", result, err)
				}
				results = append(results, result)
			}
			for _, result := range results {
				if result.GroupID != results[0].GroupID || result.StepID != results[0].StepID || result.StepID == firstStep {
					t.Fatal("continuation did not complete the same Live Run in its next Step")
				}
			}
			f.status(t, projectpb.SessionStatus_SESSION_STATUS_IDLE)
		})
	}
}

func testCatalogCompaction(t *testing.T, retainedGoal, manual bool, outcome string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	root, workspace := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte(`
model = "gpt-6-sol"
model_context_window = 400000
compaction_mode = "native"
[reviewer]
frequency = "off"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(workspace, workspace, config.LoadOptions{ConfigRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	provider := &catalogCompactionClient{generations: make(chan catalogGeneration), compactions: make(chan catalogCompaction)}
	app := newCoreTestAppWithOptions(t, cfg, auth.EmptyState(), Options{
		RuntimeClientFactory: func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
			return provider, nil
		},
	})
	binding := testsetup.ProjectForWorkspace(t, app.MetadataStore(), workspace)
	target := newChatCommandTarget(t, app, binding.ProjectID, binding.WorkspaceID)
	target.GetNewChat().InitialSettings.AutoCompactionEnabled = new(true)
	var rawID string
	if retainedGoal {
		result, err := app.ChatMutationClient().SetGoal(ctx, &runtimepb.GoalSetRequest{
			Target: target, Objective: "finish work", Actor: "user",
			ExecutionPolicy: runtimepb.GoalExecutionPolicy_GOAL_EXECUTION_POLICY_START_OR_CONTINUE,
		})
		if err != nil || result.GetMutation() == nil {
			t.Fatalf("set Goal: %v, %v", result, err)
		}
		rawID = result.Session.SessionId
	} else {
		result, err := app.ChatMutationClient().Steer(ctx, &chatpb.SteerRequest{
			Target: target, QueueItemId: runtimeids.NewQueueItemID().String(),
			Activation: &chatpb.Activation{Input: &chatpb.Activation_Text{Text: "complete work"}},
		})
		if err != nil || result.GetAccepted() == nil {
			t.Fatalf("start user turn: %v, %v", result, err)
		}
		rawID = result.Session.SessionId
	}
	id, err := runtimeids.ParseSessionID(rawID)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus := func(want projectpb.SessionStatus) {
		t.Helper()
		requireCatalogSessionStatus(t, app, binding.ProjectID, rawID, projectpb.SessionCategory_SESSION_CATEGORY_MAIN, want)
	}
	awaitGeneration := func() catalogGeneration {
		t.Helper()
		select {
		case call := <-provider.generations:
			return call
		case <-ctx.Done():
			t.Fatal("actual generation did not reach provider")
			return catalogGeneration{}
		}
	}
	first := awaitGeneration()
	assertStatus(projectpb.SessionStatus_SESSION_STATUS_WORKING)
	authority := app.runtimeAuthority
	var handle *runtime.LiveRunWaitHandle
	if err := authority.WithCurrentRuntime(ctx, id, func(ctx context.Context, engine *runtime.Engine) error {
		var captureErr error
		handle, captureErr = engine.CaptureActiveRunResult()
		return captureErr
	}); err != nil {
		t.Fatal(err)
	}
	type terminalResult struct {
		result runtime.LiveRunResult
		err    error
	}
	waitForResult := func(handle *runtime.LiveRunWaitHandle) <-chan terminalResult {
		finished := make(chan terminalResult, 1)
		go func() {
			result, err := handle.Wait(t.Context())
			finished <- terminalResult{result: result, err: err}
		}()
		return finished
	}
	finished := waitForResult(handle)
	awaitTerminal := func(completed <-chan terminalResult, want runtime.RunStatus) runtime.LiveRunResult {
		t.Helper()
		select {
		case terminal := <-completed:
			if terminal.result.Status != want {
				t.Fatalf("Live Run group terminal = %v, %v; want %v", terminal.result.Status, terminal.err, want)
			}
			if want == runtime.RunStatusCompleted {
				if retainedGoal {
					if terminal.err != nil && !errors.Is(terminal.err, runtime.ErrLiveRunNoFinalAnswer) {
						t.Fatal(terminal.err)
					}
				} else if terminal.err != nil || terminal.result.ResultKind != runtime.LiveRunResultAssistantFinalAnswer {
					t.Fatalf("user Live Run did not complete with a successful final answer: %v, %v", terminal.result.ResultKind, terminal.err)
				}
			}
			return terminal.result
		case <-ctx.Done():
			t.Fatal("Live Run group's terminal result did not arrive")
			return runtime.LiveRunResult{}
		}
	}
	tokens := 390_000
	if manual {
		tokens = 2_000
	}
	first.reply <- catalogFinalResponse(tokens)
	if manual {
		awaitTerminal(finished, runtime.RunStatusCompleted)
		assertStatus(projectpb.SessionStatus_SESSION_STATUS_IDLE)
		accepted, err := app.ChatMutationClient().Compact(ctx, &chatpb.CompactRequest{
			Target: chatCommandTarget(rawID), Invocation: &chatpb.CompactionInvocation{Token: "/compact"},
		})
		if err != nil || accepted.GetAccepted() == nil {
			t.Fatalf("eligible standalone compaction not accepted: %v, %v", accepted, err)
		}
	}
	var compact catalogCompaction
	select {
	case compact = <-provider.compactions:
	case <-ctx.Done():
		t.Fatal("compaction did not reach provider after eligible final answer")
	}
	if !retainedGoal && !manual {
		// The originating user run is complete even though Eager has started.
		awaitTerminal(finished, runtime.RunStatusCompleted)
	}
	var retainedDuringCompaction <-chan terminalResult
	if retainedGoal {
		var held *runtime.LiveRunWaitHandle
		if err := authority.WithCurrentRuntime(ctx, id, func(ctx context.Context, engine *runtime.Engine) error {
			var captureErr error
			held, captureErr = engine.CaptureActiveRunResult()
			return captureErr
		}); err != nil {
			t.Fatalf("Goal group was not retained during Eager: %v", err)
		}
		retainedDuringCompaction = waitForResult(held)
	}
	assertStatus(projectpb.SessionStatus_SESSION_STATUS_COMPACTING)
	switch outcome {
	case "success":
		compact.reply <- nil
	case "failure":
		compact.reply <- llm.ErrInvalidRequest
	case "interrupt":
		stopped, err := app.RuntimeLiveControlClient().LiveStop(ctx, &runtimepb.LiveStopRequest{SessionId: protoapi.SessionSelectorToProto(id)})
		if err != nil || stopped.GetStatus() != runtimepb.LiveStopStatus_RUNTIME_LIVE_STOP_STATUS_STOPPED {
			t.Fatalf("stop actual compaction: %v, %v", stopped, err)
		}
		select {
		case <-compact.ctx.Done():
		case <-ctx.Done():
			t.Fatal("Stop did not reach actual compactor")
		}
	}
	want := projectpb.SessionStatus_SESSION_STATUS_IDLE
	if manual {
		if outcome == "failure" {
			want = projectpb.SessionStatus_SESSION_STATUS_ERROR
		} else if outcome == "interrupt" {
			want = projectpb.SessionStatus_SESSION_STATUS_STOPPED
		}
	}
	if retainedGoal {
		if outcome == "interrupt" {
			firstResult := awaitTerminal(finished, runtime.RunStatusInterrupted)
			heldResult := awaitTerminal(retainedDuringCompaction, runtime.RunStatusInterrupted)
			if firstResult.GroupID != heldResult.GroupID || firstResult.StepID != heldResult.StepID {
				t.Fatal("interrupted group changed during Eager")
			}
			want = projectpb.SessionStatus_SESSION_STATUS_STOPPED
		} else {
			next := awaitGeneration()
			assertStatus(projectpb.SessionStatus_SESSION_STATUS_WORKING)
			var continuing *runtime.LiveRunWaitHandle
			var terminalStep runtimeids.StepID
			if err := authority.WithCurrentRuntime(ctx, id, func(ctx context.Context, engine *runtime.Engine) error {
				active := engine.ActiveRun()
				if active == nil || active.ActiveKind != runtime.ActiveKindGoalLoop {
					return errors.New("next provider request did not belong to a Goal Step")
				}
				var err error
				terminalStep, err = runtimeids.ParseStepID(active.StepID)
				if err != nil {
					return err
				}
				continuing, err = engine.CaptureActiveRunResult()
				return err
			}); err != nil {
				t.Fatal(err)
			}
			nextFinished := waitForResult(continuing)
			if _, err := app.RuntimeControlClient().CompleteGoal(ctx, &runtimepb.GoalMutationRequest{
				SessionId: protoapi.SessionSelectorToProto(id), Actor: "user",
			}); err != nil {
				t.Fatal(err)
			}
			next.reply <- catalogFinalResponse(1_000)
			firstResult := awaitTerminal(finished, runtime.RunStatusCompleted)
			heldResult := awaitTerminal(retainedDuringCompaction, runtime.RunStatusCompleted)
			nextResult := awaitTerminal(nextFinished, runtime.RunStatusCompleted)
			if firstResult.GroupID != heldResult.GroupID || firstResult.GroupID != nextResult.GroupID ||
				firstResult.StepID != terminalStep || heldResult.StepID != terminalStep || nextResult.StepID != terminalStep {
				t.Fatal("Goal continuation did not preserve the same Live Run through its terminal Step")
			}
		}
	}
	// Maintenance is scheduled by the actual Authority and must run against
	// a resident Runtime. The callback is a positive barrier for the separate
	// maintenance Step, after compaction and before resource retirement.
	assertCatalogStatusThroughMaintenance(t, app, binding.ProjectID, rawID, want)
	assertStatus(want)
	if manual && outcome == "success" {
		// The successful compaction is still awaiting its next generation.
		// A second accepted manual compaction short-circuits at that boundary.
		accepted, err := app.ChatMutationClient().Compact(ctx, &chatpb.CompactRequest{
			Target: chatCommandTarget(rawID), Invocation: &chatpb.CompactionInvocation{Token: "/compact"},
		})
		if err != nil || accepted.GetAccepted() == nil {
			t.Fatalf("pending generation compaction no-op not accepted: %v, %v", accepted, err)
		}
	}
	// Retirement is itself guarded by the real owner's outstanding work.
	testsetup.RequireUntil(t, time.Now().Add(10*time.Second), time.Millisecond, func() bool {
		retired, err := authority.RetireIdleRuntime(ctx, rawID)
		if err != nil {
			t.Fatal(err)
		}
		return retired
	}, "compaction did not finish and allow Runtime retirement")
	assertStatus(want)
}
