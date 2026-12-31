-- +goose Up

CREATE TEMP TABLE migration_task_ids (
    old_id TEXT NOT NULL PRIMARY KEY,
    new_id BLOB NOT NULL UNIQUE
        CHECK (typeof(new_id) = 'blob' AND length(new_id) = 16 AND new_id != zeroblob(16))
) WITHOUT ROWID;

INSERT INTO migration_task_ids (old_id, new_id)
SELECT id, kent_migration_task_id_blob_v1(id)
FROM tasks;

-- Build the replacement graph before dropping any owner. Existing Session
-- children and FTS document row IDs move with their owners.
CREATE TABLE tasks_v115 (
    id BLOB PRIMARY KEY NOT NULL
        CHECK (typeof(id) = 'blob' AND length(id) = 16 AND id != zeroblob(16)),
    project_workflow_link_id TEXT NOT NULL REFERENCES project_workflow_links(id) ON DELETE RESTRICT,
    workflow_revision_seen INTEGER NOT NULL CHECK (workflow_revision_seen >= 1),
    task_seq INTEGER NOT NULL CHECK (task_seq >= 1),
    short_id TEXT NOT NULL,
    title TEXT NOT NULL CHECK (length(trim(title)) > 0),
    body TEXT NOT NULL DEFAULT '',
    source_url TEXT NOT NULL DEFAULT '',
    source_workspace_id TEXT REFERENCES workspaces(id) ON DELETE SET NULL,
    managed_worktree_id TEXT REFERENCES worktrees(id) ON DELETE SET NULL,
    execution_target_mode TEXT
        CHECK (execution_target_mode IS NULL OR execution_target_mode IN ('none', 'head', 'default_branch', 'custom_ref')),
    execution_target_requested_ref TEXT
        CHECK (execution_target_requested_ref IS NULL OR length(trim(execution_target_requested_ref)) > 0),
    execution_target_resolved_ref TEXT
        CHECK (execution_target_resolved_ref IS NULL OR length(trim(execution_target_resolved_ref)) > 0),
    execution_target_commit_oid TEXT
        CHECK (execution_target_commit_oid IS NULL OR length(trim(execution_target_commit_oid)) > 0),
    execution_target_provenance TEXT
        CHECK (execution_target_provenance IS NULL OR execution_target_provenance IN ('resolved', 'legacy_observed')),
    created_at_unix_ms INTEGER NOT NULL CHECK (created_at_unix_ms >= 0),
    updated_at_unix_ms INTEGER NOT NULL CHECK (updated_at_unix_ms >= 0),
    metadata_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(metadata_json)),
    pending_initial_managed_branch_name TEXT
    CHECK (
        pending_initial_managed_branch_name IS NULL
        OR (
            length(trim(pending_initial_managed_branch_name)) > 0
            AND pending_initial_managed_branch_name = trim(pending_initial_managed_branch_name)
            AND execution_target_mode IS NULL
            AND managed_worktree_id IS NULL
        )
    ),
    pr_url TEXT,
    CHECK (
        (
            execution_target_mode IS NULL
            AND execution_target_requested_ref IS NULL
            AND execution_target_resolved_ref IS NULL
            AND execution_target_commit_oid IS NULL
            AND execution_target_provenance IS NULL
        )
        OR (
            execution_target_mode = 'none'
            AND execution_target_requested_ref IS NULL
            AND execution_target_resolved_ref IS NULL
            AND execution_target_commit_oid IS NULL
            AND execution_target_provenance = 'resolved'
            AND managed_worktree_id IS NULL
        )
        OR (
            execution_target_mode IN ('head', 'default_branch', 'custom_ref')
            AND execution_target_requested_ref IS NOT NULL
            AND execution_target_commit_oid IS NOT NULL
            AND execution_target_provenance IN ('resolved', 'legacy_observed')
        )
    )
);

INSERT INTO tasks_v115 (
    rowid, id, project_workflow_link_id, workflow_revision_seen, task_seq,
    short_id, title, body, source_url, source_workspace_id,
    managed_worktree_id, execution_target_mode, execution_target_requested_ref, execution_target_resolved_ref, execution_target_commit_oid,
    execution_target_provenance, created_at_unix_ms, updated_at_unix_ms, metadata_json, pending_initial_managed_branch_name,
    pr_url
)
SELECT
    source.rowid, (SELECT new_id FROM migration_task_ids WHERE old_id = source.id), source.project_workflow_link_id,
    source.workflow_revision_seen, source.task_seq, source.short_id,
    source.title, source.body, source.source_url,
    source.source_workspace_id, source.managed_worktree_id, source.execution_target_mode,
    source.execution_target_requested_ref, source.execution_target_resolved_ref, source.execution_target_commit_oid,
    source.execution_target_provenance, source.created_at_unix_ms, source.updated_at_unix_ms,
    source.metadata_json, source.pending_initial_managed_branch_name, source.pr_url
FROM tasks source;

CREATE TABLE sessions_v115 (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    workspace_id TEXT REFERENCES workspaces(id) ON DELETE SET NULL,
    worktree_id TEXT REFERENCES worktrees(id) ON DELETE SET NULL,
    artifact_relpath TEXT NOT NULL,
    name TEXT,
    first_prompt_preview TEXT NOT NULL DEFAULT '',
    input_draft TEXT NOT NULL DEFAULT '',
    category TEXT CHECK (category IS NULL OR category IN ('main', 'subagent')),
    created_at_unix_ms INTEGER NOT NULL,
    updated_at_unix_ms INTEGER NOT NULL,
    last_sequence INTEGER NOT NULL DEFAULT 0,
    model_request_count INTEGER NOT NULL DEFAULT 0,
    launch_visible INTEGER NOT NULL DEFAULT 0,
    cwd_relpath TEXT NOT NULL DEFAULT '.',
    continuation_json TEXT NOT NULL DEFAULT '{}',
    locked_json TEXT NOT NULL DEFAULT '{}',
    usage_state_json TEXT NOT NULL DEFAULT '{}',
    metadata_json TEXT NOT NULL DEFAULT '{}',
    previous_session_id TEXT
        CHECK (previous_session_id IS NULL OR length(trim(previous_session_id)) > 0),
    parent_agent_session_id TEXT
        CHECK (parent_agent_session_id IS NULL OR length(trim(parent_agent_session_id)) > 0),
    task_id BLOB REFERENCES tasks_v115(id) ON DELETE SET NULL
        CHECK (task_id IS NULL OR (typeof(task_id) = 'blob' AND length(task_id) = 16 AND task_id != zeroblob(16))),
    completed_compaction_count INTEGER
        CHECK (completed_compaction_count IS NULL OR completed_compaction_count >= 0),
    manual_compact_eligible INTEGER
        CHECK (manual_compact_eligible IS NULL OR manual_compact_eligible IN (0, 1)),
    protected_input_draft TEXT,
    short_id INTEGER CHECK (short_id > 0 AND short_id <= 9007199254740991),
    last_agent_activity_at_unix_ms INTEGER);

INSERT INTO sessions_v115 (
    rowid, id, project_id, workspace_id, worktree_id,
    artifact_relpath, name, first_prompt_preview, input_draft, category,
    created_at_unix_ms, updated_at_unix_ms, last_sequence, model_request_count, launch_visible,
    cwd_relpath, continuation_json, locked_json, usage_state_json, metadata_json,
    previous_session_id, parent_agent_session_id, task_id, completed_compaction_count, manual_compact_eligible,
    protected_input_draft, short_id, last_agent_activity_at_unix_ms
)
SELECT
    source.rowid, source.id, source.project_id,
    source.workspace_id, source.worktree_id, source.artifact_relpath,
    source.name, source.first_prompt_preview, source.input_draft,
    source.category, source.created_at_unix_ms, source.updated_at_unix_ms,
    source.last_sequence, source.model_request_count, source.launch_visible,
    source.cwd_relpath, source.continuation_json, source.locked_json,
    source.usage_state_json, source.metadata_json, source.previous_session_id,
    source.parent_agent_session_id, (SELECT new_id FROM migration_task_ids WHERE old_id = source.task_id), source.completed_compaction_count,
    source.manual_compact_eligible, source.protected_input_draft, source.short_id,
    source.last_agent_activity_at_unix_ms
