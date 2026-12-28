package worktree

import (
	"errors"
	"os"
	"testing"

	"core/server/workflow"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestInitialBindingFailureRollsBackWorktreeRegistration(t *testing.T) {
	env := newServiceTestEnv(t)
	task, _ := createTaskWorktreeTestTask(t, env)
	base := resolveTaskWorktreeTestHEAD(t, env, env.workspaceRoot)
	if _, err := env.store.DB().ExecContext(env.ctx, `
		CREATE TRIGGER fail_binding BEFORE UPDATE OF managed_worktree_id ON tasks
		BEGIN SELECT RAISE(ABORT, 'binding failed'); END;
		CREATE TRIGGER protect_worktrees BEFORE DELETE ON worktrees
		BEGIN SELECT RAISE(ABORT, 'cannot delete'); END;
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareManagedTaskExecutionRoot(env.ctx, env.service, task.ID, nil, base); err == nil {
		t.Fatal("Start succeeded despite binding failure")
	}
	if _, err := env.store.DB().ExecContext(env.ctx, `DROP TRIGGER fail_binding`); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareManagedTaskExecutionRoot(env.ctx, env.service, task.ID, nil, base); err != nil {
		t.Fatalf("retry after binding failure: %v", err)
	}
}

func TestRestoreLockedTaskWorktreeRetainsOriginalBindingAfterWriteFailure(t *testing.T) {
	failures := map[string]string{
		"registration": `
			CREATE TRIGGER fail_restore_write BEFORE UPDATE ON worktrees
			BEGIN SELECT RAISE(ABORT, 'test restore write failure'); END
		`,
		"rebind": `
			CREATE TRIGGER fail_restore_write BEFORE UPDATE OF managed_worktree_id ON tasks
			WHEN NEW.managed_worktree_id IS NOT NULL
			BEGIN SELECT RAISE(ABORT, 'test restore write failure'); END
		`,
	}
	for name, trigger := range failures {
		t.Run(name, func(t *testing.T) {
			env := newServiceTestEnv(t)
			task, original, _ := materializeAndLockTaskWorktree(t, env)
			root := taskWorktreeRoot(original.Worktree)
			if err := env.service.git.Remove(env.ctx, env.workspaceRoot, root, false); err != nil {
				t.Fatalf("remove original checkout: %v", err)
			}
			if _, err := env.store.DB().ExecContext(env.ctx, trigger); err != nil {
				t.Fatalf("inject %s failure: %v", name, err)
			}

			req := workflow.ExecutionTargetRestoreRequest{TaskID: task.ID}
			_, err := env.service.RestoreLockedTaskWorktree(env.ctx, req)
			var sqliteErr *sqlite.Error
			if !errors.As(err, &sqliteErr) || sqliteErr.Code() != sqlite3.SQLITE_CONSTRAINT_TRIGGER {
				t.Fatalf("restore error = %v, want injected %s failure", err, name)
			}
			if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("failed restoration left its checkout at %q: %v", root, err)
			}
			if _, err := env.store.DB().ExecContext(env.ctx, `DROP TRIGGER fail_restore_write`); err != nil {
				t.Fatalf("unblock %s: %v", name, err)
			}

			restored, err := env.service.RestoreLockedTaskWorktree(env.ctx, req)
			if err != nil {
				t.Fatalf("restore after %s failure: %v", name, err)
			}
			if got, want := taskWorktreeID(restored.Worktree), taskWorktreeID(original.Worktree); got != want {
				t.Fatalf("restored Worktree ID = %q, want original ID %q", got, want)
			}
		})
	}
}
