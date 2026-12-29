package metadata

import (
	"encoding/json"
	"testing"
	"time"

	"core/server/sessionstore"
	"core/shared/sessioncontract"
)

func TestWorkflowSnapshotCutoverPreservesSessionFacts(t *testing.T) {
	root := t.TempDir()
	db, err := openDatabaseAtVersionForTest(t, 97)
	if err != nil {
		t.Fatal(err)
	}
	execSeed(t, db, "project", `INSERT INTO projects (id, display_name, created_at_unix_ms, updated_at_unix_ms)
VALUES ('snapshot-project', 'Project', 1000, 1000)`)
	for _, mode := range []string{"tool", "shell_command", "absent", "null"} {
		locked := map[string]any{
			"model": "model", "system_prompt": "retained",
			"provider_contract": map[string]any{
				"provider_id": "openai", "supports_responses_api": true, "supports_responses_compact": true,
				"supports_request_input_token_count": true, "has_supports_request_input_token_count": true,
				"supports_prompt_cache_key": true, "has_supports_prompt_cache_key": true, "supports_native_web_search": true,
				"supports_reasoning_encrypted": true, "supports_server_side_context_edit": true,
				"supports_provider_verbosity": false, "is_openai_first_party": true,
			},
		}
		if mode == "null" {
			locked["workflow_completion_mode"] = nil
		} else if mode != "absent" {
			locked["workflow_completion_mode"] = mode
		}
		payload, err := json.Marshal(locked)
		if err != nil {
			t.Fatal(err)
		}
		execSeed(t, db, "session", `INSERT INTO sessions (
id, project_id, artifact_relpath, locked_json, metadata_json, created_at_unix_ms, updated_at_unix_ms
) VALUES (?, 'snapshot-project', ?, ?, '{"conversation_established":true}', 1000, 2000)`,
			mode, "sessions/"+mode, string(payload))
	}
	store := migrateMetadataTestStore(t, root, db)
	for _, mode := range []string{"tool", "shell_command", "absent", "null"} {
		record, err := store.ResolvePersistedSession(t.Context(), mode)
		if err != nil {
			t.Fatal(err)
		}
		meta := record.Meta
		if meta.Locked == nil || meta.Locked.Model != "model" || meta.Locked.SystemPrompt != "retained" ||
			!meta.CreatedAt.Equal(time.UnixMilli(1000)) || !meta.UpdatedAt.Equal(time.UnixMilli(2000)) {
			t.Fatal("migration changed unrelated session facts")
		}
		provider := meta.Locked.ProviderContract
		if provider.SupportsProviderVerbosity == nil || *provider.SupportsProviderVerbosity {
			t.Fatalf("migration changed optional provider verbosity: %+v", provider)
		}
		provider.SupportsProviderVerbosity = nil
		if provider != (session.LockedProviderCapabilities{
			ProviderID: "openai", SupportsResponsesAPI: true, SupportsResponsesCompact: true,
			SupportsPromptCacheKey: true, HasSupportsPromptCacheKey: true, SupportsNativeWebSearch: true,
			SupportsReasoningEncrypted: true, SupportsServerSideContextEdit: true, IsOpenAIFirstParty: true,
		}) {
			t.Fatalf("migration changed provider capabilities: %+v", provider)
		}
		if !meta.ConversationEstablished {
			t.Fatal("migration lost existing metadata")
		}
		if mode == "absent" || mode == "null" {
			if meta.WorkflowSnapshot != nil {
				t.Fatal("migration invented a workflow snapshot")
			}
		} else if meta.WorkflowSnapshot == nil || meta.WorkflowSnapshot.CompletionMode != sessioncontract.WorkflowCompletionMode(mode) {
			t.Fatalf("migrated workflow snapshot = %+v", meta.WorkflowSnapshot)
		}
	}
}

func TestSessionFactsCutoverOpensSessionsWithInvalidWorkflowSnapshots(t *testing.T) {
	db, err := openDatabaseAtVersionForTest(t, 114)
	if err != nil {
		t.Fatal(err)
	}
	execSeed(t, db, "project", `INSERT INTO projects (id, display_name, created_at_unix_ms, updated_at_unix_ms)
VALUES ('snapshot-project', 'Project', 1000, 1000)`)
	fixtures := []struct {
		name     string
		snapshot string
	}{
		{"empty mode", `{"completion_mode":""}`},
		{"blank mode", `{"completion_mode":" "}`},
		{"missing mode", `{}`},
		{"unsupported mode", `{"completion_mode":"unsupported"}`},
		{"null mode", `{"completion_mode":null}`},
	}
	seed := func(id, snapshot string) {
		t.Helper()
		execSeed(t, db, "session", `INSERT INTO sessions
(id, project_id, artifact_relpath, metadata_json, created_at_unix_ms, updated_at_unix_ms)
VALUES (?, 'snapshot-project', ?, json_object('workflow_snapshot', json(?)), 1000, 1000)`, id, "sessions/"+id, snapshot)
	}
	seed("valid", `{"completion_mode":"tool"}`)
	for _, tc := range fixtures {
		seed(tc.name, tc.snapshot)
	}
	store := migrateMetadataTestStore(t, t.TempDir(), db)
	valid, err := store.ResolvePersistedSession(t.Context(), "valid")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot := valid.Meta.WorkflowSnapshot; snapshot == nil || snapshot.CompletionMode != sessioncontract.WorkflowCompletionModeTool {
		t.Fatalf("valid Workflow snapshot = %+v", snapshot)
	}
	for _, tc := range fixtures {
		record, err := store.ResolvePersistedSession(t.Context(), tc.name)
		if err != nil {
			t.Errorf("open Session with %s: %v", tc.name, err)
		} else if record.Meta.WorkflowSnapshot != nil {
			t.Errorf("Session with %s retained snapshot %+v", tc.name, record.Meta.WorkflowSnapshot)
		}
	}
}
