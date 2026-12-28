package runtime

import (
	"context"
	"core/shared/runtimeids"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/config"
	"core/shared/llmerrors"
	"core/shared/textutil"
	"core/shared/toolspec"
)

func TestBuildReviewerTranscriptMessagesSummarizesViewImagePayloads(t *testing.T) {
	t.Parallel()
	messages := []llm.Message{
		{
			Role: llm.RoleAssistant,
			ToolCalls: []llm.ToolCall{{
				ID:    "call-view-image-1",
				Name:  string(toolspec.ToolViewImage),
				Input: []byte(`{"path":"docs/page.pdf"}`),
			}},
		},
		{
			Role:       llm.RoleTool,
			ToolCallID: (*runtimeids.ToolCallID)(textutil.Value("call-view-image-1")),
			Name:       textutil.Value(string(toolspec.ToolViewImage)),
			Content:    textutil.Value(`[{"type":"input_file","filename":"page.pdf","file_data":"data:application/pdf;base64,JVBERi0xLjQKJUVPRg=="}]`),
		},
	}

	_, _, got := reviewerInput(llm.ItemsFromMessages(messages))
	if len(got) != 2 {
		t.Fatalf("reviewer transcript messages = %d, want 2 (%+v)", len(got), got)
	}
	if !strings.Contains(messageContent(got[0]), "Tool call:") || !strings.Contains(messageContent(got[0]), "docs/page.pdf") {
		t.Fatalf("expected tool call entry with source path, got %q", messageContent(got[0]))
	}
	if !strings.Contains(messageContent(got[1]), "Tool result:") || !strings.Contains(messageContent(got[1]), "attached PDF: page.pdf") {
		t.Fatalf("expected summarized view_image tool result, got %q", messageContent(got[1]))
	}
	if strings.Contains(messageContent(got[1]), "base64") || strings.Contains(messageContent(got[1]), "data:application/pdf") {
		t.Fatalf("expected reviewer transcript to omit binary payloads, got %q", messageContent(got[1]))
	}
}

func TestExplicitReviewerSurfacesRemovedConnectionOnce(t *testing.T) {
	t.Parallel()
	removed := &llmerrors.ConnectionRemovedError{ID: "removed"}
	client := &fakeClient{errors: []error{&llm.AuthError{ConnectionID: &removed.ID, Err: removed}}}
	engine := mustNewTestEngine(t, mustCreateTestSession(t), &fakeClient{}, tools.NewRegistry(), Config{
		Model:    "gpt-6-sol",
		Reviewer: ReviewerConfig{Model: "gpt-6-sol", ConnectionID: &removed.ID},
	})
	_, err := runReviewerSuggestionsInActiveTestRun(t, t.Context(), engine, client)
	if !errors.Is(err, removed) || len(client.calls) != 1 {
		t.Fatalf("Reviewer calls = %d, failure = %v", len(client.calls), err)
	}
}

func TestInheritedReviewerReportsSelectionFailureForRemovedConnection(t *testing.T) {
	t.Parallel()
	selectionFailure := errors.New("no eligible replacement")
	engine := mustNewTestEngine(t, mustCreateTestSession(t), &fakeClient{}, tools.NewRegistry(), Config{
		Model:        "gpt-6-sol",
		ConnectionID: textutil.Value(config.ConnectionID("removed")),
		ResolveConnection: func(context.Context, ConnectionSelectionRequest) (*PreparedConnection, error) {
			return nil, selectionFailure
		},
		Reviewer: ReviewerConfig{
			Model: "gpt-6-sol", InheritsConnection: true,
			ConnectionClientFactory: func(config.ConnectionID) (llm.Client, error) {
				return nil, errors.New("removed credentials")
			},
		},
	})
	_, err := runReviewerSuggestionsInActiveTestRun(t, t.Context(), engine, &fakeClient{})
	if !errors.Is(err, selectionFailure) {
		t.Fatalf("Reviewer failure = %v, want Session selection error", err)
	}
}

