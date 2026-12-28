-- +goose Up
ALTER TABLE sessions ADD COLUMN continuation_agent_role TEXT;
ALTER TABLE sessions ADD COLUMN connection_id TEXT;
ALTER TABLE sessions ADD COLUMN chat_supervisor TEXT;
ALTER TABLE sessions ADD COLUMN chat_thinking TEXT;
ALTER TABLE sessions ADD COLUMN chat_fast INTEGER CHECK (chat_fast IN (0, 1));
ALTER TABLE sessions ADD COLUMN chat_questions INTEGER CHECK (chat_questions IN (0, 1));
ALTER TABLE sessions ADD COLUMN chat_auto_compaction INTEGER CHECK (chat_auto_compaction IN (0, 1));
ALTER TABLE sessions ADD COLUMN original_thinking_effort TEXT;
ALTER TABLE sessions ADD COLUMN conversation_established INTEGER NOT NULL DEFAULT 0 CHECK (conversation_established IN (0, 1));
ALTER TABLE sessions ADD COLUMN headless_active INTEGER NOT NULL DEFAULT 0 CHECK (headless_active IN (0, 1));
ALTER TABLE sessions ADD COLUMN generated_recovered_warning_issued INTEGER NOT NULL DEFAULT 0 CHECK (generated_recovered_warning_issued IN (0, 1));
ALTER TABLE sessions ADD COLUMN workflow_completion_mode TEXT
    CHECK (workflow_completion_mode IN ('structured_output', 'tool', 'shell_command', 'unstructured_output'));
ALTER TABLE sessions ADD COLUMN retained_tools_present INTEGER NOT NULL DEFAULT 0 CHECK (retained_tools_present IN (0, 1));
ALTER TABLE sessions ADD COLUMN assignment_initialized INTEGER NOT NULL DEFAULT 0 CHECK (assignment_initialized IN (0, 1));
ALTER TABLE sessions ADD COLUMN assignment_identity TEXT
    CHECK (assignment_identity IS NULL OR (assignment_initialized = 1 AND length(assignment_identity) > 0));
ALTER TABLE sessions ADD COLUMN detached_workspace_root TEXT;
ALTER TABLE sessions ADD COLUMN detached_workspace_container TEXT;
ALTER TABLE sessions ADD COLUMN worktree_reminder_mode TEXT CHECK (worktree_reminder_mode IN ('enter', 'exit'));
ALTER TABLE sessions ADD COLUMN worktree_reminder_context_id TEXT;
ALTER TABLE sessions ADD COLUMN worktree_reminder_branch TEXT;
ALTER TABLE sessions ADD COLUMN worktree_reminder_worktree_path TEXT;
ALTER TABLE sessions ADD COLUMN worktree_reminder_workspace_root TEXT;
ALTER TABLE sessions ADD COLUMN worktree_reminder_effective_cwd TEXT;

ALTER TABLE sessions RENAME COLUMN usage_state_json TO old_usage_state_json;
ALTER TABLE sessions ADD COLUMN usage_state_json TEXT;

CREATE TABLE session_contracts (
    session_id TEXT NOT NULL PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    model TEXT,
    temperature REAL NOT NULL,
    max_output_token INTEGER NOT NULL,
    system_prompt TEXT NOT NULL,
    has_system_prompt INTEGER NOT NULL CHECK (has_system_prompt IN (0, 1)),
    reviewer_prompt TEXT NOT NULL,
    has_reviewer_prompt INTEGER NOT NULL CHECK (has_reviewer_prompt IN (0, 1)),
    has_enabled_tools INTEGER NOT NULL CHECK (has_enabled_tools IN (0, 1)),
    web_search_mode TEXT,
    tool_preambles INTEGER CHECK (tool_preambles IN (0, 1)),
    supports_reasoning_effort INTEGER NOT NULL CHECK (supports_reasoning_effort IN (0, 1)),
    supports_vision_inputs INTEGER NOT NULL CHECK (supports_vision_inputs IN (0, 1)),
    provider_id TEXT,
    supports_responses_api INTEGER NOT NULL CHECK (supports_responses_api IN (0, 1)),
    supports_responses_compact INTEGER NOT NULL CHECK (supports_responses_compact IN (0, 1)),
    supports_prompt_cache_key INTEGER NOT NULL CHECK (supports_prompt_cache_key IN (0, 1)),
    has_supports_prompt_cache_key INTEGER NOT NULL CHECK (has_supports_prompt_cache_key IN (0, 1)),
    supports_native_web_search INTEGER NOT NULL CHECK (supports_native_web_search IN (0, 1)),
    supports_reasoning_encrypted INTEGER NOT NULL CHECK (supports_reasoning_encrypted IN (0, 1)),
    supports_server_side_context_edit INTEGER NOT NULL CHECK (supports_server_side_context_edit IN (0, 1)),
    supports_provider_verbosity INTEGER CHECK (supports_provider_verbosity IN (0, 1)),
    is_openai_first_party INTEGER NOT NULL CHECK (is_openai_first_party IN (0, 1)),
    locked_at TEXT
);

