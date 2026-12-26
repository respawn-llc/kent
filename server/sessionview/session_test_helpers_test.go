package sessionview

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/authservice"
	"core/server/launch"
	"core/server/llm"
	"core/server/registry"
	"core/server/runtimewire"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"
)

var sessionViewTestPersistence = sessiontest.NewPersistence()

type testSessionResolver struct {
	fileRecordSource
	store *session.Store
}

type fileRecordSource struct{}

func (fileRecordSource) OpenRecordSnapshot(location session.RecordLocation) (session.RecordSnapshot, error) {
	return session.FileRecordStorage().OpenSnapshot(location)
}

func newTestSessionResolver(store *session.Store) session.PersistedSessionViewSource {
	if store == nil {
		return nil
	}
	return testSessionResolver{store: store}
}

func (r testSessionResolver) ResolvePersistedSession(_ context.Context, sessionID string) (session.PersistedSessionRecord, error) {
	if r.store == nil {
		return session.PersistedSessionRecord{}, errors.New("session store is required")
	}
	if strings.TrimSpace(sessionID) != strings.TrimSpace(r.store.Meta().SessionID) {
		return session.PersistedSessionRecord{}, fmt.Errorf("session %q not available", strings.TrimSpace(sessionID))
	}
	meta := r.store.Meta()
	return session.PersistedSessionRecord{
		SessionDir:   r.store.Dir(),
		Meta:         &meta,
		ContextFacts: r.store.ContextFacts(),
	}, nil
}

type sessionViewRuntimeFixture struct {
	authority *sessionruntime.Authority
	activity  *registry.RuntimeRegistry
	sessionID runtimeids.SessionID
}

func newSessionViewRuntimeFixture(t *testing.T, store *session.Store, client llm.Client) sessionViewRuntimeFixture {
	t.Helper()
	if store == nil {
		t.Fatal("session store is required")
	}
	sessionID, err := runtimeids.ParseSessionID(store.Meta().SessionID)
	if err != nil {
		t.Fatalf("parse session id: %v", err)
	}
	metadataStore := testsetup.OpenSessionProjectWorkspaceContextReader(t, store)
	settings := config.DefaultOnboardingSettings()
	root := t.TempDir()
	settings.Model = "gpt-6-sol"
	settings.Reviewer.Frequency = "off"
	cfg := testsetup.ProgrammaticConfigAt(root, store.Meta().WorkspaceRoot, settings, testsetup.OmitReviewerContextWindow)
	plan, err := sessionruntime.NewAgentRuntimePlan(sessionruntime.AgentRuntimePlanOptions{
		RuntimeInputs: runtimewire.RuntimeInputs{
			MainWorkspaceRoot: store.Meta().WorkspaceRoot,
			FilesystemContext: func() tools.FilesystemContext {
				context, err := runtimewire.NewFilesystemContext(store.Meta().WorkspaceRoot, store.Meta().WorkspaceRoot, "test")
				if err != nil {
					t.Fatalf("NewFilesystemContext: %v", err)
				}
				return context
			}(),
			Client: client,
			RuntimeSettings: launch.RuntimeSettings{
				ActiveSettings:        cfg.Settings,
				QuestionsEnabled:      true,
				AutoCompactionEnabled: true,
			},
		},
	})
	if err != nil {
		t.Fatalf("new runtime plan: %v", err)
	}
	activity := registry.NewRuntimeRegistry(nil)
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{
		ConnectionResolver:            authservice.NewConnectionResolver(root, nil, nil, testsetup.StaticConfigLoaders(cfg)),
		OpenRunLog:                    testsetup.OpenMemoryRunLog,
		ProjectWorkspaceContextReader: metadataStore,
		StoreOptions:                  sessionViewTestPersistence.Options(),
		ResourceLifecycle:             activity,
		EventFeed: func(resource runtimeids.SessionResourceRef, event runtime.Event) {
			activity.PublishAuthorityRuntimeEvent(resource, event)
		},
	})
	if _, err := authority.OpenRuntime(t.Context(), sessionruntime.RuntimeOpenRequest{
		SessionID: sessionID,

		Runtime: &plan,
	}); err != nil {
		t.Fatalf("open runtime: %v", err)
	}
	t.Cleanup(func() {
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})
	return sessionViewRuntimeFixture{
		authority: authority,
		activity:  activity,
		sessionID: sessionID,
	}
}