FROM sessions source;

CREATE TABLE task_comments_v115 (
    id TEXT PRIMARY KEY,
    task_id BLOB NOT NULL REFERENCES tasks_v115(id) ON DELETE CASCADE
        CHECK (typeof(task_id) = 'blob' AND length(task_id) = 16 AND task_id != zeroblob(16)),
    body TEXT NOT NULL CHECK (length(body) <= 262144),
    author_kind TEXT NOT NULL CHECK (author_kind IN ('user', 'agent')),
    author_id TEXT NOT NULL DEFAULT '',
    created_at_unix_ms INTEGER NOT NULL CHECK (created_at_unix_ms >= 0),
    updated_at_unix_ms INTEGER NOT NULL CHECK (updated_at_unix_ms >= 0)
);

INSERT INTO task_comments_v115 (
    rowid, id, task_id, body, author_kind, author_id,
    created_at_unix_ms, updated_at_unix_ms
)
SELECT
    source.rowid, source.id, (SELECT new_id FROM migration_task_ids WHERE old_id = source.task_id),
    source.body, source.author_kind, source.author_id,
    source.created_at_unix_ms, source.updated_at_unix_ms
FROM task_comments source;

CREATE TABLE task_label_assignments_v115 (
    task_id BLOB NOT NULL REFERENCES tasks_v115(id) ON DELETE CASCADE
        CHECK (typeof(task_id) = 'blob' AND length(task_id) = 16 AND task_id != zeroblob(16)),
    label_id TEXT NOT NULL REFERENCES project_labels(id) ON DELETE CASCADE,
    PRIMARY KEY (task_id, label_id)
);

INSERT INTO task_label_assignments_v115 (
    rowid, task_id, label_id
)
SELECT
    source.rowid, (SELECT new_id FROM migration_task_ids WHERE old_id = source.task_id), source.label_id
FROM task_label_assignments source;

CREATE TABLE task_dependencies_v115 (
    blocker_task_id BLOB NOT NULL REFERENCES tasks_v115(id) ON DELETE CASCADE
        CHECK (typeof(blocker_task_id) = 'blob' AND length(blocker_task_id) = 16 AND blocker_task_id != zeroblob(16)),
    blocked_task_id BLOB NOT NULL REFERENCES tasks_v115(id) ON DELETE CASCADE
        CHECK (typeof(blocked_task_id) = 'blob' AND length(blocked_task_id) = 16 AND blocked_task_id != zeroblob(16)),
    PRIMARY KEY (blocker_task_id, blocked_task_id)
);

INSERT INTO task_dependencies_v115 (
    rowid, blocker_task_id, blocked_task_id
)
SELECT
    source.rowid, (SELECT new_id FROM migration_task_ids WHERE old_id = source.blocker_task_id), (SELECT new_id FROM migration_task_ids WHERE old_id = source.blocked_task_id)
FROM task_dependencies source;

CREATE TABLE task_search_documents_v115 (
    document_id INTEGER PRIMARY KEY,
    source_kind TEXT NOT NULL CHECK (source_kind IN ('short_id', 'title', 'body', 'comment')),
    task_id BLOB REFERENCES tasks_v115(id) ON DELETE CASCADE
        CHECK (task_id IS NULL OR (typeof(task_id) = 'blob' AND length(task_id) = 16 AND task_id != zeroblob(16))),
    comment_id TEXT REFERENCES task_comments_v115(id) ON DELETE CASCADE,
    CHECK (
        (source_kind IN ('short_id', 'title', 'body') AND task_id IS NOT NULL AND comment_id IS NULL)
        OR
        (source_kind = 'comment' AND task_id IS NULL AND comment_id IS NOT NULL)
    )
);

INSERT INTO task_search_documents_v115 (
    document_id, source_kind, task_id, comment_id
)
SELECT
    source.document_id, source.source_kind, (SELECT new_id FROM migration_task_ids WHERE old_id = source.task_id),
    source.comment_id
FROM task_search_documents source;

CREATE TABLE task_active_fanouts_v115 (
    task_id BLOB PRIMARY KEY REFERENCES tasks_v115(id) ON DELETE CASCADE NOT NULL
        CHECK (typeof(task_id) = 'blob' AND length(task_id) = 16 AND task_id != zeroblob(16))
);

INSERT INTO task_active_fanouts_v115 (
    rowid, task_id
)
SELECT
    source.rowid, (SELECT new_id FROM migration_task_ids WHERE old_id = source.task_id)
FROM task_active_fanouts source;

CREATE TABLE task_active_fanout_branches_v115 (
    task_id BLOB NOT NULL REFERENCES task_active_fanouts_v115(task_id) ON DELETE CASCADE
        CHECK (typeof(task_id) = 'blob' AND length(task_id) = 16 AND task_id != zeroblob(16)),
    transition_branch_key TEXT NOT NULL CHECK (length(trim(transition_branch_key)) BETWEEN 1 AND 64),
    arrival_state TEXT NOT NULL CHECK (arrival_state IN ('pending', 'arrived')),
    arrival_values_json TEXT
        CHECK (
            arrival_values_json IS NULL
            OR (json_valid(arrival_values_json) AND json_type(arrival_values_json) = 'object')
        ),
    PRIMARY KEY (task_id, transition_branch_key),
    CHECK (
        (arrival_state = 'pending' AND arrival_values_json IS NULL)
        OR (arrival_state = 'arrived' AND arrival_values_json IS NOT NULL)
    )
);

INSERT INTO task_active_fanout_branches_v115 (
    rowid, task_id, transition_branch_key, arrival_state, arrival_values_json
)
SELECT
    source.rowid, (SELECT new_id FROM migration_task_ids WHERE old_id = source.task_id), source.transition_branch_key,
    source.arrival_state, source.arrival_values_json
FROM task_active_fanout_branches source;

