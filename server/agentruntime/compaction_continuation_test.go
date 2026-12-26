package runtime

import (
	"errors"
	"strings"
	"testing"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/toolspec"
)

type continuationTokenEstimator struct {
	summaryTokens   int
	shellTokens     int
	isShellReminder func(llm.ResponseItem) bool
}

func (estimator continuationTokenEstimator) EstimateText(string) int { return 0 }

func (estimator continuationTokenEstimator) EstimateImageBytes(llm.ImageEstimateInput) int { return 0 }

func (estimator continuationTokenEstimator) EstimateItem(item llm.ResponseItem) int {
	if item.Type == llm.ResponseItemTypeCompaction {
		return estimator.summaryTokens
	}
	if estimator.isShellReminder(item) {
		return estimator.shellTokens
	}
	if item.Type == llm.ResponseItemTypeMessage &&
		item.Role != nil &&
		*item.Role == llm.RoleAssistant &&
		item.Content != nil &&
		*item.Content == "prior large context" {
		return 1_500
	}
	return 10
}

func TestAutomaticCompactionDispatchesNearLimitContinuationWithRunningShell(t *testing.T) {
	t.Parallel()

	const displayCommand = "continuation regression shell"
	store := mustCreateFileTestSession(t)
	shells := newBackgroundShellTestFixture(t)
	shell := shells.start(
		t, store.Meta().SessionID, store.Meta().WorkspaceRoot, displayCommand, true,
		"/bin/sh", "-c", "read line",
	)

	isShellReminder := func(item llm.ResponseItem) bool {
		if item.Type != llm.ResponseItemTypeMessage ||
			item.Role == nil ||
			*item.Role != llm.RoleDeveloper ||
			item.MessageType != nil ||
			item.Content == nil {
			return false
		}
		for _, token := range strings.Fields(*item.Content) {
			if strings.TrimSuffix(token, ":") == shell.SessionID {
				return true
			}
		}
		return false
	}
	estimator := continuationTokenEstimator{
		summaryTokens:   1_250,
		shellTokens:     100,
		isShellReminder: isShellReminder,
	}
	compaction := llm.CompactionResponse{OutputItems: []llm.ResponseItem{{
		Type:             llm.ResponseItemTypeCompaction,
		ID:               textutil.Value("near-limit-compaction"),
		EncryptedContent: textutil.Value("near-limit-summary"),
	}}}
	client := &compactionCallbackClient{fakeCompactionClient: &fakeCompactionClient{
		responses: []llm.Response{{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done")},
		}},
		compactionResponses: []llm.CompactionResponse{compaction, compaction},
	}}
	var engine *Engine
	client.onCompact = func() {
		if _, steerErr := engine.QueueAgentSteer(t.Context(), NewAgentSteer(
			runtimeids.SessionIdentity{ID: runtimeids.NewSessionID()},
			"include this direction",
		), nil); steerErr != nil {
			t.Errorf("queue Steer during compaction: %v", steerErr)
		}
	}
	engine = mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
		Model:                  "gpt-6-sol",
		TokenEstimator:         estimator,
		BackgroundShellManager: shells.manager,
		ContextWindowTokens:    2_000,
		AutoCompactTokenLimit:  1_400,
		MaxTokens:              100,
	})
	if err := seedActiveMessages(t, engine, steeringMessageEventNone,
		llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("prior large context")},
		llm.Message{Role: llm.RoleUser, Content: textutil.Value("continue")},
	); err != nil {
		t.Fatalf("seed context for automatic compaction: %v", err)
	}

	var checkedDispatch bool
	client.onGenerate = func(request llm.Request) {
		checkedDispatch = true
		requestEstimate := llm.EstimateItemsTokens(estimator, request.Items)
		contextEstimate := engine.ContextUsage().UsedTokens
		if contextEstimate != requestEstimate {
			t.Errorf("context estimate = %d, model-visible history estimate = %d", contextEstimate, requestEstimate)
		}
		reservedEstimate := requestEstimate + engine.cfg.MaxTokens
		if reservedEstimate < engine.cfg.AutoCompactTokenLimit {
			t.Errorf("continuation estimate with output reservation = %d, below automatic threshold %d",
				reservedEstimate, engine.cfg.AutoCompactTokenLimit)
		}
		if reservedEstimate > int(engine.contextPolicy.ContextWindowTokens) {
			t.Errorf("continuation estimate with output reservation = %d, exceeds context window %d",
				reservedEstimate, engine.contextPolicy.ContextWindowTokens)
		}

		reminders := 0
		reminderTokens := 0
		steers := 0
		for _, item := range request.Items {
			if isShellReminder(item) {
				reminders++
				reminderTokens += estimator.EstimateItem(item)
			}
			if item.MessageType != nil && *item.MessageType == llm.MessageTypeAgentSteer {
				steers++
			}
		}
		if reminders != 1 || reminderTokens <= 0 {
			t.Errorf("running-shell reminders = %d with %d estimated tokens, want one reminder with a positive estimate", reminders, reminderTokens)
		}
		if steers != 1 {
			t.Errorf("request contains %d Steer messages, want one", steers)
		}
	}

	result, err := engine.SubmitUserMessage(t.Context(), "continue after compaction")
	if err != nil {
		t.Fatalf("run near-limit continuation: %v", err)
	}
	if messageContent(result) != "done" {
		t.Fatalf("assistant response = %q, want done", messageContent(result))
	}
	if !checkedDispatch || len(client.compactionCalls) != 1 || len(client.calls) != 1 || engine.CompactionCount() != 1 {
		t.Fatalf("dispatch checked=%t compactions=%d requests=%d compaction count=%d, want true/one/one/one",
			checkedDispatch, len(client.compactionCalls), len(client.calls), engine.CompactionCount())
	}
}

