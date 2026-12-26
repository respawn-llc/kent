package runtime

import (
	"context"
	"testing"

	"core/prompts"
	"core/server/llm"
	"core/server/tools"
	"core/shared/clientui"
	"core/shared/runtimeids"
	"core/shared/textutil"
)

type continuationEstimateClient struct {
	*fakeCompactionClient
	beforeCompact  func()
	beforeGenerate func(llm.Request)
}

func (client *continuationEstimateClient) Compact(
	ctx context.Context,
	request llm.CompactionRequest,
) (llm.CompactionResponse, error) {
	if client.beforeCompact != nil {
		client.beforeCompact()
	}
	return client.fakeCompactionClient.Compact(ctx, request)
}

func (client *continuationEstimateClient) Generate(
	ctx context.Context,
	request llm.Request,
	callbacks llm.StreamCallbacks,
) (llm.Response, error) {
	if client.beforeGenerate != nil {
		client.beforeGenerate(request)
	}
	return client.fakeCompactionClient.Generate(ctx, request, callbacks)
}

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

	expectedShellReminder := prompts.RenderCompactionRunningShellsReminder(
		shell.SessionID + ": `" + displayCommand + "`",
	)
	isShellReminder := func(item llm.ResponseItem) bool {
		if item.Type != llm.ResponseItemTypeMessage ||
			item.Role == nil ||
			*item.Role != llm.RoleDeveloper ||
			item.MessageType != nil ||
			item.CompactContent == nil ||
			*item.CompactContent != clientui.RunningShellsCompactLabel ||
			item.Content == nil ||
			*item.Content != expectedShellReminder {
			return false
		}
		return true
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
	client := &continuationEstimateClient{fakeCompactionClient: &fakeCompactionClient{
		responses: []llm.Response{{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done")},
		}},
		compactionResponses: []llm.CompactionResponse{compaction, compaction},
	}}
	engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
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

	var queuedSteer bool
	client.beforeCompact = func() {
		if queuedSteer {
			return
		}
		queuedSteer = true
		_, steerErr := engine.QueueAgentSteer(t.Context(), NewAgentSteer(
			runtimeids.SessionIdentity{ID: runtimeids.NewSessionID()},
			"include this direction",
		), nil)
		if steerErr != nil {
			t.Errorf("queue Steer during automatic compaction: %v", steerErr)
		}
	}

	var checkedDispatch bool
	client.beforeGenerate = func(request llm.Request) {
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
		t.Fatalf("submit continuation: %v", err)
	}
	if messageContent(result) != "done" {
		t.Fatalf("assistant response = %q, want done", messageContent(result))
	}
	if !checkedDispatch || !queuedSteer || len(client.compactionCalls) != 1 || len(client.calls) != 1 || engine.CompactionCount() != 1 {
		t.Fatalf("dispatch checked=%t compactions=%d requests=%d compaction count=%d, want true/one/one/one",
			checkedDispatch, len(client.compactionCalls), len(client.calls), engine.CompactionCount())
	}
}