func TestReviewerSuggestions_ReusesStableMetaForPromptCachePrefix(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	engineClient := &fakeClient{caps: llm.ProviderCapabilities{ProviderID: "openai-compatible", SupportsResponsesAPI: true}}
	reviewerClient := &fakeClient{
		caps: llm.ProviderCapabilities{ProviderID: "openai-compatible", SupportsResponsesAPI: true, SupportsPromptCacheKey: true},
		responses: []llm.Response{
			{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value(`{"suggestions":[]}`)}, Usage: llm.Usage{InputTokens: textutil.Value(10), ContextUsage: &llm.ContextUsage{Tokens: 10, MeasurementPoint: llm.ContextMeasurementInput}}},
			{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value(`{"suggestions":[]}`)}, Usage: llm.Usage{InputTokens: textutil.Value(10), ContextUsage: &llm.ContextUsage{Tokens: 10, MeasurementPoint: llm.ContextMeasurementInput}}},
		},
	}
	eng := mustNewTestEngine(t, store, engineClient, tools.NewRegistry(), Config{Model: "gpt-6-sol", Reviewer: ReviewerConfig{Model: "gpt-6-sol"}})

	if _, err := runReviewerSuggestionsInActiveTestRun(t, context.Background(), eng, reviewerClient); err != nil {
		t.Fatalf("first reviewer suggestions: %v", err)
	}
	if store.ContextFacts().LastAgentActivityAt == nil {
		t.Fatal("successful Session-owned model request has no activity")
	}
	if _, err := runReviewerSuggestionsInActiveTestRun(t, context.Background(), eng, reviewerClient); err != nil {
		t.Fatalf("second reviewer suggestions: %v", err)
	}

	if len(reviewerClient.calls) != 2 {
		t.Fatalf("reviewer client calls = %d, want 2", len(reviewerClient.calls))
	}
	firstMessages := requestMessages(reviewerClient.calls[0])
	secondMessages := requestMessages(reviewerClient.calls[1])
	if !hasReviewerMessagePrefix(secondMessages, firstMessages) {
		t.Fatalf("expected second reviewer request to reuse first as prefix\nfirst=%+v\nsecond=%+v", firstMessages, secondMessages)
	}
	if warnings := persistedCacheWarnings(t, store); len(warnings) != 0 {
		t.Fatalf("expected stable reviewer prompt cache lineage, got warnings %+v", warnings)
	}
}

func TestBuildReviewerRequestUsesReviewerModelCapabilities(t *testing.T) {
	t.Parallel()
	for _, authored := range []bool{false, true} {
		t.Run(map[bool]string{false: "omitted Grok effort", true: "authored empty Grok effort"}[authored], func(t *testing.T) {
			root, workspace := t.TempDir(), t.TempDir()
			source := "connection = \"grok\"\n[connections.grok]\nprotocol = \"grok-cli-proxy\"\n"
			if authored {
				source += "[reviewer]\nthinking_level = \"\"\n"
			}
			if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte(source), 0o600); err != nil {
				t.Fatal(err)
			}
			app, err := config.Load(workspace, workspace, config.LoadOptions{ConfigRoot: root})
			if err != nil {
				t.Fatal(err)
			}
			settings := app.Settings
			if err := llm.ApplyConnectionModelDefaults(&settings, app.Source.Sources); err != nil {
				t.Fatal(err)
			}
			engine := mustNewTestEngine(t, mustCreateTestSession(t), &fakeClient{}, tools.NewRegistry(), Config{
				Model: settings.Model, ThinkingLevel: settings.ThinkingLevel,
				Reviewer: ReviewerConfig{Model: settings.Reviewer.Model, ThinkingLevel: settings.Reviewer.ThinkingLevel},
			})
			request, err := engine.buildReviewerRequest(t.Context())
			if authored {
				if !errors.Is(err, llm.ErrInvalidRequest) {
					t.Fatalf("authored disabled effort %q accepted: %v", request.ReasoningEffort, err)
				}
			} else if err != nil || request.ReasoningEffort != "high" {
				t.Fatalf("omitted Supervisor effort = %q, %v", request.ReasoningEffort, err)
			}
		})
	}
	store := mustCreateTestSession(t)
	eng := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{
		Model: "gpt-6-sol",
		Reviewer: ReviewerConfig{
			Model: "local-reviewer",
			ModelCapabilities: session.LockedModelCapabilities{
				SupportsReasoningEffort: true,
			},
		},
	})

	req, err := eng.buildReviewerRequest(context.Background())
	if err != nil {
		t.Fatalf("build reviewer request: %v", err)
	}
	if !req.SupportsReasoningEffort {
		t.Fatal("expected reviewer request to use reviewer model capability override")
	}
}

func TestBuildReviewerRequestPreservesTranscriptBytes(t *testing.T) {
	t.Parallel()
	seedContent := "review raw \x1b[31mansi\x1b[0m"
	store := mustCreateTestSession(t)
	eng := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{
		Model:    "gpt-6-sol",
		Reviewer: ReviewerConfig{Model: "gpt-6-sol"},
	})
	if err := seedActiveMessages(t, eng, steeringMessageEventDefault, llm.Message{Role: llm.RoleUser, Content: textutil.Value(seedContent)}); err != nil {
		t.Fatalf("append seed message: %v", err)
	}

	req, err := eng.buildReviewerRequest(context.Background())
	if err != nil {
		t.Fatalf("build reviewer request: %v", err)
	}
	found := false
	for _, msg := range requestMessages(req) {
		if strings.Contains(messageContent(msg), seedContent) {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected reviewer request to preserve exact ANSI transcript bytes %q, messages=%+v", seedContent, requestMessages(req))
	}
}