func TestAutomaticCompactionRechecksAskQuestionAfterGoalStartsDuringPreparation(t *testing.T) {
	t.Parallel()

	store := mustCreateFileTestSession(t)
	estimator := continuationTokenEstimator{
		summaryTokens: 1_250,
		isShellReminder: func(llm.ResponseItem) bool {
			return false
		},
	}
	compaction := llm.CompactionResponse{OutputItems: []llm.ResponseItem{{
		Type:             llm.ResponseItemTypeCompaction,
		ID:               textutil.Value("goal-during-compaction"),
		EncryptedContent: textutil.Value("near-limit-summary"),
	}}}
	client := &compactionCallbackClient{fakeCompactionClient: &fakeCompactionClient{
		responses: []llm.Response{{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("must not dispatch")},
		}},
		compactionResponses: []llm.CompactionResponse{compaction, compaction},
	}}
	var engine *Engine
	client.onCompact = func() {
		if _, goalErr := engine.SetGoal(t.Context(), "continue the task", session.GoalActorUser); goalErr != nil {
			t.Errorf("set active Goal during compaction: %v", goalErr)
		}
	}
	engine = mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{
		Model:                 "gpt-6-sol",
		TokenEstimator:        estimator,
		EnabledTools:          []toolspec.ID{toolspec.ToolExecCommand},
		ContextWindowTokens:   2_000,
		AutoCompactTokenLimit: 1_400,
		MaxTokens:             100,
	})
	if err := seedActiveMessages(t, engine, steeringMessageEventNone,
		llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("prior large context")},
		llm.Message{Role: llm.RoleUser, Content: textutil.Value("continue")},
	); err != nil {
		t.Fatalf("seed context for automatic compaction: %v", err)
	}

	_, err := engine.SubmitUserMessage(t.Context(), "continue after compaction")
	if !errors.Is(err, ErrGoalRequiresAskQuestion) {
		t.Fatalf("submit continuation error = %v, want ErrGoalRequiresAskQuestion", err)
	}
	if goal := engine.Goal(); goal == nil || goal.Status != session.GoalStatusActive {
		t.Fatalf("Goal after compaction preparation = %+v, want active", goal)
	}
	if len(client.compactionCalls) != 1 || len(client.calls) != 0 {
		t.Fatalf("compactions=%d model requests=%d, want one compaction and no model request",
			len(client.compactionCalls), len(client.calls))
	}
}
