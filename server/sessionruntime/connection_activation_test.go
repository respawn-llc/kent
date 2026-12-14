package sessionruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/authservice"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/shared/config"
	"core/shared/runtimeids"
)

func TestActivationRejectsForeignConnectionRootBeforeOpeningIt(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	foreign := filepath.Join(t.TempDir(), "foreign")
	authority := NewAuthority(AuthorityOptions{
		ConnectionResolver: authservice.NewConnectionResolver(foreign, nil, nil, config.Loaders{}),
		PersistenceRoot:    fixture.config.PersistenceRoot,
		OpenRunLog:         testsetup.OpenMemoryRunLog,
		StoreOptions:       fixture.metadata.AuthoritativeSessionStoreOptions(),
	})
	t.Cleanup(func() { _ = authority.Close(context.Background()) })
	plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
	if _, err := authority.OpenRuntime(t.Context(), RuntimeOpenRequest{
		SessionID: lifecycleSessionID(t, fixture), Runtime: &plan,
	}); err == nil {
		t.Fatal("activated a Session with a foreign connection catalog")
	}
	if _, err := os.Stat(foreign); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("activation touched foreign persistence root: %v", err)
	}
}

func TestConnectionReplacementPersistenceFailureDoesNotPublishOrDispatch(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	if err := fixture.store.SetConnectionID("removed"); err != nil {
		t.Fatal(err)
	}
	gate := sessiontest.NewPersistenceGate(sessiontest.NewPersistence())
	failure := errors.New("replacement persistence rejected")
	gate.FailWhen(func(snapshot session.PersistedStoreSnapshot) bool {
		return snapshot.Meta.ConnectionID != nil && *snapshot.Meta.ConnectionID == (*fixture.config.Settings.Connection)[0]
	}, failure)
	var notices int
	authority := NewAuthority(AuthorityOptions{
		ConnectionResolver:  fixture.connections,
		OpenRunLog:          testsetup.OpenMemoryRunLog,
		PersistenceRoot:     fixture.config.PersistenceRoot,
		WorkspaceMembership: fixture.metadata,
		StoreOptions:        append(fixture.metadata.AuthoritativeSessionStoreOptions(), session.WithPersistenceObserver(gate)),
		EventFeed: func(_ runtimeids.SessionResourceRef, event runtime.Event) {
			if event.Kind == runtime.EventConnectionReplaced {
				notices++
			}
		},
	})
	t.Cleanup(func() { _ = authority.Close(context.Background()) })
	client := &sessionRuntimeTestLLMClient{}
	plan := authorityTestRuntimePlan(t, fixture, client)
	_, err := authority.OpenRuntime(t.Context(), RuntimeOpenRequest{
		SessionID: lifecycleSessionID(t, fixture), Runtime: &plan,
	})
	if !errors.Is(err, failure) {
		t.Fatalf("activation error = %v", err)
	}
	record, err := fixture.metadata.ResolvePersistedSession(t.Context(), fixture.store.Meta().SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if record.Meta.ConnectionID == nil || *record.Meta.ConnectionID != "removed" || notices != 0 {
		t.Fatalf("failed replacement binding=%v notices=%d", record.Meta.ConnectionID, notices)
	}
	if len(client.requestSnapshot()) != 0 {
		t.Fatal("failed replacement dispatched a request")
	}
}