CREATE TABLE task_current_nodes_v115 (
    task_id BLOB NOT NULL REFERENCES tasks_v115(id) ON DELETE CASCADE
        CHECK (typeof(task_id) = 'blob' AND length(task_id) = 16 AND task_id != zeroblob(16)),
    node_id BLOB NOT NULL REFERENCES "workflow_nodes"(id) ON DELETE RESTRICT
        CHECK (typeof(node_id) = 'blob' AND length(node_id) = 16 AND node_id != zeroblob(16)),
    transition_branch_key TEXT
        CHECK (transition_branch_key IS NULL OR length(trim(transition_branch_key)) BETWEEN 1 AND 64),
    current_input_values_json TEXT NOT NULL DEFAULT '{}'
        CHECK (json_valid(current_input_values_json) AND json_type(current_input_values_json) = 'object'),
    prior_node_values_json TEXT NOT NULL DEFAULT '{"transition_parameters":{}}'
        CHECK (json_valid(prior_node_values_json) AND json_type(prior_node_values_json) = 'object'),
    session_id TEXT REFERENCES sessions_v115(id) ON DELETE SET NULL,
    scheduling_state TEXT
        CHECK (scheduling_state IS NULL OR scheduling_state IN ('ready', 'admitted', 'interrupted', 'failed')),
    interruption_reason TEXT
        CHECK (interruption_reason IS NULL OR length(trim(interruption_reason)) > 0),
    interruption_detail_json TEXT
        CHECK (
            interruption_detail_json IS NULL
            OR (json_valid(interruption_detail_json) AND json_type(interruption_detail_json) = 'object')
        ),
    interrupted_at_unix_ms INTEGER
        CHECK (interrupted_at_unix_ms IS NULL OR interrupted_at_unix_ms > 0),
    entered_by_edge_id BLOB
        CHECK (entered_by_edge_id IS NULL OR (typeof(entered_by_edge_id) = 'blob' AND length(entered_by_edge_id) = 16 AND entered_by_edge_id != zeroblob(16))),
    effective_assignee TEXT
        CHECK (effective_assignee IS NULL OR length(trim(effective_assignee)) > 0),
    effective_thinking TEXT
        CHECK (effective_thinking IS NULL OR length(trim(effective_thinking)) > 0),
    assignee_origin TEXT
        CHECK (assignee_origin IS NULL OR assignee_origin IN (
            'configured_fallback',
            'transition_selected',
            'retained_session'
        )),
    FOREIGN KEY (task_id, transition_branch_key)
        REFERENCES task_active_fanout_branches_v115(task_id, transition_branch_key)
        ON DELETE RESTRICT,
    CHECK (
        (
            scheduling_state = 'interrupted'
            AND interruption_reason IS NOT NULL
            AND interruption_detail_json IS NOT NULL
            AND interrupted_at_unix_ms IS NOT NULL
        )
        OR (
            scheduling_state IS NULL OR scheduling_state != 'interrupted'
        )
        AND interruption_reason IS NULL
        AND interruption_detail_json IS NULL
        AND interrupted_at_unix_ms IS NULL
    )
);

INSERT INTO task_current_nodes_v115 (
    rowid, task_id, node_id, transition_branch_key, current_input_values_json,
    prior_node_values_json, session_id, scheduling_state, interruption_reason, interruption_detail_json,
    interrupted_at_unix_ms, entered_by_edge_id, effective_assignee, effective_thinking, assignee_origin
)
SELECT
    source.rowid, (SELECT new_id FROM migration_task_ids WHERE old_id = source.task_id), source.node_id,
    source.transition_branch_key, source.current_input_values_json, source.prior_node_values_json,
    source.session_id, source.scheduling_state, source.interruption_reason,
    source.interruption_detail_json, source.interrupted_at_unix_ms, source.entered_by_edge_id,
    source.effective_assignee, source.effective_thinking, source.assignee_origin
FROM task_current_nodes source;

CREATE TABLE task_pending_approvals_v115 (
    id TEXT PRIMARY KEY,
    source_task_id BLOB NOT NULL
        CHECK (typeof(source_task_id) = 'blob' AND length(source_task_id) = 16 AND source_task_id != zeroblob(16)),
    source_node_id BLOB NOT NULL
        CHECK (typeof(source_node_id) = 'blob' AND length(source_node_id) = 16 AND source_node_id != zeroblob(16)),
    source_transition_branch_key TEXT
        CHECK (source_transition_branch_key IS NULL OR length(trim(source_transition_branch_key)) BETWEEN 1 AND 64),
    source_session_id TEXT REFERENCES sessions_v115(id) ON DELETE SET NULL,
    transition_group_id BLOB NOT NULL
        CHECK (typeof(transition_group_id) = 'blob' AND length(transition_group_id) = 16 AND transition_group_id != zeroblob(16)),
    commentary TEXT,
    materialized_values_json TEXT NOT NULL
        CHECK (json_valid(materialized_values_json) AND json_type(materialized_values_json) = 'object'),
    created_at_unix_ms INTEGER NOT NULL CHECK (created_at_unix_ms > 0)
);

INSERT INTO task_pending_approvals_v115 (
    rowid, id, source_task_id, source_node_id, source_transition_branch_key,
    source_session_id, transition_group_id, commentary, materialized_values_json, created_at_unix_ms
)
SELECT
    source.rowid, source.id, (SELECT new_id FROM migration_task_ids WHERE old_id = source.source_task_id),
    source.source_node_id, source.source_transition_branch_key, source.source_session_id,
    source.transition_group_id, source.commentary, source.materialized_values_json,
    source.created_at_unix_ms
FROM task_pending_approvals source;

CREATE TABLE session_workflow_node_associations_v115 (
    session_id TEXT NOT NULL REFERENCES sessions_v115(id) ON DELETE CASCADE,
    node_id BLOB NOT NULL
        CHECK (typeof(node_id) = 'blob' AND length(node_id) = 16 AND node_id != zeroblob(16)),
    transition_branch_key TEXT
        CHECK (transition_branch_key IS NULL OR length(trim(transition_branch_key)) BETWEEN 1 AND 64),
    associated_at_unix_ms INTEGER NOT NULL CHECK (associated_at_unix_ms > 0)
);

INSERT INTO session_workflow_node_associations_v115 (
    rowid, session_id, node_id, transition_branch_key, associated_at_unix_ms
)
SELECT
    source.rowid, source.session_id, source.node_id,
    source.transition_branch_key, source.associated_at_unix_ms
FROM session_workflow_node_associations source;

CREATE TABLE session_prompt_history_entries_v115 (
    sequence INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL REFERENCES sessions_v115(id) ON DELETE CASCADE,
    text TEXT NOT NULL CHECK (trim(text) <> ''),
    created_at_unix_ms INTEGER NOT NULL
);

INSERT INTO session_prompt_history_entries_v115 (
    sequence, session_id, text, created_at_unix_ms
)
SELECT
    source.sequence, source.session_id, source.text,
    source.created_at_unix_ms
FROM session_prompt_history_entries source;

-- Keep the AUTOINCREMENT watermark, including any history entries that were deleted.
UPDATE sqlite_sequence SET seq = max(seq, COALESCE((
    SELECT seq FROM sqlite_sequence WHERE name = 'session_prompt_history_entries'
), 0))
WHERE name = 'session_prompt_history_entries_v115';

INSERT INTO sqlite_sequence (name, seq)
SELECT 'session_prompt_history_entries_v115', seq
FROM sqlite_sequence
WHERE name = 'session_prompt_history_entries'
  AND NOT EXISTS (
      SELECT 1 FROM sqlite_sequence WHERE name = 'session_prompt_history_entries_v115'
  );

CREATE TEMP TABLE migration_task_identity_postcondition (
    value INTEGER NOT NULL CHECK (value = 0)
);

INSERT INTO migration_task_identity_postcondition (value)
SELECT 1
WHERE
    (SELECT count(*) FROM tasks_v115) != (SELECT count(*) FROM tasks)
    OR
    (SELECT count(*) FROM sessions_v115) != (SELECT count(*) FROM sessions)
    OR
    (SELECT count(*) FROM task_comments_v115) != (SELECT count(*) FROM task_comments)
    OR
    (SELECT count(*) FROM task_label_assignments_v115) != (SELECT count(*) FROM task_label_assignments)
    OR
    (SELECT count(*) FROM task_dependencies_v115) != (SELECT count(*) FROM task_dependencies)
    OR
    (SELECT count(*) FROM task_search_documents_v115) != (SELECT count(*) FROM task_search_documents)
    OR
    (SELECT count(*) FROM task_active_fanouts_v115) != (SELECT count(*) FROM task_active_fanouts)
    OR
    (SELECT count(*) FROM task_active_fanout_branches_v115) != (SELECT count(*) FROM task_active_fanout_branches)
    OR
    (SELECT count(*) FROM task_current_nodes_v115) != (SELECT count(*) FROM task_current_nodes)
    OR
    (SELECT count(*) FROM task_pending_approvals_v115) != (SELECT count(*) FROM task_pending_approvals)
    OR
    (SELECT count(*) FROM session_workflow_node_associations_v115) != (SELECT count(*) FROM session_workflow_node_associations)
    OR
    (SELECT count(*) FROM session_prompt_history_entries_v115) != (SELECT count(*) FROM session_prompt_history_entries)
