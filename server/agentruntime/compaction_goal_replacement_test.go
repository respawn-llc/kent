package runtime

import (
	"context"
	"testing"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/server/workflowruntime"
	"core/shared/runtimeids"
	"core/shared/textutil"
)

func TestCompactionOmitsActiveGoalContinuationWhenGoalIsNotActive(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	client := &fakeCompactionClient{compactionResponses: []llm.CompactionResponse{
		remoteCompactionReplacement(1_000, 100, 200_000),
		remoteCompactionReplacement(1_000, 100, 200_000),
		remoteCompactionReplacement(1_000, 100, 200_000),
		remoteCompactionReplacement(1_000, 100, 200_000),
	}}
	engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})

	t.Run("inactive goal transition sequence", func(t *testing.T) {
		t.Run("absent", func(t *testing.T) {
			assertInactiveGoalCompaction(t, engine, "absent")
		})
		if _, err := engine.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "goal", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
			t.Fatalf("set goal: %v", err)
		}
		t.Run("paused", func(t *testing.T) {
			if _, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusPaused, Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
				t.Fatalf("pause goal: %v", err)
			}
			assertInactiveGoalCompaction(t, engine, "paused")
		})
		t.Run("complete", func(t *testing.T) {
			if _, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusComplete, Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
				t.Fatalf("complete goal: %v", err)
			}
			assertInactiveGoalCompaction(t, engine, "complete")
		})
		t.Run("cleared", func(t *testing.T) {
			if _, err := engine.ApplyGoal(t.Context(), CurrentGoalClear{Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
				t.Fatalf("clear goal: %v", err)
			}
			assertInactiveGoalCompaction(t, engine, "cleared")
		})
	})

	t.Run("workflow", func(t *testing.T) {
		workflowClient := &fakeCompactionClient{compactionResponses: []llm.CompactionResponse{
			remoteCompactionReplacement(1_000, 100, 200_000),
		}}
		workflowEngine := mustNewWorkflowTestEngine(
			t,
			mustCreateTestSession(t),
			workflowClient,
			&workflowruntime.CurrentNodeExecutionConfig{
				PromptContract: workflowruntime.PromptContract{
					CompletionMode: workflowruntime.CompletionModeTool,
				},
				ScopeID:    runtimeids.NewExecutionScopeID(),
				Controller: &externallyCompletedWorkflowController{},
			},
			Config{Model: "gpt-6-sol"},
		)
		if _, err := workflowEngine.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "goal", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
			t.Fatalf("set workflow goal: %v", err)
		}
		assertInactiveGoalCompaction(t, workflowEngine, "workflow")
	})
}

func assertInactiveGoalCompaction(t *testing.T, engine *Engine, name string) {
	t.Helper()
	stepID, finish := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer finish()
	if err := seedMessages(engine, &stepID, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("input " + name)}); err != nil {
		t.Fatalf("persist compaction input: %v", err)
	}
	_, receipt, err := engine.compactNow(
		context.Background(),
		stepID,
		compactionModeManual,
		compactionInstructionsInput{},
		llm.RetryOrdinary,
	)
	if err != nil || !receipt.Committed {
		t.Fatalf("compact inactive goal context: receipt=%+v error=%v", receipt, err)
	}
	request, err := engine.buildActiveTurnDispatchRequest(t.Context(), stepID, nil, true)
	if err != nil {
		t.Fatalf("dispatch inactive goal context: %v", err)
	}
	for _, item := range request.Items {
		if item.Type == llm.ResponseItemTypeMessage &&
			item.MessageType != nil &&
			*item.MessageType == llm.MessageTypeActiveGoalContinuation {
			t.Fatalf("inactive-goal replacement retained continuation: %+v", item)
		}
	}
}