CREATE TABLE session_tools (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('locked', 'retained')),
    ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
    tool_id TEXT NOT NULL CHECK (length(tool_id) > 0),
    PRIMARY KEY (session_id, kind, ordinal)
) WITHOUT ROWID;

CREATE TABLE session_drafts (
    session_id TEXT NOT NULL PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    input_draft TEXT NOT NULL,
    protected_input_draft TEXT
);

CREATE TABLE session_goals (
    session_id TEXT NOT NULL PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    goal_id TEXT NOT NULL,
    objective TEXT NOT NULL,
    status TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE session_rebind_reminders (
    session_id TEXT NOT NULL PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('succeeded', 'failed')),
    source_project_id TEXT NOT NULL,
    source_project_name TEXT NOT NULL,
    target_project_id TEXT NOT NULL,
    target_project_name TEXT NOT NULL,
    working_directory TEXT,
    failure_diagnostic TEXT
);

-- The historical decoder treated blank and JSON null documents as absent.
CREATE TEMP VIEW session_facts_before_cutover AS
WITH old_sessions AS (
    SELECT
        s.id, s.workspace_id, s.worktree_id, s.cwd_relpath, s.input_draft, s.protected_input_draft,
        NULLIF(trim(s.metadata_json, char(9, 10, 13, 32)), '') AS metadata,
        NULLIF(trim(s.continuation_json, char(9, 10, 13, 32)), '') AS continuation,
        NULLIF(trim(s.locked_json, char(9, 10, 13, 32)), '') AS contract,
        NULLIF(trim(s.old_usage_state_json, char(9, 10, 13, 32)), '') AS usage
    FROM sessions s
), old_targets AS (
    SELECT old.*,
        CASE WHEN old.workspace_id IS NULL
             THEN NULLIF(trim(old.metadata ->> '$.workspace_root', char(9, 10, 13, 32)), '')
             ELSE w.canonical_root_path END AS workspace_root,
        wt.canonical_root_path AS worktree_root
    FROM old_sessions old
    LEFT JOIN workspaces w ON w.id = old.workspace_id
    LEFT JOIN worktrees wt ON wt.id = old.worktree_id
)
SELECT old.*,
    CASE WHEN old.cwd_relpath = '.' THEN COALESCE(old.worktree_root, old.workspace_root)
         ELSE rtrim(COALESCE(old.worktree_root, old.workspace_root), '/') || '/' || old.cwd_relpath
    END AS effective_cwd
FROM old_targets old;