OR EXISTS (
    SELECT 1 FROM sessions source
    JOIN sessions_v115 upgraded ON upgraded.id = source.id
    WHERE source.task_id IS NOT NULL AND upgraded.task_id IS NULL
);

DROP TRIGGER project_labels_assignment_project_update;
DROP TRIGGER session_workflow_node_associations_owner_insert;
DROP TRIGGER session_workflow_node_associations_owner_update;
DROP TRIGGER sessions_task_owner_clear_associations;
DROP TRIGGER sessions_task_owner_insert;
DROP TRIGGER sessions_task_owner_update;
DROP TRIGGER sessions_workspace_project_insert;
DROP TRIGGER sessions_workspace_project_update;
DROP TRIGGER sessions_worktree_workspace_insert;
DROP TRIGGER sessions_worktree_workspace_update;
DROP TRIGGER task_active_fanouts_serial_current_node_insert;
DROP TRIGGER task_active_fanouts_serial_current_node_update;
DROP TRIGGER task_current_nodes_pending_approval_delete;
DROP TRIGGER task_current_nodes_pending_approval_reference_update;
DROP TRIGGER task_current_nodes_prior_transition_parameters_insert;
DROP TRIGGER task_current_nodes_prior_transition_parameters_update;
DROP TRIGGER task_current_nodes_serial_active_fanout_insert;
DROP TRIGGER task_current_nodes_serial_active_fanout_update;
DROP TRIGGER task_current_nodes_task_workflow_insert;
DROP TRIGGER task_current_nodes_task_workflow_update;
DROP TRIGGER task_label_assignments_project_insert;
DROP TRIGGER task_label_assignments_project_update;
DROP TRIGGER task_pending_approvals_choice_insert;
DROP TRIGGER task_pending_approvals_choice_update;
DROP TRIGGER task_pending_approvals_source_current_insert;
DROP TRIGGER task_pending_approvals_source_current_update;
DROP TRIGGER task_search_comment_body_after_update;
DROP TRIGGER task_search_comment_body_before_update;
DROP TRIGGER task_search_comment_delete;
DROP TRIGGER task_search_comment_insert;
DROP TRIGGER task_search_short_id_document_delete;
DROP TRIGGER task_search_short_id_document_insert;
DROP TRIGGER task_search_task_body_after_update;
DROP TRIGGER task_search_task_body_before_update;
DROP TRIGGER task_search_task_delete;
DROP TRIGGER task_search_task_insert;
DROP TRIGGER task_search_task_title_after_update;
DROP TRIGGER task_search_task_title_before_update;
DROP TRIGGER task_search_text_document_delete;
DROP TRIGGER task_search_text_document_insert;
DROP TRIGGER tasks_label_assignment_project_update;
DROP TRIGGER tasks_managed_worktree_context_insert;
DROP TRIGGER tasks_managed_worktree_context_update;
DROP TRIGGER tasks_project_short_id_insert;
DROP TRIGGER tasks_project_short_id_update;
DROP TRIGGER tasks_project_task_seq_insert;
DROP TRIGGER tasks_project_task_seq_update;
DROP TRIGGER tasks_source_workspace_project_insert;
DROP TRIGGER tasks_source_workspace_project_update;
DROP TRIGGER workflow_nodes_current_task_anchor_delete;
DROP TRIGGER workflow_nodes_task_reference_kind_update;
DROP TRIGGER workspaces_child_refs_delete_cleanup;
DROP TRIGGER workspaces_session_project_update;
DROP TRIGGER workspaces_task_source_project_update;
DROP TRIGGER worktrees_managed_task_workspace_update;
DROP TRIGGER worktrees_session_workspace_update;

DROP VIEW workflow_task_status_records;
DROP VIEW task_search_content;
DROP VIEW task_records;

DROP TABLE session_prompt_history_entries;
DROP TABLE session_workflow_node_associations;
DROP TABLE task_pending_approvals;
DROP TABLE task_current_nodes;
DROP TABLE task_active_fanout_branches;
DROP TABLE task_active_fanouts;
DROP TABLE task_search_documents;
DROP TABLE task_dependencies;
DROP TABLE task_label_assignments;
DROP TABLE task_comments;
DROP TABLE sessions;
DROP TABLE tasks;

ALTER TABLE tasks_v115 RENAME TO tasks;
ALTER TABLE sessions_v115 RENAME TO sessions;
ALTER TABLE task_comments_v115 RENAME TO task_comments;
ALTER TABLE task_label_assignments_v115 RENAME TO task_label_assignments;
ALTER TABLE task_dependencies_v115 RENAME TO task_dependencies;
ALTER TABLE task_search_documents_v115 RENAME TO task_search_documents;
ALTER TABLE task_active_fanouts_v115 RENAME TO task_active_fanouts;
ALTER TABLE task_active_fanout_branches_v115 RENAME TO task_active_fanout_branches;
ALTER TABLE task_current_nodes_v115 RENAME TO task_current_nodes;
ALTER TABLE task_pending_approvals_v115 RENAME TO task_pending_approvals;
ALTER TABLE session_workflow_node_associations_v115 RENAME TO session_workflow_node_associations;
ALTER TABLE session_prompt_history_entries_v115 RENAME TO session_prompt_history_entries;

CREATE INDEX session_prompt_history_entries_session_sequence_idx
    ON session_prompt_history_entries(session_id, sequence);

CREATE UNIQUE INDEX session_workflow_node_associations_branch_unique_idx
    ON session_workflow_node_associations(session_id, node_id, transition_branch_key)
    WHERE transition_branch_key IS NOT NULL;

CREATE INDEX session_workflow_node_associations_lookup_idx
    ON session_workflow_node_associations(
        node_id,
        transition_branch_key,
        associated_at_unix_ms DESC,
        session_id DESC
    );

CREATE UNIQUE INDEX session_workflow_node_associations_serial_unique_idx
    ON session_workflow_node_associations(session_id, node_id)
    WHERE transition_branch_key IS NULL;

CREATE INDEX session_workflow_node_associations_session_recency_idx
    ON session_workflow_node_associations(
        session_id,
        associated_at_unix_ms DESC,
        node_id DESC
    );

CREATE UNIQUE INDEX sessions_artifact_relpath_idx ON sessions(artifact_relpath);

CREATE INDEX sessions_project_idx ON sessions(project_id, updated_at_unix_ms DESC);

CREATE UNIQUE INDEX sessions_short_id ON sessions(short_id);

CREATE INDEX sessions_task_activity_idx
    ON sessions(task_id, created_at_unix_ms DESC, CAST('session_started:' || id AS TEXT) DESC)
    WHERE task_id IS NOT NULL;

CREATE INDEX sessions_visible_category_recency_idx
    ON sessions(project_id, COALESCE(category, 'main'), updated_at_unix_ms DESC, id DESC)
    WHERE launch_visible <> 0;

CREATE INDEX sessions_workspace_idx ON sessions(workspace_id, updated_at_unix_ms DESC);

CREATE INDEX sessions_worktree_updated_idx
    ON sessions(worktree_id, updated_at_unix_ms DESC)
    WHERE worktree_id IS NOT NULL;

CREATE INDEX task_comments_task_activity_idx
    ON task_comments(task_id, updated_at_unix_ms DESC, CAST('comment:' || id AS TEXT) DESC);

CREATE INDEX task_comments_task_created_idx
    ON task_comments(task_id, created_at_unix_ms DESC, id DESC);

CREATE INDEX task_current_nodes_entered_by_edge_idx
    ON task_current_nodes(entered_by_edge_id) WHERE entered_by_edge_id IS NOT NULL;

CREATE INDEX task_current_nodes_node_idx
    ON task_current_nodes(node_id);

