package metadata

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"core/server/sessionstore"
	"core/shared/runtimeids"
	"core/shared/toolspec"
)

func TestSessionFactsCutoverPreservesReopenedSessionAcrossUsageWrite(t *testing.T) {
	root := t.TempDir()
	db, err := openDatabaseAtVersionForTest(t, 111)
	if err != nil {
		t.Fatal(err)
	}
	execSeed(t, db, "project", `INSERT INTO projects (id, display_name, created_at_unix_ms, updated_at_unix_ms)
VALUES ('b6cde320-4ef9-4a2d-b263-f878616fbc1b', 'Project', 1000, 1000)`)

	withAssignment, knownAbsent, unknown := runtimeids.NewSessionID(), runtimeids.NewSessionID(), runtimeids.NewSessionID()
	for _, fixture := range []struct {
		id                     runtimeids.SessionID
		locked, metadata, role string
	}{
		{withAssignment, `{
			"model":"model","locked_at":"2026-02-05T12:00:00.123456789Z",
			"system_prompt":"","has_system_prompt":true,"reviewer_prompt":"  frozen reviewer\n","has_reviewer_prompt":true,
			"enabled_tools":["patch","exec_command"],"has_enabled_tools":true,"tool_preambles":false,
			"provider_contract":{"provider_id":"openai","supports_provider_verbosity":false,"has_supports_prompt_cache_key":true}
		}`, `{
			"workspace_root":"/historical/project","workspace_container":"Former workspace",
			"chat_settings":{"fast":false,"questions":false,"auto_compaction":false},
			"retained_tool_selection":{"tools":["exec_command","patch"],"origin":{"kind":"cli","property":{"key":"tools"},"option":"--tools"}},
			"active_workflow_assignment":{"role":"developer","message_type":"workflow_mode","source_path":"assignment-1","content":"Instructions"},
			"worktree_reminder":{"mode":"exit","branch":"old-branch","worktree_path":"/historical/worktree","workspace_root":"/historical/project","effective_cwd":"/historical/project"},
			"rebind_reminder":{"kind":"failed","source_project":{"id":"b6cde320-4ef9-4a2d-b263-f878616fbc1b","name":"Source then"},
				"target_project":{"id":"f219a9e0-1207-4dc3-afaa-a8b2d7195413","name":"Target then"},
				"working_directory":"/historical/project","failure_diagnostic":"path unavailable"},
			"goal":{"id":"c204286f-56ab-4583-b0b1-3589fa871638","objective":"Keep this objective","status":"paused",
				"created_at":"2026-02-05T12:00:00.234567891Z","updated_at":"2026-02-05T12:30:00.345678912Z"}
		}`, `{"agent_role":"reviewer"}`},
		{knownAbsent, `{
			"system_prompt":"","has_system_prompt":true,"reviewer_prompt":"","has_reviewer_prompt":true,
			"has_enabled_tools":true,"tool_preambles":false,
			"provider_contract":{"has_supports_prompt_cache_key":true,"supports_prompt_cache_key":false,"supports_provider_verbosity":false}
		}`, `{
			"workspace_root":"/historical/project","workspace_container":"Former workspace",
			"retained_tool_selection":{"tools":null,"origin":{"kind":"env","property":{"key":"tools"},"option":"KENT_TOOLS"}},
			"active_workflow_assignment_state":{},"active_workflow_assignment":null
		}`, `{"agent_role":null}`},
		{unknown, " \n", `{"workspace_root":"/historical/project","workspace_container":"Former workspace",
			"active_workflow_assignment_state":null,"retained_tool_selection":null}`, `null`},
	} {
		relpath := filepath.Join("sessions", fixture.id.String())
		if err := os.MkdirAll(filepath.Join(root, relpath), 0o700); err != nil {
			t.Fatal(err)
		}
		execSeed(t, db, "Session", `INSERT INTO sessions
(id, project_id, artifact_relpath, input_draft, protected_input_draft, locked_json, metadata_json, continuation_json, created_at_unix_ms, updated_at_unix_ms)
VALUES (?, 'b6cde320-4ef9-4a2d-b263-f878616fbc1b', ?, '  draft content
', '', ?, ?, ?, 1000, 1000)`, fixture.id.String(),
			relpath, fixture.locked, fixture.metadata, fixture.role)
	}
	execSeed(t, db, "historical usage needing correction", `UPDATE sessions
SET usage_state_json = '{"total_input_tokens":42,"total_cached_input_tokens":43}' WHERE id = ?`, withAssignment.String())
	store := migrateMetadataTestStore(t, root, db)
	open := func(id runtimeids.SessionID) *session.Store {
		t.Helper()
		opened, err := session.OpenByID(root, id.String(), store.AuthoritativeSessionStoreOptions()...)
		if err != nil {
			t.Fatal(err)
		}
		return opened
	}
	check := func(id runtimeids.SessionID, meta session.Meta) {
		t.Helper()
		if meta.WorkspaceRoot != "/historical/project" || meta.WorkspaceContainer != "Former workspace" ||
			meta.InputDraft != "  draft content\n" || meta.ProtectedInputDraft == nil || *meta.ProtectedInputDraft != "" {
			t.Fatalf("historical location or drafts changed for Session %s: %+v", id, meta)
		}
		switch id {
		case withAssignment:
			if meta.ActiveWorkflowAssignmentState == nil || meta.ActiveWorkflowAssignmentState.Identity == nil ||
				*meta.ActiveWorkflowAssignmentState.Identity != "assignment-1" {
				t.Fatalf("active assignment identity = %+v", meta.ActiveWorkflowAssignmentState)
			}
			lock := meta.Locked
			if lock == nil || lock.Model != "model" || !lock.HasSystemPrompt || lock.SystemPrompt != "" ||
				!lock.HasReviewerPrompt || lock.ReviewerPrompt != "  frozen reviewer\n" ||
				!lock.HasEnabledTools || !reflect.DeepEqual(lock.EnabledTools, []string{"patch", "exec_command"}) ||
				lock.ToolPreambles == nil || *lock.ToolPreambles ||
				lock.ProviderContract.SupportsProviderVerbosity == nil || *lock.ProviderContract.SupportsProviderVerbosity ||
				!lock.ProviderContract.HasSupportsPromptCacheKey || lock.ProviderContract.SupportsPromptCacheKey ||
				!lock.LockedAt.Equal(time.Date(2026, 2, 5, 12, 0, 0, 123456789, time.UTC)) {
				t.Fatalf("frozen contract changed: %+v", lock)
			}
			if meta.RetainedToolSelection == nil ||
				!reflect.DeepEqual(meta.RetainedToolSelection.Tools, []toolspec.ID{toolspec.ToolExecCommand, toolspec.ToolPatch}) {
				t.Fatalf("retained tools or order changed: %+v", meta.RetainedToolSelection)
			}
			settings := meta.ChatSettings
			if settings == nil || settings.Fast == nil || *settings.Fast || settings.Questions == nil || *settings.Questions ||
				settings.AutoCompaction == nil || *settings.AutoCompaction || settings.Supervisor != nil || settings.Thinking != nil {
				t.Fatalf("Chat overrides changed: %+v", settings)
			}
			if role := session.ContinuationAgentRole(meta); role == nil || *role != "reviewer" {
				t.Fatalf("continuation changed: %+v", meta.Continuation)
			}
			if reminder := meta.WorktreeReminder; reminder == nil || reminder.Mode != session.WorktreeReminderModeExit ||
				reminder.Branch == nil || *reminder.Branch != "old-branch" || reminder.WorktreePath != "/historical/worktree" ||
				reminder.WorkspaceRoot != "/historical/project" || reminder.EffectiveCwd != "/historical/project" {
				t.Fatalf("Worktree exit changed: %+v", reminder)
			}
			if reminder := meta.RebindReminder; reminder == nil || reminder.Kind != session.SessionRebindReminderFailed ||
				reminder.SourceProject.Name != "Source then" || reminder.TargetProject.Name != "Target then" ||
				reminder.WorkingDirectory == nil || *reminder.WorkingDirectory != "/historical/project" ||
				reminder.FailureDiagnostic == nil || *reminder.FailureDiagnostic != "path unavailable" {
				t.Fatalf("pending rebind failure changed: %+v", reminder)
			}
			if goal := meta.Goal; goal == nil || goal.ID != "c204286f-56ab-4583-b0b1-3589fa871638" || goal.Objective != "Keep this objective" ||
				goal.Status != session.GoalStatusPaused || !goal.CreatedAt.Equal(time.Date(2026, 2, 5, 12, 0, 0, 234567891, time.UTC)) ||
				!goal.UpdatedAt.Equal(time.Date(2026, 2, 5, 12, 30, 0, 345678912, time.UTC)) {
				t.Fatalf("Goal facts changed: %+v", goal)
			}
		case knownAbsent:
			lock := meta.Locked
			if meta.ActiveWorkflowAssignmentState == nil || meta.ActiveWorkflowAssignmentState.Identity != nil ||
				meta.RetainedToolSelection == nil || len(meta.RetainedToolSelection.Tools) != 0 || meta.Continuation != nil {
				t.Fatalf("captured empty selections or known assignment absence changed: %+v", meta)
			}
			if lock == nil || !lock.HasSystemPrompt || lock.SystemPrompt != "" || !lock.HasReviewerPrompt || lock.ReviewerPrompt != "" ||
				!lock.HasEnabledTools || len(lock.EnabledTools) != 0 || lock.ToolPreambles == nil || *lock.ToolPreambles ||
				!lock.ProviderContract.HasSupportsPromptCacheKey || lock.ProviderContract.SupportsPromptCacheKey ||
				lock.ProviderContract.SupportsProviderVerbosity == nil || *lock.ProviderContract.SupportsProviderVerbosity {
				t.Fatalf("capture-only contract changed: %+v", lock)
			}
		case unknown:
			if meta.ActiveWorkflowAssignmentState != nil || meta.Locked != nil || meta.RetainedToolSelection != nil || meta.Continuation != nil {
				t.Fatalf("migration invented optional facts: %+v", meta)
			}
		}
	}
	for _, id := range []runtimeids.SessionID{withAssignment, knownAbsent, unknown} {
		opened := open(id)
		check(id, opened.Meta())
		usage := session.UsageState{TotalInputTokens: 42}
		if id == withAssignment {
			usage.TotalCachedInputTokens = 42
		}
		if receipt, err := opened.SetUsageState(&usage); err != nil || !receipt.Committed {
			t.Fatalf("persist usage for Session %s: %+v, %v", id, receipt, err)
		}
		reopened := open(id).Meta()
		check(id, reopened)
		if reopened.UsageState == nil || *reopened.UsageState != usage {
			t.Fatalf("reopened usage for Session %s = %+v", id, reopened.UsageState)
		}
	}
}

