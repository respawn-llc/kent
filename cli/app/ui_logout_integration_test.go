package app

import (
	"io"
	"slices"
	"testing"

	"core/shared/protoapi"
	"core/shared/serverapi"
)

func TestLogoutListsConfiguredConnection(t *testing.T) {
	t.Setenv("REMOTE_TEST_KEY", "ready-key")
	fixture := startRemoteAuthTestFixture(t)
	server, err := ensureInteractiveProjectBinding(t.Context(), fixture.server)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	id, err := fixture.config.Settings.Connection.ConcreteID()
	if err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, request uiLoopRequest) {
		t.Helper()
		ui, err := composeUIProgram(request, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		defer ui.close()
		m := ui.model
		cmd := m.inputController().startConnectionRemovalFlowCmd()
		for _, msg := range collectCmdMessages(t, cmd) {
			m.Update(msg)
		}
		if m.connectionRemoval.phase != uiConnectionRemovalSelecting || !slices.Contains(m.connectionRemoval.definitions, *id) {
			t.Fatalf("expected /logout to offer %q, got %v", *id, m.connectionRemoval.definitions)
		}
	}
	t.Run("new session", func(t *testing.T) {
		request, err := prepareNewSessionUIRun(t.Context(), server, nil, serverapi.RunPromptOverrides{})
		if err != nil {
			t.Fatal(err)
		}
		check(t, request)
	})
	t.Run("existing session", func(t *testing.T) {
		planner := newSessionLaunchPlanner(server)
		intent, err := protoapi.SessionLaunchRequestIntentToProto(serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin()))
		if err != nil {
			t.Fatal(err)
		}
		plan, err := planner.PlanSession(t.Context(), sessionLaunchRequest{Mode: launchModeInteractive, Intent: intent})
		if err != nil {
			t.Fatal(err)
		}
		observation, request, err := prepareSessionUIRun(t.Context(), server, planner, plan, "", false, "", false)
		if err != nil {
			t.Fatal(err)
		}
		defer observation.Close()
		check(t, request)
	})
}