func TestReviewerRebuildRetainsGenerationSkillsWithoutMutatingMainTranscript(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	writeTestSkill(t, filepath.Join(workspace, config.ConfigDirName, "skills", "review-skill"), "review-skill", "review skill")

	persistedSkills := llm.Message{
		Role:        llm.RoleDeveloper,
		MessageType: textutil.Value(llm.MessageTypeSkills),
		Content:     textutil.Value("persisted skills context"),
	}
	messages := []llm.Message{
		persistedSkills,
		{Role: llm.RoleUser, Content: textutil.Value("request")},
	}
	items := llm.ItemsFromMessages(messages)
	original := llm.CloneResponseItems(items)
	disabledPolicy := config.ResolveSkillPolicy(config.Settings{SkillToggles: map[string]bool{"review-skill": false}})
	rebuilt, err := buildReviewerRequestItemsWithBuilder(
		items,
		newMetaContextBuilder(workspace, "gpt-6-sol", "medium", disabledPolicy, time.Now()),
	)
	if err != nil {
		t.Fatalf("build reviewer request messages: %v", err)
	}
	content, found := skillMessageContent(llm.MessagesFromItems(rebuilt))
	if !found || content != messageContent(persistedSkills) {
		t.Fatalf("reviewer rebuild changed generation skills context: %+v", rebuilt)
	}
	if !reflect.DeepEqual(items, original) {
		t.Fatalf("reviewer rebuild mutated main transcript\nbefore=%+v\nafter=%+v", original, items)
	}
}

func TestReviewerSuggestions_ReopenKeepsPromptCachePrefixStable(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	engineClient := &fakeClient{caps: llm.ProviderCapabilities{ProviderID: "openai-compatible", SupportsResponsesAPI: true}}
	reviewerClient := &fakeClient{
		caps: llm.ProviderCapabilities{ProviderID: "openai-compatible", SupportsResponsesAPI: true, SupportsPromptCacheKey: true},
		responses: []llm.Response{
			{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value(`{"suggestions":[]}`)}, Usage: llm.Usage{InputTokens: textutil.Value(10), ContextUsage: &llm.ContextUsage{Tokens: 10, MeasurementPoint: llm.ContextMeasurementInput}}},
			{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value(`{"suggestions":[]}`)}, Usage: llm.Usage{InputTokens: textutil.Value(10), ContextUsage: &llm.ContextUsage{Tokens: 10, MeasurementPoint: llm.ContextMeasurementInput}}},
		},
	}
	eng := mustNewTestEngine(t, store, engineClient, tools.NewRegistry(), Config{Model: "gpt-6-sol", Reviewer: ReviewerConfig{Model: "gpt-6-sol"}})
	t.Cleanup(func() { _ = eng.Close() })
	if err := seedActiveMessages(t, eng, steeringMessageEventDefault, llm.Message{Role: llm.RoleUser, Content: textutil.Value("first request")}); err != nil {
		t.Fatalf("append first message: %v", err)
	}
	if _, err := runReviewerSuggestionsInActiveTestRun(t, context.Background(), eng, reviewerClient); err != nil {
		t.Fatalf("first reviewer suggestions: %v", err)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("close original engine: %v", err)
	}

	reopened, err := runtimeTestSessionPersistence.Open(store.Dir())
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	reopenedEng := mustNewTestEngine(t, reopened, engineClient, tools.NewRegistry(), Config{Model: "gpt-6-sol", Reviewer: ReviewerConfig{Model: "gpt-6-sol"}})
	t.Cleanup(func() { _ = reopenedEng.Close() })
	if err := seedActiveMessages(t, reopenedEng, steeringMessageEventDefault, llm.Message{Role: llm.RoleUser, Content: textutil.Value("second request")}); err != nil {
		t.Fatalf("append second message: %v", err)
	}
	if _, err := runReviewerSuggestionsInActiveTestRun(t, context.Background(), reopenedEng, reviewerClient); err != nil {
		t.Fatalf("second reviewer suggestions: %v", err)
	}

	if len(reviewerClient.calls) != 2 {
		t.Fatalf("reviewer client calls = %d, want 2", len(reviewerClient.calls))
	}
	firstMessages := requestMessages(reviewerClient.calls[0])
	secondMessages := requestMessages(reviewerClient.calls[1])
	if !hasReviewerMessagePrefix(secondMessages, firstMessages) {
		t.Fatalf("expected reopened reviewer request to extend the original request\nfirst=%+v\nsecond=%+v", firstMessages, secondMessages)
	}
	if warnings := persistedCacheWarnings(t, reopened); len(warnings) != 0 {
		t.Fatalf("expected no reviewer cache warnings after reopen, got %+v", warnings)
	}
}

func hasReviewerMessagePrefix(messages []llm.Message, prefix []llm.Message) bool {
	if len(prefix) > len(messages) {
		return false
	}
	for i := range prefix {
		if !reflect.DeepEqual(messages[i], prefix[i]) {
			return false
		}
	}
	return true
}