func TestSessionFactsCutoverPreservesEntryReminderAcrossLeave(t *testing.T) {
	root := t.TempDir()
	db, err := openDatabaseAtVersionForTest(t, 111)
	if err != nil {
		t.Fatal(err)
	}
	workspaceRoot := filepath.Join(root, "workspace")
	worktreeRoot := filepath.Join(root, "worktree")
	execSeed(t, db, "project", `INSERT INTO projects (id, display_name, created_at_unix_ms, updated_at_unix_ms)
VALUES ('b6cde320-4ef9-4a2d-b263-f878616fbc1b', 'Project', 1000, 1000)`)
	execSeed(t, db, "workspace", `INSERT INTO workspaces (id, project_id, canonical_root_path, created_at_unix_ms, updated_at_unix_ms)
VALUES ('workspace', 'b6cde320-4ef9-4a2d-b263-f878616fbc1b', ?, 1000, 1000)`, workspaceRoot)
	execSeed(t, db, "worktree", `INSERT INTO worktrees (id, workspace_id, canonical_root_path, created_at_unix_ms, updated_at_unix_ms)
VALUES ('worktree', 'workspace', ?, 1000, 1000)`, worktreeRoot)

	id := runtimeids.NewSessionID().String()
	relpath := filepath.Join("sessions", id)
	if err := os.MkdirAll(filepath.Join(root, relpath), 0o700); err != nil {
		t.Fatal(err)
	}
	execSeed(t, db, "Session", `INSERT INTO sessions
(id, project_id, workspace_id, worktree_id, cwd_relpath, artifact_relpath, metadata_json, created_at_unix_ms, updated_at_unix_ms)
VALUES (?, 'b6cde320-4ef9-4a2d-b263-f878616fbc1b', 'workspace', 'worktree', 'pkg', ?,
    json_object('worktree_reminder', json_object('mode', 'enter', 'worktree_path', ?, 'workspace_root', ?, 'effective_cwd', ?)),
    1000, 1000)`, id, relpath, worktreeRoot, workspaceRoot, filepath.Join(worktreeRoot, "pkg"))
	store := migrateMetadataTestStore(t, root, db)

	if err := store.UpdateSessionExecutionTarget(t.Context(), SessionExecutionTargetUpdate{
		SessionID:  id,
		Workspace:  &SessionExecutionTargetUpdateWorkspace{ID: "workspace"},
		CwdRelpath: ".",
	}); err != nil {
		t.Fatalf("change execution target after migration: %v", err)
	}
	reopened, err := session.OpenByID(root, id, store.AuthoritativeSessionStoreOptions()...)
	if err != nil {
		t.Fatalf("reopen migrated Session: %v", err)
	}
	want := session.WorktreeReminderState{
		Mode: session.WorktreeReminderModeEnter,
		WorktreeContext: session.WorktreeContext{
			WorktreePath:  worktreeRoot,
			WorkspaceRoot: workspaceRoot,
			EffectiveCwd:  filepath.Join(worktreeRoot, "pkg"),
		},
	}
	if reminder := reopened.Meta().WorktreeReminder; reminder == nil || !session.WorktreeReminderStateEqual(*reminder, want) {
		t.Fatalf("reopened Worktree reminder = %+v, want %+v", reminder, want)
	}
}