CREATE UNIQUE INDEX task_current_nodes_parallel_branch_unique_idx
    ON task_current_nodes(task_id, transition_branch_key);

CREATE UNIQUE INDEX task_current_nodes_serial_task_unique_idx
    ON task_current_nodes(task_id)
    WHERE transition_branch_key IS NULL;

CREATE INDEX task_current_nodes_session_idx
    ON task_current_nodes(session_id) WHERE session_id IS NOT NULL;

CREATE INDEX task_dependencies_reverse_idx
    ON task_dependencies(blocked_task_id, blocker_task_id);

CREATE INDEX task_label_assignments_label_task_idx
    ON task_label_assignments(label_id, task_id);

CREATE UNIQUE INDEX task_pending_approvals_parallel_source_unique_idx
    ON task_pending_approvals(source_task_id, source_node_id, source_transition_branch_key);

CREATE UNIQUE INDEX task_pending_approvals_serial_source_unique_idx
    ON task_pending_approvals(source_task_id, source_node_id)
    WHERE source_transition_branch_key IS NULL;

CREATE INDEX task_pending_approvals_source_node_idx
    ON task_pending_approvals(source_node_id);

CREATE INDEX task_pending_approvals_source_session_idx
    ON task_pending_approvals(source_session_id) WHERE source_session_id IS NOT NULL;

CREATE INDEX task_pending_approvals_task_order_idx
    ON task_pending_approvals(source_task_id, created_at_unix_ms, id);

CREATE UNIQUE INDEX task_search_documents_comment_unique
    ON task_search_documents(comment_id)
    WHERE source_kind = 'comment';

CREATE UNIQUE INDEX task_search_documents_task_body_unique
    ON task_search_documents(task_id)
    WHERE source_kind = 'body';

CREATE UNIQUE INDEX task_search_documents_task_short_id_unique
    ON task_search_documents(task_id)
    WHERE source_kind = 'short_id';

CREATE UNIQUE INDEX task_search_documents_task_title_unique
    ON task_search_documents(task_id)
    WHERE source_kind = 'title';

CREATE INDEX tasks_managed_worktree_idx
    ON tasks(managed_worktree_id);

CREATE INDEX tasks_project_workflow_link_idx
    ON tasks(project_workflow_link_id);

CREATE INDEX tasks_project_workflow_link_updated_idx
    ON tasks(project_workflow_link_id, updated_at_unix_ms DESC, id DESC);

CREATE INDEX tasks_short_id_idx
    ON tasks(short_id);

CREATE INDEX tasks_source_workspace_idx
    ON tasks(source_workspace_id);

CREATE VIEW task_records AS
SELECT
    task.id,
    link.project_id,
    task.project_workflow_link_id,
    link.workflow_id,
    task.workflow_revision_seen,
    task.task_seq,
    task.short_id,
    task.title,
    task.body,
    task.source_url,
    task.pr_url,
    task.source_workspace_id,
    task.managed_worktree_id,
    task.pending_initial_managed_branch_name,
    task.execution_target_mode,
    task.execution_target_requested_ref,
    task.execution_target_resolved_ref,
    task.execution_target_commit_oid,
    task.execution_target_provenance,
    task.created_at_unix_ms,
    task.updated_at_unix_ms,
    task.metadata_json
FROM tasks task
JOIN project_workflow_links link ON link.id = task.project_workflow_link_id;

CREATE VIEW task_search_content AS
SELECT
    document.document_id,
    CASE WHEN document.source_kind = 'short_id' THEN task.short_id END AS short_id,
    CASE WHEN document.source_kind = 'title' THEN task.title END AS title,
    CASE WHEN document.source_kind = 'body' THEN task.body END AS body,
    CASE WHEN document.source_kind = 'comment' THEN comment.body END AS comment
FROM task_search_documents document
LEFT JOIN tasks task ON task.id = document.task_id
LEFT JOIN task_comments comment ON comment.id = document.comment_id;

CREATE VIEW workflow_task_status_records AS
WITH current_positions AS (
    SELECT task_id, node_id, scheduling_state, interruption_reason FROM task_current_nodes
), status_inputs AS (
    SELECT
        task.id AS task_id,
        EXISTS (
            SELECT 1 FROM current_positions position
            JOIN workflow_nodes node ON node.id = position.node_id
            WHERE position.task_id = task.id AND node.kind = 'terminal'
        ) AS has_done,
        EXISTS (
            SELECT 1 FROM task_pending_approvals approval WHERE approval.source_task_id = task.id
        ) AS has_waiting_approval,
        EXISTS (
            SELECT 1 FROM current_positions position
            WHERE position.task_id = task.id AND position.scheduling_state = 'interrupted'
        ) AS has_interrupted,
        EXISTS (
            SELECT 1 FROM current_positions position
            WHERE position.task_id = task.id AND position.scheduling_state = 'interrupted'
              AND position.interruption_reason NOT IN ('user_interrupt', 'workflow_runtime_canceled')
        ) AS has_interrupted_attention,
        EXISTS (
            SELECT 1 FROM current_positions position
            JOIN workflow_nodes node ON node.id = position.node_id
            WHERE position.task_id = task.id AND node.kind = 'start'
        ) AS has_backlog
    FROM task_records task
)
SELECT
    task.id AS task_id,
    CAST(input.has_done AS INTEGER) AS is_done,
    CASE
        WHEN input.has_done THEN 'done'
        WHEN input.has_waiting_approval THEN 'waiting_approval'
        WHEN input.has_interrupted THEN 'interrupted'
        WHEN input.has_backlog THEN 'backlog'
        ELSE 'active'
    END AS kind,
    COALESCE((
        SELECT json_group_array(kent_graph_entity_id_text_v1(node_id))
        FROM (
            SELECT position.node_id FROM current_positions position
            WHERE position.task_id = task.id
            ORDER BY position.node_id
        )
    ), '[]') AS node_ids_json,
    COALESCE((
        SELECT json_group_array(attention_type)
        FROM (
            SELECT 'approval' AS attention_type WHERE input.has_waiting_approval
            UNION
            SELECT 'interrupted' WHERE input.has_interrupted_attention
            ORDER BY attention_type
        )
    ), '[]') AS attention_types_json
FROM task_records task
JOIN status_inputs input ON input.task_id = task.id;

-- +goose StatementBegin
CREATE TRIGGER project_labels_assignment_project_update
BEFORE UPDATE OF project_id ON project_labels
FOR EACH ROW
WHEN EXISTS (
    SELECT 1
    FROM task_label_assignments tla
    JOIN tasks t ON t.id = tla.task_id
    JOIN project_workflow_links pwl ON pwl.id = t.project_workflow_link_id
    WHERE tla.label_id = OLD.id
      AND pwl.project_id != NEW.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'assigned label must stay within the task project');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER session_workflow_node_associations_owner_insert
BEFORE INSERT ON session_workflow_node_associations
FOR EACH ROW
WHEN NOT EXISTS (
    SELECT 1
    FROM sessions session
    JOIN task_records task ON task.id = session.task_id
    JOIN workflow_nodes node ON node.id = NEW.node_id
    WHERE session.id = NEW.session_id
      AND node.workflow_id = task.workflow_id
)
BEGIN
    SELECT RAISE(ABORT, 'session node association must belong to owning task workflow');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER session_workflow_node_associations_owner_update
BEFORE UPDATE OF session_id, node_id ON session_workflow_node_associations
FOR EACH ROW
WHEN NOT EXISTS (
    SELECT 1
    FROM sessions session
    JOIN task_records task ON task.id = session.task_id
    JOIN workflow_nodes node ON node.id = NEW.node_id
    WHERE session.id = NEW.session_id
      AND node.workflow_id = task.workflow_id
)
BEGIN
    SELECT RAISE(ABORT, 'session node association must belong to owning task workflow');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER sessions_task_owner_clear_associations
