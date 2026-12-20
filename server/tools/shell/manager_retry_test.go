package shell

import (
	"context"
	"core/internal/testharness/testsetup"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"core/internal/testharness/postprocessfixture"
	"core/server/tools/shell/postprocess"
	"core/shared/config"
)

func TestRetryTerminalEventsRedeliversOnlyUndeliveredCompletion(t *testing.T) {
	hookCallsPath := filepath.Join(t.TempDir(), "hook-calls")
	hookPath := writeExecutableScript(t, fmt.Sprintf(
		"#!/bin/sh\nprintf x >> %q\nprintf '{\"processed\":true,\"replaced_output\":\"processed\"}'\n",
		hookCallsPath,
	))
	runner := postprocessfixture.NewRunner(t, postprocess.Settings{
		Mode:     config.ShellPostprocessingModeUser,
		HookPath: &hookPath,
	})
	manager := newShellTestManager(t, 50*time.Millisecond)
	manager.SetMinimumExecToBgTime(50 * time.Millisecond)
	var attempts atomic.Int32
	deliveries := make(chan Event, 2)
	completed := make(chan Event, 1)
	manager.SetEventHandler(func(event Event) bool {
		if event.Type != EventCompleted && event.Type != EventKilled {
			return true
		}
		if event.Snapshot.OwnerSessionID != "session-retry" {
			completed <- event
			return true
		}
		attempt := attempts.Add(1)
		deliveries <- event
		return attempt > 1
	})

	releasePath := filepath.Join(t.TempDir(), "release")
	started, err := manager.Start(context.Background(), ExecRequest{
		OwnerSessionShortID: testsetup.ShellLogSessionShortID(t),
		Postprocessor:       runner,
		Command:             []string{"/bin/sh", "-c", fmt.Sprintf("while [ ! -f %q ]; do sleep 0.01; done; printf done", releasePath)},
		DisplayCommand:      "wait for release",
		OwnerSessionID:      "session-retry",
		Workdir:             t.TempDir(),
		YieldTime:           50 * time.Millisecond,
		MaxOutputChars:      16_000,
	})
	if err != nil {
		t.Fatalf("start background process: %v", err)
	}
	if !started.Backgrounded {
		t.Fatalf("process must transition to background, got %+v", started)
	}
	if err := os.WriteFile(releasePath, []byte("release"), 0o600); err != nil {
		t.Fatalf("release background shell: %v", err)
	}
	var initial Event
	select {
	case initial = <-deliveries:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial terminal delivery")
	}
	initialHookCalls, err := os.ReadFile(hookCallsPath)
	if err != nil {
		t.Fatalf("read initial hook calls: %v", err)
	}

	// Retention pressure must not discard a completion that its owner has not accepted.
	manager.SetMinimumExecToBgTime(time.Millisecond)
	builtin := postprocessfixture.NewRunner(t, postprocess.Settings{Mode: config.ShellPostprocessingModeBuiltin})
	workdir := t.TempDir()
	for index := range 1_000 {
		startAndCompleteRetainedShell(t, manager, builtin, completed, workdir, index)
	}
	if _, err := manager.Snapshot(started.SessionID); err != nil {
		t.Fatalf("pending completion was evicted: %v", err)
	}
	if _, err := os.Stat(initial.Snapshot.LogPath + ".completion"); err != nil {
		t.Fatalf("pending completion cache is unavailable: %v", err)
	}

	manager.RetryTerminalEvents("session-retry")
	var retried Event
	select {
	case retried = <-deliveries:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for retried terminal delivery")
	}
	if initial.Type != retried.Type ||
		!reflect.DeepEqual(initial.Snapshot, retried.Snapshot) ||
		initial.NoticeSuppressed != retried.NoticeSuppressed ||
		initial.completion == nil ||
		retried.completion == nil ||
		initial.completion.source != retried.completion.source ||
		initial.completion.output.Content() != retried.completion.output.Content() {
		t.Fatalf("retried terminal event changed: initial=%+v retried=%+v", initial, retried)
	}
	hookCalls, err := os.ReadFile(hookCallsPath)
	if err != nil {
		t.Fatalf("read hook calls: %v", err)
	}
	if len(hookCalls) != len(initialHookCalls) {
		t.Fatalf("postprocessing hook calls after retry = %d, want unchanged %d", len(hookCalls), len(initialHookCalls))
	}
	if _, err := os.Stat(initial.Snapshot.LogPath + ".completion"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("delivered completion cache error = %v, want not found", err)
	}
	if _, err := os.Stat(initial.Snapshot.LogPath); err != nil {
		t.Fatalf("delivery deleted the retained raw log: %v", err)
	}

	manager.RetryTerminalEvents("session-retry")
	select {
	case event := <-deliveries:
		t.Fatalf("delivered acknowledged terminal event again: %+v", event)
	case <-time.After(100 * time.Millisecond):
	}
}