UPDATE sessions AS s
SET continuation_agent_role = old.continuation ->> '$.agent_role',
    connection_id = old.metadata ->> '$.connection_id',
    chat_supervisor = old.metadata ->> '$.chat_settings.supervisor',
    chat_thinking = old.metadata ->> '$.chat_settings.thinking',
    chat_fast = old.metadata ->> '$.chat_settings.fast',
    chat_questions = old.metadata ->> '$.chat_settings.questions',
    chat_auto_compaction = old.metadata ->> '$.chat_settings.auto_compaction',
    original_thinking_effort = old.metadata ->> '$.original_thinking_effort',
    conversation_established = COALESCE(old.metadata ->> '$.conversation_established', 0),
    headless_active = COALESCE(old.metadata ->> '$.headless_active', 0),
    generated_recovered_warning_issued = COALESCE(old.metadata ->> '$.generated_recovered_warning_issued', 0),
    -- A present snapshot requires a completion mode. Its object text fails the
    -- column check if the mode is missing or null.
    workflow_completion_mode = COALESCE(old.metadata ->> '$.workflow_snapshot.completion_mode',
                                        old.metadata ->> '$.workflow_snapshot'),
    retained_tools_present = (old.metadata ->> '$.retained_tool_selection') IS NOT NULL,
    assignment_initialized = (old.metadata ->> '$.active_workflow_assignment_state') IS NOT NULL
                          OR (old.metadata ->> '$.active_workflow_assignment') IS NOT NULL,
    assignment_identity = CASE WHEN (old.metadata ->> '$.active_workflow_assignment.message_type') = 'workflow_mode'
                               THEN NULLIF(trim(old.metadata ->> '$.active_workflow_assignment.source_path', char(9, 10, 13, 32)), '')
                          END,
    detached_workspace_root = CASE WHEN old.workspace_id IS NULL THEN old.workspace_root END,
    detached_workspace_container = CASE WHEN old.workspace_id IS NULL
        THEN NULLIF(NULLIF(trim(old.metadata ->> '$.workspace_container', char(9, 10, 13, 32)), ''),
                    kent_migration_workspace_name_v1(old.workspace_root)) END,
    worktree_reminder_mode = COALESCE(old.metadata ->> '$.worktree_reminder.mode', old.metadata ->> '$.worktree_reminder'),
    worktree_reminder_context_id = old.metadata ->> '$.worktree_reminder.context_id',
    worktree_reminder_branch = old.metadata ->> '$.worktree_reminder.branch',
    -- Legacy reminders can omit paths. Resolve them once against the old target.
    worktree_reminder_worktree_path = CASE WHEN (old.metadata ->> '$.worktree_reminder') IS NOT NULL
        THEN COALESCE(old.metadata ->> '$.worktree_reminder.worktree_path', old.worktree_root) END,
    worktree_reminder_workspace_root = CASE WHEN (old.metadata ->> '$.worktree_reminder') IS NOT NULL
        THEN COALESCE(old.metadata ->> '$.worktree_reminder.workspace_root', old.workspace_root) END,
    worktree_reminder_effective_cwd = CASE WHEN (old.metadata ->> '$.worktree_reminder') IS NOT NULL
        THEN COALESCE(old.metadata ->> '$.worktree_reminder.effective_cwd', old.effective_cwd) END,
    usage_state_json = CASE
        WHEN (old.usage ->> '$.input_tokens') IS NOT NULL
          OR (old.usage ->> '$.output_tokens') IS NOT NULL
          OR (old.usage ->> '$.cached_input_tokens') IS NOT NULL
          OR (old.usage ->> '$.reported_context_tokens') IS NOT NULL
          OR (old.usage ->> '$.window_tokens') <> 0
          OR (old.usage ->> '$.estimated_provider_tokens') <> 0
          OR (old.usage ->> '$.total_input_tokens') <> 0
          OR (old.usage ->> '$.total_cached_input_tokens') <> 0
        THEN old.usage END
FROM session_facts_before_cutover old
WHERE s.id = old.id;

INSERT INTO session_contracts (
    session_id, model, temperature, max_output_token, system_prompt, has_system_prompt, reviewer_prompt, has_reviewer_prompt,
    has_enabled_tools, web_search_mode, tool_preambles, supports_reasoning_effort, supports_vision_inputs, provider_id,
    supports_responses_api, supports_responses_compact, supports_prompt_cache_key, has_supports_prompt_cache_key,
    supports_native_web_search, supports_reasoning_encrypted, supports_server_side_context_edit, supports_provider_verbosity,
    is_openai_first_party, locked_at
)
SELECT
    id, NULLIF(contract ->> '$.model', ''), COALESCE(contract ->> '$.temperature', 0), COALESCE(contract ->> '$.max_output_token', 0),
    COALESCE(contract ->> '$.system_prompt', ''), COALESCE(contract ->> '$.has_system_prompt', 0),
    COALESCE(contract ->> '$.reviewer_prompt', ''), COALESCE(contract ->> '$.has_reviewer_prompt', 0),
    COALESCE(contract ->> '$.has_enabled_tools', 0), NULLIF(contract ->> '$.web_search_mode', ''), contract ->> '$.tool_preambles',
    COALESCE(contract ->> '$.model_capabilities.supports_reasoning_effort', 0),
    COALESCE(contract ->> '$.model_capabilities.supports_vision_inputs', 0),
    NULLIF(contract ->> '$.provider_contract.provider_id', ''),
    COALESCE(contract ->> '$.provider_contract.supports_responses_api', 0),
    COALESCE(contract ->> '$.provider_contract.supports_responses_compact', 0),
    COALESCE(contract ->> '$.provider_contract.supports_prompt_cache_key', 0),
    COALESCE(contract ->> '$.provider_contract.has_supports_prompt_cache_key', 0),
    COALESCE(contract ->> '$.provider_contract.supports_native_web_search', 0),
    COALESCE(contract ->> '$.provider_contract.supports_reasoning_encrypted', 0),
    COALESCE(contract ->> '$.provider_contract.supports_server_side_context_edit', 0),
    contract ->> '$.provider_contract.supports_provider_verbosity',
    COALESCE(contract ->> '$.provider_contract.is_openai_first_party', 0),
    NULLIF(contract ->> '$.locked_at', '0001-01-01T00:00:00Z')