AFTER UPDATE OF task_id ON sessions
FOR EACH ROW
WHEN NEW.task_id IS NULL
BEGIN
    DELETE FROM session_workflow_node_associations
    WHERE session_id = NEW.id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER sessions_task_owner_insert
BEFORE INSERT ON sessions
FOR EACH ROW
WHEN NEW.task_id IS NOT NULL
AND NOT EXISTS (
    SELECT 1 FROM task_records task
    WHERE task.id = NEW.task_id AND task.project_id = NEW.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'session task owner must belong to session project');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER sessions_task_owner_update
BEFORE UPDATE OF task_id, project_id ON sessions
FOR EACH ROW
WHEN NEW.task_id IS NOT NULL
AND NOT EXISTS (
    SELECT 1 FROM task_records task
    WHERE task.id = NEW.task_id AND task.project_id = NEW.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'session task owner must belong to session project');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER sessions_workspace_project_insert
BEFORE INSERT ON sessions
FOR EACH ROW
WHEN NEW.workspace_id IS NOT NULL
AND NOT EXISTS (
    SELECT 1 FROM workspaces w
    WHERE w.id = NEW.workspace_id AND w.project_id = NEW.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'session workspace must belong to project');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER sessions_workspace_project_update
BEFORE UPDATE OF project_id, workspace_id ON sessions
FOR EACH ROW
WHEN NEW.workspace_id IS NOT NULL
AND NOT EXISTS (
    SELECT 1 FROM workspaces w
    WHERE w.id = NEW.workspace_id AND w.project_id = NEW.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'session workspace must belong to project');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER sessions_worktree_workspace_insert
BEFORE INSERT ON sessions
FOR EACH ROW
WHEN NEW.worktree_id IS NOT NULL
AND (
    NEW.workspace_id IS NULL
    OR NOT EXISTS (
        SELECT 1 FROM worktrees wt
        WHERE wt.id = NEW.worktree_id AND wt.workspace_id = NEW.workspace_id
    )
)
BEGIN
    SELECT RAISE(ABORT, 'session worktree must belong to session workspace');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER sessions_worktree_workspace_update
BEFORE UPDATE OF workspace_id, worktree_id ON sessions
FOR EACH ROW
WHEN NEW.worktree_id IS NOT NULL
AND (
    NEW.workspace_id IS NULL
    OR NOT EXISTS (
        SELECT 1 FROM worktrees wt
        WHERE wt.id = NEW.worktree_id AND wt.workspace_id = NEW.workspace_id
    )
)
BEGIN
    SELECT RAISE(ABORT, 'session worktree must belong to session workspace');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_active_fanouts_serial_current_node_insert
BEFORE INSERT ON task_active_fanouts
FOR EACH ROW
WHEN EXISTS (
    SELECT 1
    FROM task_current_nodes current_node
    WHERE current_node.task_id = NEW.task_id
      AND current_node.transition_branch_key IS NULL
)
BEGIN
    SELECT RAISE(ABORT, 'active fan-out cannot coexist with serial current node');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_active_fanouts_serial_current_node_update
BEFORE UPDATE OF task_id ON task_active_fanouts
FOR EACH ROW
WHEN EXISTS (
    SELECT 1
    FROM task_current_nodes current_node
    WHERE current_node.task_id = NEW.task_id
      AND current_node.transition_branch_key IS NULL
)
BEGIN
    SELECT RAISE(ABORT, 'active fan-out cannot coexist with serial current node');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_current_nodes_pending_approval_delete
BEFORE DELETE ON task_current_nodes
FOR EACH ROW
WHEN EXISTS (
    SELECT 1 FROM task_pending_approvals approval
    WHERE approval.source_task_id = OLD.task_id
      AND approval.source_node_id = OLD.node_id
      AND approval.source_transition_branch_key IS OLD.transition_branch_key
)
BEGIN
    SELECT RAISE(ABORT, 'current node with pending approval cannot be deleted');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_current_nodes_pending_approval_reference_update
BEFORE UPDATE OF task_id, node_id, transition_branch_key ON task_current_nodes
FOR EACH ROW
WHEN EXISTS (
    SELECT 1 FROM task_pending_approvals approval
    WHERE approval.source_task_id = OLD.task_id
      AND approval.source_node_id = OLD.node_id
      AND approval.source_transition_branch_key IS OLD.transition_branch_key
)
BEGIN
    SELECT RAISE(ABORT, 'current node with pending approval cannot change identity');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_current_nodes_prior_transition_parameters_insert
BEFORE INSERT ON task_current_nodes
FOR EACH ROW
WHEN json_type(NEW.prior_node_values_json, '$.transition_parameters') IS NOT 'object'
  OR json(json_remove(NEW.prior_node_values_json, '$.transition_parameters')) != '{}'
BEGIN
    SELECT RAISE(ABORT, 'current node prior values must contain exactly one Transition parameter object');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_current_nodes_prior_transition_parameters_update
BEFORE UPDATE OF prior_node_values_json ON task_current_nodes
FOR EACH ROW
WHEN json_type(NEW.prior_node_values_json, '$.transition_parameters') IS NOT 'object'
  OR json(json_remove(NEW.prior_node_values_json, '$.transition_parameters')) != '{}'
BEGIN
    SELECT RAISE(ABORT, 'current node prior values must contain exactly one Transition parameter object');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_current_nodes_serial_active_fanout_insert
BEFORE INSERT ON task_current_nodes
FOR EACH ROW
WHEN NEW.transition_branch_key IS NULL
AND EXISTS (
    SELECT 1
    FROM task_active_fanouts fanout
    WHERE fanout.task_id = NEW.task_id
)
BEGIN
    SELECT RAISE(ABORT, 'serial current node cannot coexist with active fan-out');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_current_nodes_serial_active_fanout_update
BEFORE UPDATE OF task_id, transition_branch_key ON task_current_nodes
FOR EACH ROW
WHEN NEW.transition_branch_key IS NULL
AND EXISTS (
    SELECT 1
    FROM task_active_fanouts fanout
    WHERE fanout.task_id = NEW.task_id
)
BEGIN
    SELECT RAISE(ABORT, 'serial current node cannot coexist with active fan-out');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_current_nodes_task_workflow_insert
BEFORE INSERT ON task_current_nodes
FOR EACH ROW
WHEN NOT EXISTS (
    SELECT 1
    FROM task_records task
    JOIN workflow_nodes node ON node.id = NEW.node_id
    WHERE task.id = NEW.task_id
      AND node.workflow_id = task.workflow_id
)
BEGIN
    SELECT RAISE(ABORT, 'current node must belong to task workflow');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_current_nodes_task_workflow_update
BEFORE UPDATE OF task_id, node_id ON task_current_nodes
FOR EACH ROW
WHEN NOT EXISTS (
    SELECT 1
    FROM task_records task
    JOIN workflow_nodes node ON node.id = NEW.node_id
    WHERE task.id = NEW.task_id
      AND node.workflow_id = task.workflow_id
)
BEGIN
    SELECT RAISE(ABORT, 'current node must belong to task workflow');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_label_assignments_project_insert
BEFORE INSERT ON task_label_assignments
FOR EACH ROW
WHEN NOT EXISTS (
    SELECT 1
    FROM tasks t
    JOIN project_workflow_links pwl ON pwl.id = t.project_workflow_link_id
    JOIN project_labels pl ON pl.id = NEW.label_id
    WHERE t.id = NEW.task_id
      AND pwl.project_id = pl.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'task label assignment must stay within one project');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_label_assignments_project_update
