package metadata

import "testing"

func TestTaskSearchDocumentTriggersCreateAndSynchronizeCanonicalSources(t *testing.T) {
	store, _, binding := newMetadataTestStore(t)
	now := int64(1)
	seedWorkflowGraph(t, store.db, binding.ProjectID, now)
	insertTaskSearchTestTask(t, store.db, "task-mutation", 1, "KNT-1", "task create title koala", "task create body llama", now)
	if _, err := store.db.Exec(`
INSERT INTO task_comments (id, task_id, body, author_kind, author_id, created_at_unix_ms, updated_at_unix_ms)
VALUES ('comment-mutation', X'0076a80d32e94f8fbc24d185c6ca3f87', 'comment create otter', 'user', 'operator', ?, ?)`, now, now); err != nil {
		t.Fatalf("insert task comment: %v", err)
	}
	assertTaskSearchShortIDSearchable(t, store.db, "knt-1", "task-mutation")
	assertTaskSearchSourceSearchable(t, store.db, "create title koala", "title", "task-mutation")
	assertTaskSearchSourceSearchable(t, store.db, "create body llama", "body", "task-mutation")
	assertTaskSearchSourceSearchable(t, store.db, "create otter", "comment", "comment-mutation")
	assertTaskSearchInvariants(t, store.db)

	if _, err := store.db.Exec(`UPDATE tasks SET title = 'task update title mongoose', body = 'task update body narwhal' WHERE id = X'0076a80d32e94f8fbc24d185c6ca3f87'`); err != nil {
		t.Fatalf("update task sources: %v", err)
	}
	if _, err := store.db.Exec(`UPDATE task_comments SET body = 'comment update puffin' WHERE id = 'comment-mutation'`); err != nil {
		t.Fatalf("update Comment source: %v", err)
	}
	for _, query := range []string{"create title koala", "create body llama", "create otter"} {
		assertTaskSearchSourceNotSearchable(t, store.db, query)
	}
	assertTaskSearchSourceSearchable(t, store.db, "update title mongoose", "title", "task-mutation")
	assertTaskSearchSourceSearchable(t, store.db, "update body narwhal", "body", "task-mutation")
	assertTaskSearchSourceSearchable(t, store.db, "update puffin", "comment", "comment-mutation")

	if _, err := store.db.Exec(`DELETE FROM task_comments WHERE id = 'comment-mutation'`); err != nil {
		t.Fatalf("delete Comment: %v", err)
	}
	assertTaskSearchSourceNotSearchable(t, store.db, "update puffin")
	assertTaskSearchInvariants(t, store.db)
	if _, err := store.db.Exec(`DELETE FROM tasks WHERE id = X'0076a80d32e94f8fbc24d185c6ca3f87'`); err != nil {
		t.Fatalf("delete Task: %v", err)
	}
	assertTaskSearchShortIDNotSearchable(t, store.db, "knt-1")
	for _, query := range []string{"update title mongoose", "update body narwhal"} {
		assertTaskSearchSourceNotSearchable(t, store.db, query)
	}
	assertTaskSearchInvariants(t, store.db)
}

func TestTaskSearchMappingRejectsInvalidOrDuplicateCanonicalSources(t *testing.T) {
	store, _, binding := newMetadataTestStore(t)
	now := int64(1)
	seedWorkflowGraph(t, store.db, binding.ProjectID, now)
	insertTaskSearchTestTask(t, store.db, "task-1", 1, "KNT-1", "title", "body", now)
	if _, err := store.db.Exec(`
INSERT INTO task_comments (id, task_id, body, author_kind, author_id, created_at_unix_ms, updated_at_unix_ms)
VALUES ('comment-1', X'7afaa346b4bf42bf9dc21e9ae8098874', 'comment', 'user', 'operator', ?, ?)`, now, now); err != nil {
		t.Fatalf("insert Comment: %v", err)
	}
	for _, statement := range []string{
		`INSERT INTO task_search_documents (source_kind, task_id, comment_id) VALUES ('title', X'7afaa346b4bf42bf9dc21e9ae8098874', 'comment-1')`,
		`INSERT INTO task_search_documents (source_kind, task_id) VALUES ('comment', X'7afaa346b4bf42bf9dc21e9ae8098874')`,
		`INSERT INTO task_search_documents (source_kind, comment_id) VALUES ('body', 'comment-1')`,
		`INSERT INTO task_search_documents (source_kind, task_id) VALUES ('short_id', X'7afaa346b4bf42bf9dc21e9ae8098874')`,
		`INSERT INTO task_search_documents (source_kind, task_id) VALUES ('title', X'7afaa346b4bf42bf9dc21e9ae8098874')`,
		`INSERT INTO task_search_documents (source_kind, task_id) VALUES ('body', X'7afaa346b4bf42bf9dc21e9ae8098874')`,
		`INSERT INTO task_search_documents (source_kind, comment_id) VALUES ('comment', 'comment-1')`,
	} {
		assertTaskSearchConstraint(t, store.db, statement)
	}
	assertTaskSearchInvariants(t, store.db)
}

