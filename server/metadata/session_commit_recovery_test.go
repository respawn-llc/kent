package metadata_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"core/internal/testharness/databaseseed"
	"core/internal/testharness/testsetup"
	"core/server/metadata"
	"core/server/sessionstore"
	"core/shared/sessioncontract"

	"github.com/google/uuid"
)

type commitFault struct {
	err       error
	committed bool
}

type commitFaultDriver struct {
	driver driver.Driver
	fault  *commitFault
}

func (c commitFaultDriver) Open(dsn string) (driver.Conn, error) {
	conn, err := c.driver.Open(dsn)
	if err != nil {
		return nil, err
	}
	return &commitFaultConnection{Conn: conn, fault: c.fault}, nil
}

type commitFaultConnection struct {
	driver.Conn
	fault *commitFault
}

func (c *commitFaultConnection) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil || opts.ReadOnly {
		return tx, err
	}
	return commitFaultTransaction{Tx: tx, fault: c.fault}, nil
}

type commitFaultTransaction struct {
	driver.Tx
	fault *commitFault
}

func (tx commitFaultTransaction) Commit() error {
	if tx.fault.err == nil {
		return tx.Tx.Commit()
	}
	err := tx.fault.err
	tx.fault.err = nil
	if tx.fault.committed {
		if commitErr := tx.Tx.Commit(); commitErr != nil {
			return commitErr
		}
	} else if rollbackErr := tx.Tx.Rollback(); rollbackErr != nil {
		return rollbackErr
	}
	return err
}

