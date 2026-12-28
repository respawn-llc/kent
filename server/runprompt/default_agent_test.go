package runprompt

import (
	"net/http"
	"net/http/httptest"
	"testing"

	modelstub "core/internal/testharness/pty/blackbox"
	"core/internal/testharness/requestfixture"
	"core/internal/testharness/sessionfixture"
	"core/internal/testharness/testsetup"
	"core/server/authmanager"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/shared/config"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/textutil"
)

func TestHeadlessDefaultSelectionSurvivesRuntimeActivation(t *testing.T) {
	for _, initialRole := range []*string{nil, textutil.Value("worker")} {
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			modelstub.WriteCompletedResponseStream(w, "done", 1, 1)
		}))
		t.Cleanup(provider.Close)
		root, workspace, containerDir := t.TempDir(), t.TempDir(), t.TempDir()
		cfg, err := config.Load(workspace, workspace, config.LoadOptions{ConfigRoot: root})
		if err != nil {
			t.Fatal(err)
		}
		cfg.Settings = testsetup.WriteProviderSettings(t, cfg.PersistenceRoot, testsetup.WithResponsesProvider(cfg.Settings, provider.URL))
		cfg.Settings.Reviewer.Frequency = "off"
		cfg.Settings.Subagents[config.DefaultSubagentRole] = config.SubagentRole{
			Settings: config.Settings{Model: "gpt-6-luna"},
			Sources:  map[string]config.Origin{"model": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model"}}},
		}
		cfg.Settings.Subagents["worker"] = config.SubagentRole{}
		persistence := sessiontest.NewPersistence()
		store, err := session.Create(containerDir, "selected", workspace, sessioncontract.SessionCategoryMain, persistence.Options()...)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SetContinuationContext(session.ContinuationContext{AgentRole: initialRole}); err != nil {
			t.Fatal(err)
		}
		authManager := auth.NewManager(auth.NewMemoryStore(auth.EmptyState()), nil)
		authority, liveRunObserver := newObservedTestHeadlessRuntimeAuthority(
			t,
			root,
			store,
			nil,
			authManager,
			nil,
			persistence.Options()...,
		)

		client := NewInProcessRunPromptClient(HeadlessBootstrap{
			Operations:       sessionfixture.Operations(t),
			SessionLaunch:    newTestHeadlessSessionLaunch(t, cfg, containerDir, authManager, persistence),
			RuntimeAuthority: authority,
			LiveRunObserver:  liveRunObserver,
		})
		_, err = client.RunPrompt(t.Context(), requestfixture.RunPrompt(t, serverapi.RunPromptRequest{
			Intent:    serverapi.OpenExistingSessionLaunchIntent(mustRunPromptSessionID(t, store.Meta().SessionID)),
			Prompt:    "finish",
			Overrides: serverapi.RunPromptOverrides{AgentRole: textutil.Value(config.DefaultSubagentRole)},
		}), nil)
		if err != nil {
			t.Fatal(err)
		}
		reopened, err := session.Open(store.Dir(), persistence.Options()...)
		if err != nil {
			t.Fatal(err)
		}
		role := session.ContinuationAgentRole(reopened.Meta())
		if role == nil || *role != config.DefaultSubagentRole {
			t.Fatalf("activated headless default lost its role: %v", role)
		}
	}
}