BEFORE UPDATE OF task_id, label_id ON task_label_assignments
FOR EACH ROW
WHEN NOT EXISTS (
    SELECT 1
    FROM tasks t
    JOIN project_workflow_links pwl ON pwl.id = t.project_workflow_link_id
    JOIN project_labels pl ON pl.id = NEW.label_id
    WHERE t.id = NEW.task_id
      AND pwl.project_id = pl.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'task label assignment must stay within one project');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_pending_approvals_choice_insert
BEFORE INSERT ON task_pending_approvals
FOR EACH ROW
WHEN NOT EXISTS (
    SELECT 1 FROM workflow_transition_groups transition_group
    WHERE transition_group.id = NEW.transition_group_id
      AND transition_group.source_node_id = NEW.source_node_id
)
BEGIN
    SELECT RAISE(ABORT, 'pending approval transition must belong to its source node');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_pending_approvals_choice_update
BEFORE UPDATE OF transition_group_id, source_node_id ON task_pending_approvals
FOR EACH ROW
WHEN NOT EXISTS (
    SELECT 1 FROM workflow_transition_groups transition_group
    WHERE transition_group.id = NEW.transition_group_id
      AND transition_group.source_node_id = NEW.source_node_id
)
BEGIN
    SELECT RAISE(ABORT, 'pending approval transition must belong to its source node');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_pending_approvals_source_current_insert
BEFORE INSERT ON task_pending_approvals
FOR EACH ROW
WHEN NOT EXISTS (
    SELECT 1 FROM task_current_nodes current_node
    WHERE current_node.task_id = NEW.source_task_id
      AND current_node.node_id = NEW.source_node_id
      AND current_node.transition_branch_key IS NEW.source_transition_branch_key
)
BEGIN
    SELECT RAISE(ABORT, 'pending approval source must be a current node');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_pending_approvals_source_current_update
BEFORE UPDATE OF source_task_id, source_node_id, source_transition_branch_key ON task_pending_approvals
FOR EACH ROW
WHEN NOT EXISTS (
    SELECT 1 FROM task_current_nodes current_node
    WHERE current_node.task_id = NEW.source_task_id
      AND current_node.node_id = NEW.source_node_id
      AND current_node.transition_branch_key IS NEW.source_transition_branch_key
)
BEGIN
    SELECT RAISE(ABORT, 'pending approval source must be a current node');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_search_comment_body_after_update
AFTER UPDATE OF body ON task_comments
BEGIN
    INSERT INTO task_search_fts(rowid, title, body, comment)
    SELECT document_id, NULL, NULL, NEW.body
    FROM task_search_documents
    WHERE comment_id = NEW.id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_search_comment_body_before_update
BEFORE UPDATE OF body ON task_comments
BEGIN
    INSERT INTO task_search_fts(task_search_fts, rowid, title, body, comment)
    SELECT 'delete', document_id, NULL, NULL, OLD.body
    FROM task_search_documents
    WHERE comment_id = OLD.id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_search_comment_delete
BEFORE DELETE ON task_comments
BEGIN
    DELETE FROM task_search_documents
    WHERE comment_id = OLD.id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_search_comment_insert
AFTER INSERT ON task_comments
BEGIN
    INSERT INTO task_search_documents (source_kind, comment_id)
    VALUES ('comment', NEW.id);
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_search_short_id_document_delete
BEFORE DELETE ON task_search_documents
WHEN OLD.source_kind = 'short_id'
BEGIN
    INSERT INTO task_search_short_id_fts(task_search_short_id_fts, rowid, short_id)
    SELECT 'delete', document_id, short_id
    FROM task_search_content
    WHERE document_id = OLD.document_id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_search_short_id_document_insert
AFTER INSERT ON task_search_documents
WHEN NEW.source_kind = 'short_id'
BEGIN
    INSERT INTO task_search_short_id_fts(rowid, short_id)
    SELECT document_id, short_id
    FROM task_search_content
    WHERE document_id = NEW.document_id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_search_task_body_after_update
AFTER UPDATE OF body ON tasks
BEGIN
    INSERT INTO task_search_fts(rowid, title, body, comment)
    SELECT document_id, NULL, NEW.body, NULL
    FROM task_search_documents
    WHERE task_id = NEW.id
      AND source_kind = 'body';
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_search_task_body_before_update
BEFORE UPDATE OF body ON tasks
BEGIN
    INSERT INTO task_search_fts(task_search_fts, rowid, title, body, comment)
    SELECT 'delete', document_id, NULL, OLD.body, NULL
    FROM task_search_documents
    WHERE task_id = OLD.id
      AND source_kind = 'body';
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_search_task_delete
BEFORE DELETE ON tasks
BEGIN
    DELETE FROM task_search_documents
    WHERE task_id = OLD.id
       OR comment_id IN (
            SELECT id
            FROM task_comments
            WHERE task_id = OLD.id
       );
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_search_task_insert
AFTER INSERT ON tasks
BEGIN
    INSERT INTO task_search_documents (source_kind, task_id)
    VALUES ('short_id', NEW.id), ('title', NEW.id), ('body', NEW.id);
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_search_task_title_after_update
AFTER UPDATE OF title ON tasks
BEGIN
    INSERT INTO task_search_fts(rowid, title, body, comment)
    SELECT document_id, NEW.title, NULL, NULL
    FROM task_search_documents
    WHERE task_id = NEW.id
      AND source_kind = 'title';
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_search_task_title_before_update
BEFORE UPDATE OF title ON tasks
BEGIN
    INSERT INTO task_search_fts(task_search_fts, rowid, title, body, comment)
    SELECT 'delete', document_id, OLD.title, NULL, NULL
    FROM task_search_documents
    WHERE task_id = OLD.id
      AND source_kind = 'title';
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_search_text_document_delete
BEFORE DELETE ON task_search_documents
WHEN OLD.source_kind != 'short_id'
BEGIN
    INSERT INTO task_search_fts(task_search_fts, rowid, title, body, comment)
    SELECT 'delete', document_id, title, body, comment
    FROM task_search_content
    WHERE document_id = OLD.document_id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER task_search_text_document_insert
AFTER INSERT ON task_search_documents
WHEN NEW.source_kind != 'short_id'
BEGIN
    INSERT INTO task_search_fts(rowid, title, body, comment)
    SELECT document_id, title, body, comment
    FROM task_search_content
    WHERE document_id = NEW.document_id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER tasks_label_assignment_project_update
BEFORE UPDATE OF project_workflow_link_id ON tasks
FOR EACH ROW
WHEN EXISTS (
    SELECT 1
    FROM task_label_assignments tla
    JOIN project_labels pl ON pl.id = tla.label_id
    JOIN project_workflow_links pwl ON pwl.id = NEW.project_workflow_link_id
    WHERE tla.task_id = OLD.id
      AND pl.project_id != pwl.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'task labels must stay within the task project');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER tasks_managed_worktree_context_insert
BEFORE INSERT ON tasks
FOR EACH ROW
WHEN NEW.managed_worktree_id IS NOT NULL
 AND NOT EXISTS (
    SELECT 1
    FROM worktrees wt
    JOIN workspaces source_workspace ON source_workspace.id = NEW.source_workspace_id
    JOIN project_workflow_links pwl ON pwl.id = NEW.project_workflow_link_id
    WHERE wt.id = NEW.managed_worktree_id
      AND wt.workspace_id = NEW.source_workspace_id
      AND source_workspace.project_id = pwl.project_id
 )
BEGIN
    SELECT RAISE(ABORT, 'managed worktree must belong to task source workspace');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER tasks_managed_worktree_context_update
BEFORE UPDATE OF project_workflow_link_id, source_workspace_id, managed_worktree_id ON tasks
FOR EACH ROW
WHEN NEW.managed_worktree_id IS NOT NULL
 AND NOT EXISTS (
    SELECT 1
    FROM worktrees wt
    JOIN workspaces source_workspace ON source_workspace.id = NEW.source_workspace_id
    JOIN project_workflow_links pwl ON pwl.id = NEW.project_workflow_link_id
    WHERE wt.id = NEW.managed_worktree_id
      AND wt.workspace_id = NEW.source_workspace_id
      AND source_workspace.project_id = pwl.project_id
 )