func TestTaskSearchIndexFailuresRollBackCanonicalWrites(t *testing.T) {
	store, _, binding := newMetadataTestStore(t)
	now := int64(1)
	seedWorkflowGraph(t, store.db, binding.ProjectID, now)
	insertTaskSearchTestTask(t, store.db, "task-stable", 1, "KNT-1", "stable title", "stable body", now)
	if _, err := store.db.Exec(`CREATE TRIGGER test_task_search_mapping_failure
BEFORE INSERT ON task_search_documents
BEGIN
    SELECT RAISE(ABORT, 'forced task-search mapping failure');
END`); err != nil {
		t.Fatalf("create mapping failure trigger: %v", err)
	}
	t.Cleanup(func() {
		_, _ = store.db.Exec(`DROP TRIGGER IF EXISTS test_task_search_mapping_failure`)
	})
	if _, err := store.db.Exec(`INSERT INTO tasks (
    id, project_workflow_link_id, workflow_revision_seen, task_seq, short_id, title, body,
    created_at_unix_ms, updated_at_unix_ms, metadata_json
) VALUES (X'ce3b873330ba4831bd1d536056ad2ed7', 'link-1', 1, 2, 'KNT-2', 'mapping failure title', 'mapping failure body', ?, ?, '{}')`, now, now); err == nil {
		t.Fatal("Task create succeeded despite mapping failure")
	}
	assertTaskSearchTaskAbsent(t, store.db, "task-mapping-failure")
	if _, err := store.db.Exec(`
INSERT INTO task_comments (id, task_id, body, author_kind, author_id, created_at_unix_ms, updated_at_unix_ms)
VALUES ('comment-mapping-failure', X'541b1d5ec5f54f75b64f67f2f02ae800', 'mapping failure comment', 'user', 'operator', ?, ?)`, now, now); err == nil {
		t.Fatal("Comment create succeeded despite mapping failure")
	}
	assertTaskSearchCommentAbsent(t, store.db, "comment-mapping-failure")
	assertTaskSearchInvariants(t, store.db)
}

func TestTaskSearchShortIDFTSFailuresRollBackTaskMutations(t *testing.T) {
	store, _, binding := newMetadataTestStore(t)
	now := int64(1)
	seedWorkflowGraph(t, store.db, binding.ProjectID, now)
	insertTaskSearchTestTask(t, store.db, "task-short-id-stable", 1, "KNT-1", "stable title", "stable body", now)

	t.Run("Task create", func(t *testing.T) {
		tx, err := store.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatalf("begin Task create transaction: %v", err)
		}
		if _, err := tx.Exec(`DROP TABLE task_search_short_id_fts`); err != nil {
			_ = tx.Rollback()
			t.Fatalf("drop Short ID FTS table: %v", err)
		}
		if _, err := tx.Exec(`INSERT INTO tasks (
    id, project_workflow_link_id, workflow_revision_seen, task_seq, short_id, title, body,
    created_at_unix_ms, updated_at_unix_ms, metadata_json
) VALUES (X'258eb1029a0f466db8b9b1a05e482048', 'link-1', 1, 2, 'KNT-2', 'title', 'body', ?, ?, '{}')`, now, now); err == nil {
			_ = tx.Rollback()
			t.Fatal("Task create succeeded despite missing Short ID FTS")
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("roll back failed Task create: %v", err)
		}
		assertTaskSearchTaskAbsent(t, store.db, "task-short-id-create-failure")
	})

	t.Run("Task delete", func(t *testing.T) {
		tx, err := store.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatalf("begin Task delete transaction: %v", err)
		}
		if _, err := tx.Exec(`DROP TABLE task_search_short_id_fts`); err != nil {
			_ = tx.Rollback()
			t.Fatalf("drop Short ID FTS table: %v", err)
		}
		if _, err := tx.Exec(`DELETE FROM tasks WHERE id = X'140255d0a3484666a764dc92dee9f34d'`); err == nil {
			_ = tx.Rollback()
			t.Fatal("Task delete succeeded despite missing Short ID FTS")
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("roll back failed Task delete: %v", err)
		}
		assertTaskSearchShortIDSearchable(t, store.db, "knt-1", "task-short-id-stable")
	})
}

func TestTaskSearchFTSFailuresRollBackCanonicalMutations(t *testing.T) {
	store, _, binding := newMetadataTestStore(t)
	now := int64(1)
	seedWorkflowGraph(t, store.db, binding.ProjectID, now)
	insertTaskSearchTestTask(t, store.db, "task-fts-failure", 1, "KNT-1", "fts original title", "fts original body", now)
	if _, err := store.db.Exec(`
INSERT INTO task_comments (id, task_id, body, author_kind, author_id, created_at_unix_ms, updated_at_unix_ms)
VALUES ('comment-fts-failure', X'7dd5860bf81a4c5ba466b2f9a69499e1', 'fts original comment', 'user', 'operator', ?, ?)`, now, now); err != nil {
		t.Fatalf("create FTS failure Comment: %v", err)
	}
	for _, mutation := range []struct {
		name      string
		statement string
	}{
		{name: "Task title update", statement: `UPDATE tasks SET title = 'fts changed title' WHERE id = X'7dd5860bf81a4c5ba466b2f9a69499e1'`},
		{name: "Task body update", statement: `UPDATE tasks SET body = 'fts changed body' WHERE id = X'7dd5860bf81a4c5ba466b2f9a69499e1'`},
		{name: "Comment body update", statement: `UPDATE task_comments SET body = 'fts changed comment' WHERE id = 'comment-fts-failure'`},
		{name: "Comment delete", statement: `DELETE FROM task_comments WHERE id = 'comment-fts-failure'`},
		{name: "Task delete", statement: `DELETE FROM tasks WHERE id = X'7dd5860bf81a4c5ba466b2f9a69499e1'`},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			tx, err := store.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatalf("begin transaction: %v", err)
			}
			if _, err := tx.Exec(`DROP TABLE task_search_fts`); err != nil {
				t.Fatalf("drop FTS table: %v", err)
			}
			if _, err := tx.Exec(mutation.statement); err == nil {
				t.Fatalf("%s succeeded despite missing FTS", mutation.name)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatalf("rollback injected FTS failure: %v", err)
			}
			for _, query := range []string{"original title", "original body", "original comment"} {
				assertTaskSearchSourceSearchable(t, store.db, query, "", "")
			}
			assertTaskSearchInvariants(t, store.db)
		})
	}
}
