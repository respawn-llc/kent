package runtime

import (
	"context"
	"strings"
	"testing"

	"core/server/llm"
	"core/server/metadata"
	"core/server/tools"
	"core/shared/runtimeids"
	"core/shared/textutil"
)

type continuationTokenEstimator struct {
	summaryTokens   int
	shellTokens     int
	isShellReminder func(llm.ResponseItem) bool
}

type continuationProjectWorkspaceContextReader func(
	context.Context,
	string,
) (metadata.SessionProjectWorkspaceContext, error)

func (reader continuationProjectWorkspaceContextReader) ReadSessionProjectWorkspaceContext(
	ctx context.Context,
	sessionID string,
) (metadata.SessionProjectWorkspaceContext, error) {
	return reader(ctx, sessionID)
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
		summaryTokens:   1_320,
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
	var steerAdmissions int
	reader := continuationProjectWorkspaceContextReader(func(ctx context.Context, _ string) (metadata.SessionProjectWorkspaceContext, error) {
		steerAdmissions++
		if _, steerErr := engine.QueueAgentSteer(ctx, NewAgentSteer(
			runtimeids.SessionIdentity{ID: runtimeids.NewSessionID()},
			"include this direction",
		), nil); steerErr != nil {
			t.Errorf("queue Steer during generation preparation: %v", steerErr)
		}
		return metadata.SessionProjectWorkspaceContext{
			ProjectName:    "Runtime test project",
			WorkspaceCount: 1,
		}, nil
	})
	engine = mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
		Model:                         "gpt-6-sol",
		TokenEstimator:                estimator,
		BackgroundShellManager:        shells.manager,
		ProjectWorkspaceContextReader: reader,
		ContextWindowTokens:           2_000,
		AutoCompactTokenLimit:         1_400,
		MaxTokens:                     100,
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

	var result stepLoopResult
	err := engine.stepLifecycle.Run(t.Context(), exclusiveStepOptions{
		EmitRunState: true,
		ActiveKind:   ActiveKindUserTurn,
	}, func(ctx context.Context, stepID string) error {
		if compactErr := engine.autoCompactIfNeeded(ctx, stepID); compactErr != nil {
			return compactErr
		}
		savedEstimate := engine.ContextUsage().UsedTokens + engine.cfg.MaxTokens
		if savedEstimate < engine.cfg.AutoCompactTokenLimit {
			t.Errorf("saved output estimate with reservation = %d, below automatic threshold %d",
				savedEstimate, engine.cfg.AutoCompactTokenLimit)
		}
		var runErr error
		result, runErr = engine.runAgentTurn(ctx, stepID, nil, nil)
		return runErr
	})
	if err != nil {
		t.Fatalf("run near-limit continuation: %v", err)
	}
	if result.FinalAnswer == nil || messageContent(*result.FinalAnswer) != "done" {
		t.Fatalf("assistant response = %+v, want done", result.FinalAnswer)
	}
	if !checkedDispatch || steerAdmissions != 1 || len(client.compactionCalls) != 1 || len(client.calls) != 1 || engine.CompactionCount() != 1 {
		t.Fatalf("dispatch checked=%t compactions=%d requests=%d compaction count=%d, want true/one/one/one",
			checkedDispatch, len(client.compactionCalls), len(client.calls), engine.CompactionCount())
	}
}