BEGIN
    SELECT RAISE(ABORT, 'managed worktree must belong to task source workspace');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER tasks_project_short_id_insert
BEFORE INSERT ON tasks
FOR EACH ROW
WHEN EXISTS (
    SELECT 1
    FROM tasks existing
    JOIN project_workflow_links existing_link ON existing_link.id = existing.project_workflow_link_id
    JOIN project_workflow_links new_link ON new_link.id = NEW.project_workflow_link_id
    WHERE existing_link.project_id = new_link.project_id
      AND existing.short_id = NEW.short_id
)
BEGIN
    SELECT RAISE(ABORT, 'task short id must be unique within project');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER tasks_project_short_id_update
BEFORE UPDATE OF project_workflow_link_id, short_id ON tasks
FOR EACH ROW
WHEN EXISTS (
    SELECT 1
    FROM tasks existing
    JOIN project_workflow_links existing_link ON existing_link.id = existing.project_workflow_link_id
    JOIN project_workflow_links new_link ON new_link.id = NEW.project_workflow_link_id
    WHERE existing.id != OLD.id
      AND existing_link.project_id = new_link.project_id
      AND existing.short_id = NEW.short_id
)
BEGIN
    SELECT RAISE(ABORT, 'task short id must be unique within project');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER tasks_project_task_seq_insert
BEFORE INSERT ON tasks
FOR EACH ROW
WHEN EXISTS (
    SELECT 1
    FROM tasks existing
    JOIN project_workflow_links existing_link ON existing_link.id = existing.project_workflow_link_id
    JOIN project_workflow_links new_link ON new_link.id = NEW.project_workflow_link_id
    WHERE existing_link.project_id = new_link.project_id
      AND existing.task_seq = NEW.task_seq
)
BEGIN
    SELECT RAISE(ABORT, 'task sequence must be unique within project');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER tasks_project_task_seq_update
BEFORE UPDATE OF project_workflow_link_id, task_seq ON tasks
FOR EACH ROW
WHEN EXISTS (
    SELECT 1
    FROM tasks existing
    JOIN project_workflow_links existing_link ON existing_link.id = existing.project_workflow_link_id
    JOIN project_workflow_links new_link ON new_link.id = NEW.project_workflow_link_id
    WHERE existing.id != OLD.id
      AND existing_link.project_id = new_link.project_id
      AND existing.task_seq = NEW.task_seq
)
BEGIN
    SELECT RAISE(ABORT, 'task sequence must be unique within project');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER tasks_source_workspace_project_insert
BEFORE INSERT ON tasks
FOR EACH ROW
WHEN NEW.source_workspace_id IS NOT NULL
 AND NOT EXISTS (
    SELECT 1
    FROM workspaces w
    JOIN project_workflow_links pwl ON pwl.id = NEW.project_workflow_link_id
    WHERE w.id = NEW.source_workspace_id
      AND w.project_id = pwl.project_id
 )
BEGIN
    SELECT RAISE(ABORT, 'source workspace must belong to task project');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER tasks_source_workspace_project_update
BEFORE UPDATE OF project_workflow_link_id, source_workspace_id ON tasks
FOR EACH ROW
WHEN NEW.source_workspace_id IS NOT NULL
 AND NOT EXISTS (
    SELECT 1
    FROM workspaces w
    JOIN project_workflow_links pwl ON pwl.id = NEW.project_workflow_link_id
    WHERE w.id = NEW.source_workspace_id
      AND w.project_id = pwl.project_id
 )
BEGIN
    SELECT RAISE(ABORT, 'source workspace must belong to task project');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER workflow_nodes_current_task_anchor_delete
BEFORE DELETE ON workflow_nodes
FOR EACH ROW
WHEN EXISTS (
    SELECT 1 FROM task_pending_approvals approval WHERE approval.source_node_id = OLD.id
)
BEGIN
    SELECT RAISE(ABORT, 'workflow node has current task references');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER workflow_nodes_task_reference_kind_update
BEFORE UPDATE OF kind ON workflow_nodes
FOR EACH ROW
WHEN NEW.kind != OLD.kind AND (
    EXISTS (SELECT 1 FROM task_current_nodes current_node WHERE current_node.node_id = OLD.id)
    OR EXISTS (SELECT 1 FROM task_pending_approvals approval WHERE approval.source_node_id = OLD.id)
)
BEGIN
    SELECT RAISE(ABORT, 'workflow node kind changes are blocked for nodes referenced by current task state');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER workspaces_child_refs_delete_cleanup
BEFORE DELETE ON workspaces
FOR EACH ROW
BEGIN
    UPDATE sessions
    SET worktree_id = NULL
    WHERE workspace_id = OLD.id
      AND worktree_id IN (
          SELECT wt.id
          FROM worktrees wt
          WHERE wt.workspace_id = OLD.id
      );

    UPDATE tasks
    SET managed_worktree_id = NULL
    WHERE source_workspace_id = OLD.id
      AND managed_worktree_id IN (
          SELECT wt.id
          FROM worktrees wt
          WHERE wt.workspace_id = OLD.id
      );
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER workspaces_session_project_update
BEFORE UPDATE OF id, project_id ON workspaces
FOR EACH ROW
WHEN EXISTS (
    SELECT 1
    FROM sessions s
    WHERE s.workspace_id = OLD.id
      AND (
          OLD.id != NEW.id
          OR s.project_id != NEW.project_id
      )
)
BEGIN
    SELECT RAISE(ABORT, 'session workspace must belong to project');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER workspaces_task_source_project_update
BEFORE UPDATE OF id, project_id ON workspaces
FOR EACH ROW
WHEN EXISTS (
    SELECT 1
    FROM tasks t
    JOIN project_workflow_links pwl ON pwl.id = t.project_workflow_link_id
    WHERE t.source_workspace_id = OLD.id
      AND (
          OLD.id != NEW.id
          OR pwl.project_id != NEW.project_id
      )
)
BEGIN
    SELECT RAISE(ABORT, 'source workspace must belong to task project');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER worktrees_managed_task_workspace_update
BEFORE UPDATE OF id, workspace_id ON worktrees
FOR EACH ROW
WHEN EXISTS (
    SELECT 1
    FROM tasks t
    WHERE t.managed_worktree_id = OLD.id
      AND (
          OLD.id != NEW.id
          OR t.source_workspace_id IS NULL
          OR t.source_workspace_id != NEW.workspace_id
      )
)
BEGIN
    SELECT RAISE(ABORT, 'managed worktree must belong to task source workspace');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER worktrees_session_workspace_update
BEFORE UPDATE OF id, workspace_id ON worktrees
FOR EACH ROW
WHEN EXISTS (
    SELECT 1
    FROM sessions s
    WHERE s.worktree_id = OLD.id
      AND (
          OLD.id != NEW.id
          OR s.workspace_id IS NULL
          OR s.workspace_id != NEW.workspace_id
      )
)
BEGIN
    SELECT RAISE(ABORT, 'session worktree must belong to session workspace');
END;
-- +goose StatementEnd

INSERT INTO migration_task_identity_postcondition (value)
SELECT 1 FROM pragma_foreign_key_check;

-- Each FTS index holds a different subset of the shared content table.
INSERT INTO task_search_fts (task_search_fts) VALUES ('integrity-check');
INSERT INTO task_search_short_id_fts (task_search_short_id_fts) VALUES ('integrity-check');

DROP TABLE migration_task_identity_postcondition;
DROP TABLE migration_task_ids;