func (f sessionViewRuntimeFixture) startUserTurn(t *testing.T, prompt string) sessionruntime.ExecutionHandle {
	t.Helper()
	descriptor, err := session.NewOpenSessionDescriptor(f.sessionID)
	if err != nil {
		t.Fatalf("new session descriptor: %v", err)
	}
	handle, err := f.authority.StartAgentExecution(t.Context(), sessionruntime.AgentExecutionRequest{
		Descriptor: descriptor,
		Resource:   sessionruntime.CurrentAgentResource{},
		Runner: func(ctx context.Context, _ sessionruntime.ExecutionScope, bridge sessionruntime.AgentRuntimeBridge) error {
			return bridge.WithEngine(ctx, func(callbackCtx context.Context, engine *runtime.Engine) error {
				_, err := engine.SubmitUserMessage(callbackCtx, prompt)
				return err
			})
		},
	})
	if err != nil {
		t.Fatalf("start user turn: %v", err)
	}
	return handle
}

func newSessionViewStore(t *testing.T, containerDir, containerName, workspaceRoot string) *session.Store {
	t.Helper()
	store, err := session.Create(containerDir, containerName, workspaceRoot, sessioncontract.SessionCategoryMain, sessionViewTestPersistence.Options()...)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	return store
}

func appendSessionViewRecord(
	t *testing.T,
	store *session.Store,
	stepID string,
	payload session.EventRecordPayload,
) session.EventRecord {
	t.Helper()
	if err := store.EnsureDurable(); err != nil {
		t.Fatalf("ensure session is durable: %v", err)
	}
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize event log: %v", err)
	}
	step := stepID
	record, receipt, err := eventLog.BorrowTranscriptWriter().AppendRecord(&step, payload)
	if err != nil || !receipt.Committed {
		t.Fatalf("append typed event: receipt=%+v error=%v", receipt, err)
	}
	return record
}

func appendSessionViewRecordWithCursor(
	t *testing.T,
	store *session.Store,
	stepID string,
	payload session.EventRecordPayload,
) session.EventRecordAppendResult {
	t.Helper()
	if err := store.EnsureDurable(); err != nil {
		t.Fatalf("ensure session is durable: %v", err)
	}
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize event log: %v", err)
	}
	step := stepID
	result, err := eventLog.BorrowTranscriptWriter().AppendRecordWithEndByteCursor(&step, payload)
	if err != nil || !result.Committed {
		t.Fatalf("append typed event with cursor: result=%+v error=%v", result, err)
	}
	return result
}

func appendSessionViewMessage(
	t *testing.T,
	store *session.Store,
	stepID string,
	role session.MessageRole,
	content string,
	phase *session.MessagePhase,
	messageType *session.MessageType,
) session.EventRecord {
	t.Helper()
	return appendSessionViewRecord(t, store, stepID, session.MessageRecord{
		Role:        role,
		Content:     &content,
		Phase:       phase,
		MessageType: messageType,
	})
}

func appendSessionViewHistoryReplacement(
	t *testing.T,
	store *session.Store,
	stepID string,
	record session.HistoryReplacementRecord,
) session.EventRecord {
	t.Helper()
	return appendSessionViewRecord(t, store, stepID, record)
}

func sessionViewStringPointer(value string) *string {
	return &value
}

func sessionViewMessageTypePointer(value session.MessageType) *session.MessageType {
	return &value
}

func sessionViewMessagePhasePointer(value session.MessagePhase) *session.MessagePhase {
	return &value
}

func newSessionViewParentAgentChild(t *testing.T, containerDir, containerName, workspaceRoot string) (*session.Store, string) {
	t.Helper()
	parent := newSessionViewStore(t, containerDir, containerName, workspaceRoot)
	child, err := session.NewLazy(containerDir, containerName, workspaceRoot, sessioncontract.SessionCategoryMain, sessionViewTestPersistence.Options()...)
	if err != nil {
		t.Fatalf("create lazy child: %v", err)
	}
	if err := session.InitializeCreationContext(child, parent, session.SessionCreationSourceParentAgent, session.ChildContextOptions{}); err != nil {
		t.Fatalf("initialize child provenance: %v", err)
	}
	return child, parent.Meta().SessionID
}
