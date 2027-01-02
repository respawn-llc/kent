package metadata

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"core/server/sessionstore"
)

func TestSessionContextBudgetCutoverPreservesOtherSessionFacts(t *testing.T) {
	for _, version := range []int64{88, 89} {
		t.Run(fmt.Sprintf("from-version-%d", version), func(t *testing.T) {
			testSessionContextBudgetCutoverPreservesOtherSessionFacts(t, version)
		})
	}
}

func testSessionContextBudgetCutoverPreservesOtherSessionFacts(t *testing.T, version int64) {
	t.Helper()
	root := t.TempDir()
	db, err := openDatabaseAtVersionForTest(t, version)
	if err != nil {
		t.Fatal(err)
	}
	execSeed(t, db, "project", `
INSERT INTO projects (id, display_name, created_at_unix_ms, updated_at_unix_ms)
VALUES ('context-budget-project', 'Project', 1000, 1000)`)
	locked := map[string]any{
		"model":             "gpt-6-sol",
		"context_window":    float64(272_000),
		"context_percent":   float64(95),
		"system_prompt":     "preserved system prompt",
		"has_system_prompt": true,
		"reviewer_prompt":   "preserved reviewer prompt",
		"enabled_tools":     []any{"exec_command"},
		"provider_contract": map[string]any{"provider_id": "chatgpt-codex"},
		"locked_at":         "2026-08-20T21:05:48.594065Z",
	}
	encoded, err := json.Marshal(locked)
	if err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		id     string
		locked string
	}{
		{id: "context-budget-session", locked: string(encoded)},
		{id: "unlocked-session", locked: "{}"},
	} {
		execSeed(t, db, "session", `
INSERT INTO sessions (
    id, project_id, artifact_relpath, name, input_draft, locked_json,
    continuation_json, usage_state_json, metadata_json,
    last_sequence, created_at_unix_ms, updated_at_unix_ms
) VALUES (?, 'context-budget-project', ?, 'evals', 'unsent message', ?,
    '{"agent_role":"pm"}', '{"input_tokens":123456}', '{"conversation_established":true}',
    1234, 1000, 2000)`,
			fixture.id, "sessions/"+fixture.id, fixture.locked)
	}
	store := migrateMetadataTestStore(t, root, db)
	for _, id := range []string{"context-budget-session", "unlocked-session"} {
		record, err := store.ResolvePersistedSession(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		var want *session.LockedContract
		if id == "context-budget-session" {
			want = &session.LockedContract{
				Model:            "gpt-6-sol",
				SystemPrompt:     "preserved system prompt",
				HasSystemPrompt:  true,
				ReviewerPrompt:   "preserved reviewer prompt",
				EnabledTools:     []string{"exec_command"},
				ProviderContract: session.LockedProviderCapabilities{ProviderID: "chatgpt-codex"},
				LockedAt:         time.Date(2026, time.August, 20, 21, 5, 48, 594065000, time.UTC),
			}
		}
		meta := record.Meta
		if !reflect.DeepEqual(meta.Locked, want) {
			t.Fatalf("migrated contract = %+v, want %+v", meta.Locked, want)
		}
		if meta.Name == nil || *meta.Name != "evals" || meta.InputDraft != "unsent message" ||
			meta.Continuation == nil || meta.Continuation.AgentRole == nil || *meta.Continuation.AgentRole != "pm" ||
			meta.UsageState == nil || meta.UsageState.InputTokens == nil || *meta.UsageState.InputTokens != 123456 ||
			!meta.ConversationEstablished ||
			meta.LastSequence != 1234 || meta.CreatedAt.UnixMilli() != 1000 || meta.UpdatedAt.UnixMilli() != 2000 {
			t.Fatalf("migration changed unrelated Session facts for %s", id)
		}
	}
}
