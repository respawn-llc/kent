package runprompt

import (
	"path/filepath"
	"testing"

	"core/internal/testharness/sessionfixture"
	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/authmanager"
	"core/server/launch"
	"core/server/metadata"
	"core/server/sessionlaunch"
	"core/server/sessionstore"
	shelltool "core/server/tools/shell"
	"core/shared/apicontract"
	"core/shared/config"
	"core/shared/sessioncontract"
	"core/shared/toolspec"
)

type headlessRunPromptTestFixture struct {
	root         string
	workspace    string
	containerDir string
	metadata     *metadata.Store
	storeOptions []session.StoreOption
	settings     config.App
}

func newHeadlessRunPromptTestFixture(t *testing.T, providerURL string) *headlessRunPromptTestFixture {
	t.Helper()
	root := t.TempDir()
	workspace := t.TempDir()
	meta := testsetup.OpenStore(t, root)
	binding := testsetup.ProjectForWorkspace(t, meta, workspace)
	containerDir := filepath.Join(root, "projects", binding.ProjectID, "sessions")
	storeOptions := meta.AuthoritativeSessionStoreOptions()

	settings, err := config.Load(workspace, workspace, config.LoadOptions{ConfigRoot: root})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	settings.Settings.Model = "gpt-6-sol"
	settings.Settings = testsetup.WriteProviderSettings(
		t,
		settings.PersistenceRoot,
		testsetup.WithResponsesProvider(settings.Settings, providerURL),
	)
	settings.Settings.EnabledTools = map[toolspec.ID]bool{}
	settings.Settings.MaxSubagentDepth = 2
	settings.Settings.Shell.PostprocessingMode = config.ShellPostprocessingModeBuiltin

	return &headlessRunPromptTestFixture{
		root:         root,
		workspace:    workspace,
		containerDir: containerDir,
		metadata:     meta,
		storeOptions: storeOptions,
		settings:     settings,
	}
}

func (f *headlessRunPromptTestFixture) createSession(t *testing.T, category sessioncontract.SessionCategory) *session.Store {
	t.Helper()
	store, err := session.Create(
		f.containerDir,
		filepath.Base(f.containerDir),
		f.workspace,
		category,
		f.storeOptions...,
	)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := store.EnsureDurable(); err != nil {
		t.Fatalf("ensure session durable: %v", err)
	}
	return store
}

func (f *headlessRunPromptTestFixture) newClient(
	t *testing.T,
	history promptHistoryStore,
	background *shelltool.Manager,
	eventObserver func(runtime.Event),
) apicontract.RunPromptService {
	t.Helper()
	observed := newObservedTestHeadlessRuntimeWithEventObserver(
		t,
		f.root,
		nil,
		f.metadata,
		auth.NewManager(auth.NewMemoryStore(auth.EmptyState()), nil),
		background,
		nil,
		eventObserver,
		f.storeOptions...,
	)
	return NewInProcessRunPromptClient(HeadlessBootstrap{
		Operations:       sessionfixture.Operations(t),
		Metadata:         f.metadata,
		RuntimeAuthority: observed.authority,
		LiveRunObserver:  observed.observer,
		PromptHistory:    history,
		SessionLaunch: sessionlaunch.NewService(launch.Planner{
			Config:               f.settings,
			ContainerDir:         f.containerDir,
			StoreOptions:         f.storeOptions,
			PersistedSessions:    f.metadata,
			CallerSessions:       f.metadata,
			SessionProjects:      fixedSessionProjectResolver{},
			ManagedWorktreeRoots: fixedSessionProjectResolver{},
			ExecutionTargets:     f.metadata,
		}, sessionlaunch.ChatSettingsOwner{}, f.metadata),
	})
}

func matchesRunPromptSubmission(
	message session.MessageRecord,
	promptText string,
	expectedContent string,
) bool {
	return message.Content != nil &&
		(*message.Content == promptText || *message.Content == expectedContent)
}

func assertSingleRunPromptSubmission(
	t testing.TB,
	records []session.EventRecord,
	promptText string,
	expectedContent string,
	expectedRole session.MessageRole,
	expectedMessageType *session.MessageType,
) {
	t.Helper()
	var submissionCount int
	var submitted session.MessageRecord
	for _, record := range records {
		payload, err := record.Payload()
		if err != nil {
			t.Fatalf("decode transcript record: %v", err)
		}
		message, ok := payload.(session.MessageRecord)
		if ok && matchesRunPromptSubmission(message, promptText, expectedContent) {
			submissionCount++
			submitted = message
		}
	}
	if submissionCount != 1 {
		t.Fatalf("transcript has %d submissions matching the Run prompt, want one", submissionCount)
	}
	assertRunPromptSubmissionAttribution(t, submitted, expectedContent, expectedRole, expectedMessageType)
}

func assertRunPromptSubmissionAttribution(
	t testing.TB,
	message session.MessageRecord,
	expectedContent string,
	expectedRole session.MessageRole,
	expectedMessageType *session.MessageType,
) {
	t.Helper()
	if message.Role != expectedRole ||
		message.Content == nil ||
		*message.Content != expectedContent ||
		!sameRunPromptMessageType(message.MessageType, expectedMessageType) {
		t.Fatalf("Run prompt submission = %+v, want role=%q type=%v content=%q", message, expectedRole, expectedMessageType, expectedContent)
	}
}

func sameRunPromptMessageType(got *session.MessageType, want *session.MessageType) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	return *got == *want
}
