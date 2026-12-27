package shell

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"core/internal/testharness/postprocessfixture"
	"core/internal/testharness/testsetup"
	"core/server/tools/shell/postprocess"
	"core/shared/config"
)

func TestBackgroundTransitionRegistersBeforePresentationFailureAndTerminalExit(t *testing.T) {
	hookPath := writeExecutableScript(t, "#!/bin/sh\nprintf '{\"processed\":true,\"replaced_output\":\"processed\"}'\n")
	runner := postprocessfixture.NewRunner(t, postprocess.Settings{
		Mode:     config.ShellPostprocessingModeUser,
		HookPath: &hookPath,
	})
	manager := newShellTestManager(t, 50*time.Millisecond)
	events := make(chan Event, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	manager.SetEventHandler(func(event Event) bool {
		if event.Type == EventBackgrounded || event.Type == EventCompleted || event.Type == EventKilled {
			events <- event
		}
		if event.Type == EventBackgrounded {
			cancel()
		}
		return true
	})

	workdir := t.TempDir()
	_, err := manager.Start(ctx, ExecRequest{
		OwnerSessionShortID: testsetup.ShellLogSessionShortID(t),
		Postprocessor:       runner,
		Command:             []string{"/bin/sh", "-c", "while [ ! -f release ]; do sleep 0.01; done"},
		DisplayCommand:      "wait for release",
		Workdir:             workdir,
		YieldTime:           50 * time.Millisecond,
		MaxOutputChars:      1_000,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("transition presentation error = %v, want context cancellation", err)
	}

	select {
	case event := <-events:
		if event.Type != EventBackgrounded {
			t.Fatalf("first lifecycle event = %q, want %q", event.Type, EventBackgrounded)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for background registration")
	}
	if err := os.WriteFile(filepath.Join(workdir, "release"), nil, 0o600); err != nil {
		t.Fatalf("release background shell: %v", err)
	}
	select {
	case event := <-events:
		if event.Type != EventCompleted {
			t.Fatalf("terminal lifecycle event = %q, want %q", event.Type, EventCompleted)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for terminal delivery")
	}
}