func newCommitFaultStore(t *testing.T, root string) (*metadata.Store, *commitFault) {
	t.Helper()
	seed := databaseseed.OpenCurrentMetadataDatabase(t)
	t.Cleanup(func() { _ = seed.Close() })
	fault := &commitFault{}
	driverName := uuid.NewString()
	sql.Register(driverName, commitFaultDriver{driver: seed.Driver(), fault: fault})
	db, err := sql.Open(driverName, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(databaseseed.CurrentMetadataSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO session_short_id_sequence (singleton, next_value) VALUES (1, 1)"); err != nil {
		t.Fatal(err)
	}
	store, err := metadata.NewStore(root, db, session.FileRecordStorage())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, fault
}

func TestSessionCatalogRebindPublishesOnlyCommittedRouting(t *testing.T) {
	root := t.TempDir()
	store, fault := newCommitFaultStore(t, root)
	source := testsetup.ProjectForWorkspace(t, store, t.TempDir())
	target := testsetup.ProjectForWorkspace(t, store, t.TempDir())
	chat, err := session.Create(filepath.Join(root, "projects", source.ProjectID, "sessions"),
		source.WorkspaceName, source.CanonicalRoot, sessioncontract.SessionCategoryMain, store.AuthoritativeSessionStoreOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	if err := chat.EnsureDurable(); err != nil {
		t.Fatal(err)
	}
	id := chat.Identity().ID
	plan, err := store.PlanSessionWorkspaceRetarget(t.Context(), metadata.SessionWorkspaceRetargetRequest{
		SessionID: id.String(), WorkspaceRoot: target.CanonicalRoot, ProjectID: &target.ProjectID,
	})
	if err != nil {
		t.Fatal(err)
	}
	var changes []metadata.SessionCatalogVisibility
	store.WithSessionCatalogVisibilityObserver(func(_ context.Context, change metadata.SessionCatalogVisibility) error {
		changes = append(changes, change)
		return errors.New("catalog delivery failed after commit")
	})
	rollback := errors.New("rebind rolled back")
	fault.err = rollback
	if _, err := store.CommitSessionWorkspaceRetarget(t.Context(), plan, time.Now()); !errors.Is(err, rollback) {
		t.Fatalf("rebind error = %v, want rollback", err)
	}
	route, err := store.SessionCatalogRouting(t.Context(), id)
	if err != nil || route.ProjectID != source.ProjectID || len(changes) != 0 {
		t.Fatalf("rolled-back route = %+v, %v, changes = %+v", route, err, changes)
	}

	// The caller would restore artifacts on error. A notification failure
	// after commit must still report a successful move, including hidden rows.
	if _, err := store.CommitSessionWorkspaceRetarget(t.Context(), plan, time.Now()); err != nil {
		t.Fatal(err)
	}
	route, err = store.SessionCatalogRouting(t.Context(), id)
	if err != nil || route.ProjectID != target.ProjectID || route.LaunchVisible || len(changes) != 1 {
		t.Fatalf("committed route = %+v, %v, changes = %+v", route, err, changes)
	}
	change := changes[0]
	if change.SessionID != id || change.PreviousProjectID == nil || *change.PreviousProjectID != source.ProjectID || change.SessionCatalogRouting != route {
		t.Errorf("rebind published %+v, want %s -> %+v", change, source.ProjectID, route)
	}
}

func TestSessionCommitFailureRecoversFromDatabaseOutcome(t *testing.T) {
	t.Setenv("KENT_DEBUG", "0")
	t.Setenv("KENT_INVARIANT_MODE", "diagnostic")
	for _, committed := range []bool{false, true} {
		t.Run(map[bool]string{false: "rolled back", true: "committed"}[committed], func(t *testing.T) {
			root, workspace := t.TempDir(), t.TempDir()
			store, fault := newCommitFaultStore(t, root)
			testsetup.ProjectForWorkspace(t, store, workspace)

			now := time.Now().UTC()
			options := append(store.AuthoritativeSessionStoreOptions(), session.WithClock(func() time.Time { return now }))
			chat, err := session.Create(filepath.Join(root, "sessions"), "sessions", workspace,
				sessioncontract.SessionCategoryMain, options...)
			if err != nil {
				t.Fatal(err)
			}
			fault.err, fault.committed = errors.New("commit acknowledgement failed"), committed
			name := "changed"
			err = chat.SetName(&name)
			if fault.err != nil {
				t.Fatal("rename did not reach the faulted commit")
			}
			if (err == nil) != committed {
				t.Fatalf("committed=%v mutation error=%v", committed, err)
			}
			next := "next change"
			if err := chat.SetName(&next); err != nil {
				t.Fatalf("Session still unusable after recovered commit: %v", err)
			}
			record, err := store.ResolvePersistedSession(t.Context(), chat.Meta().SessionID)
			if err != nil || record.Meta.Name == nil || *record.Meta.Name != next {
				t.Fatalf("next mutation was not persisted: record=%+v err=%v", record, err)
			}
			log, err := chat.MaterializeEventLog()
			if err != nil {
				t.Fatal(err)
			}
			fault.err, fault.committed = errors.New("append commit acknowledgement failed"), committed
			content := "first result"
			_, receipt, err := log.BorrowTranscriptWriter().AppendRecord(nil, session.MessageRecord{Role: session.MessageRoleAssistant, Content: &content})
			if fault.err != nil {
				t.Fatal("append did not reach the faulted commit")
			}
			if receipt.Committed != committed || (err == nil) != committed {
				t.Fatalf("append committed=%v receipt=%+v error=%v", committed, receipt, err)
			}
			content = "next result"
			if _, receipt, err := log.BorrowTranscriptWriter().AppendRecord(nil, session.MessageRecord{Role: session.MessageRoleAssistant, Content: &content}); err != nil || !receipt.Committed {
				t.Fatalf("next append failed: receipt=%+v error=%v", receipt, err)
			}
			wantSequence := int64(1)
			if committed {
				wantSequence++
			}
			if chat.Meta().LastSequence != wantSequence {
				t.Fatalf("sequence=%d, want %d without replay", chat.Meta().LastSequence, wantSequence)
			}

			// Set and clear share a timestamp, so only the Goal row distinguishes the outcomes.
			goal, receipt, err := chat.SetGoal("original objective", session.GoalActorUser)
			if err != nil || !receipt.Committed {
				t.Fatalf("set Goal: receipt=%+v error=%v", receipt, err)
			}
			fault.err, fault.committed = errors.New("clear Goal commit acknowledgement failed"), committed
			_, receipt, err = chat.ClearGoal()
			if fault.err != nil {
				t.Fatal("clear Goal did not reach the faulted commit")
			}
			if receipt.Committed != committed || (err == nil) != committed {
				t.Fatalf("clear Goal committed=%v receipt=%+v error=%v", committed, receipt, err)
			}
			reopened, err := session.Open(chat.Dir(), options...)
			if err != nil {
				t.Fatalf("reopen Session: %v", err)
			}
			if got := reopened.Meta().Goal; committed {
				if got != nil {
					t.Fatalf("cleared Goal reappeared on reopen: %+v", got)
				}
			} else if got == nil || *got != goal {
				t.Fatalf("Goal after rollback = %+v, want %+v", got, goal)
			}
		})
	}
}