FROM session_facts_before_cutover
-- Capture flags and nullable booleans can establish the contract on their own.
WHERE NULLIF(contract ->> '$.locked_at', '0001-01-01T00:00:00Z') IS NOT NULL
   OR NULLIF(trim(contract ->> '$.model', char(9, 10, 13, 32)), '') IS NOT NULL
   OR json_array_length(contract, '$.enabled_tools') > 0
   OR NULLIF(contract ->> '$.provider_contract.provider_id', '') IS NOT NULL
   OR (contract ->> '$.has_system_prompt') = 1
   OR (contract ->> '$.has_reviewer_prompt') = 1
   OR (contract ->> '$.has_enabled_tools') = 1
   OR (contract ->> '$.tool_preambles') IS NOT NULL
   OR (contract ->> '$.provider_contract.has_supports_prompt_cache_key') = 1
   OR (contract ->> '$.provider_contract.supports_provider_verbosity') IS NOT NULL;

INSERT INTO session_tools (session_id, kind, ordinal, tool_id)
SELECT old.id, 'locked', tool.key, tool.value
FROM session_facts_before_cutover old
JOIN session_contracts c ON c.session_id = old.id
CROSS JOIN json_each(old.contract, '$.enabled_tools') tool
WHERE json_type(old.contract, '$.enabled_tools') = 'array';

INSERT INTO session_tools (session_id, kind, ordinal, tool_id)
SELECT old.id, 'retained', tool.key, tool.value
FROM session_facts_before_cutover old
CROSS JOIN json_each(old.metadata, '$.retained_tool_selection.tools') tool
WHERE json_type(old.metadata, '$.retained_tool_selection.tools') = 'array';

INSERT INTO session_drafts (session_id, input_draft, protected_input_draft)
SELECT id, input_draft, protected_input_draft
FROM session_facts_before_cutover
WHERE input_draft <> '' OR protected_input_draft IS NOT NULL;

INSERT INTO session_goals (session_id, goal_id, objective, status, created_at, updated_at)
SELECT id, metadata ->> '$.goal.id', metadata ->> '$.goal.objective', metadata ->> '$.goal.status',
       metadata ->> '$.goal.created_at', metadata ->> '$.goal.updated_at'
FROM session_facts_before_cutover
WHERE (metadata ->> '$.goal') IS NOT NULL;

INSERT INTO session_rebind_reminders (
    session_id, kind, source_project_id, source_project_name, target_project_id, target_project_name, working_directory, failure_diagnostic
)
SELECT id, metadata ->> '$.rebind_reminder.kind',
       metadata ->> '$.rebind_reminder.source_project.id', metadata ->> '$.rebind_reminder.source_project.name',
       metadata ->> '$.rebind_reminder.target_project.id', metadata ->> '$.rebind_reminder.target_project.name',
       metadata ->> '$.rebind_reminder.working_directory', metadata ->> '$.rebind_reminder.failure_diagnostic'
FROM session_facts_before_cutover
WHERE (metadata ->> '$.rebind_reminder') IS NOT NULL;

DROP VIEW session_facts_before_cutover;
ALTER TABLE sessions DROP COLUMN input_draft;
ALTER TABLE sessions DROP COLUMN protected_input_draft;
ALTER TABLE sessions DROP COLUMN continuation_json;
ALTER TABLE sessions DROP COLUMN locked_json;
ALTER TABLE sessions DROP COLUMN old_usage_state_json;
ALTER TABLE sessions DROP COLUMN metadata_json;
