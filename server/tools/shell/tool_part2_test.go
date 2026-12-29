package shell

import (
	"bytes"
	"context"
	"core/internal/testharness/postprocessfixture"
	"core/internal/testharness/testsetup"
	"core/server/tools/shell/postprocess"
	"core/shared/config"
	"core/shared/runtimeids"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"
)

type memoryShellCapture struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (c *memoryShellCapture) Write(data []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.data.Write(data)
}

func (*memoryShellCapture) Sync() error                       { return nil }
func (*memoryShellCapture) Close() error                      { return nil }
func (c *memoryShellCapture) Destination() captureDestination { return c }
func (*memoryShellCapture) FilePath() *string                 { return nil }

func (c *memoryShellCapture) Open() (io.ReadCloser, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return io.NopCloser(bytes.NewReader(bytes.Clone(c.data.Bytes()))), nil
}

func (c *memoryShellCapture) Release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data = bytes.Buffer{}
}

func (*memoryShellCapture) RetainCompletion(output string) (completionArtifact, error) {
	return &memoryCompletionArtifact{output: output}, nil
}

type memoryCompletionArtifact struct{ output string }

func (c *memoryCompletionArtifact) Read() (string, error) { return c.output, nil }
func (c *memoryCompletionArtifact) Release()              { c.output = "" }

func newMemoryCaptureShellTestManager(t *testing.T) *Manager {
	t.Helper()
	manager := newShellTestManager(t, 50*time.Millisecond)
	manager.prepareCapture = func(runtimeids.SessionIdentity) (captureSlotOpener, error) {
		return func(string) (outputCapture, error) { return new(memoryShellCapture), nil }, nil
	}
	return manager
}

func startLargeShellCapture(t *testing.T, manager *Manager, owner, workdir, command string, keepInput bool) processResult {
	t.Helper()
	started, err := manager.start(t.Context(), ExecRequest{
		OwnerSessionShortID: testsetup.ShellLogSessionShortID(t),
		OwnerSessionID:      owner,
		Postprocessor:       postprocessfixture.NewRunner(t, postprocess.Settings{Mode: config.ShellPostprocessingModeBuiltin}),
		Command:             []string{"/bin/sh", "-c", command}, Workdir: workdir,
		YieldTime: 50 * time.Millisecond, MaxOutputChars: 16_000, KeepStdinOpen: keepInput,
	})
	if err != nil || started.ToolError != "" || !started.Backgrounded {
		t.Fatalf("start background capture: %+v, %v", started, err)
	}
	return started
}

func runCompletionNoticeTest(t *testing.T, manager *Manager, execID string, command string, pollID string, pollYieldMS int) <-chan Event {
	t.Helper()
	events := make(chan Event, 2)
	manager.SetEventHandler(func(evt Event) bool {
		if evt.Type == EventCompleted || evt.Type == EventKilled {
			events <- evt
		}
		return true
	})

	result := callExecCommand(t, NewExecCommandToolWithPostprocessor(t.TempDir(), 16_000, 200_000, manager, "", postprocessfixture.NewRunner(t, postprocess.Settings{Mode: config.ShellPostprocessingModeBuiltin})), execID, map[string]any{
		"cmd":           command,
		"shell":         "/bin/sh",
		"login":         false,
		"yield_time_ms": 50,
	})
	if result.IsError {
		t.Fatalf("unexpected exec_command error: %s", string(result.Output))
	}

	pollResult := callWriteStdin(t, NewWriteStdinTool(manager), pollID, map[string]any{
		"session_id":    1000,
		"yield_time_ms": pollYieldMS,
	})
	if pollResult.IsError {
		t.Fatalf("unexpected write_stdin error: %s", string(pollResult.Output))
	}
	return events
}

func TestWriteStdinCompletionLeavesBackgroundNoticeEventUnsuppressed(t *testing.T) {
	manager := newShellTestManager(t, 50*time.Millisecond)
	events := runCompletionNoticeTest(t, manager, "bg-1", "sleep 0.15; echo done", "bg-2", 15_000)

	select {
	case evt := <-events:
		if evt.NoticeSuppressed {
			t.Fatalf("completion event notice must remain unsuppressed after write_stdin harvest, got %+v", evt)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for completion event")
	}
	waitForManagerCount(t, manager, 0, time.Second)
}

func TestWriteStdinFallbackCompletionLeavesBackgroundNoticeEventUnsuppressed(t *testing.T) {
	manager := newMemoryCaptureShellTestManager(t)
	events := make(chan processEvent, 1)
	manager.setProcessEventHandler(func(_ processSnapshot, event processEvent) bool {
		if event.Type == EventCompleted || event.Type == EventKilled {
			events <- event
		}
		return true
	})
	started := startLargeShellCapture(t, manager, "bg-large", t.TempDir(), "sleep 0.15; dd if=/dev/zero bs=1048576 count=3 2>/dev/null | tr '\\000' x", false)
	if poll, err := manager.writeStdin(t.Context(), WriteRequest{SessionID: started.SessionID, YieldTime: 15 * time.Second}); err != nil || poll.ToolError != "" {
		t.Fatalf("harvest fallback completion: %+v, %v", poll, err)
	}

	select {
	case evt := <-events:
		if evt.completion == nil || evt.completion.source != completionOutputFallback {
			t.Fatalf("expected fallback completion event, got %+v", evt)
		}
		if evt.NoticeSuppressed {
			t.Fatalf("fallback completion event notice must remain unsuppressed after write_stdin harvest, got %+v", evt)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for fallback completion event")
	}
	waitForManagerCount(t, manager, 0, 3*time.Second)
}

func TestSharedManagerWriteStdinHarvestLeavesProcessOwnerNoticeUnsuppressed(t *testing.T) {
	manager := newShellTestManager(t, 50*time.Millisecond)
	events := make(chan Event, 1)
	manager.SetEventHandler(func(evt Event) bool {
		if evt.Type == EventCompleted || evt.Type == EventKilled {
			events <- evt
		}
		return true
	})

	started, err := manager.Start(context.Background(), ExecRequest{
		OwnerSessionShortID: testsetup.ShellLogSessionShortID(t),
		Postprocessor:       postprocessfixture.NewRunner(t, postprocess.Settings{Mode: config.ShellPostprocessingModeBuiltin}),
		Command:             []string{"/bin/sh", "-c", "sleep 0.15; printf owner"},
		DisplayCommand:      "sleep briefly",
		OwnerSessionID:      "process-owner",
		Workdir:             t.TempDir(),
		YieldTime:           50 * time.Millisecond,
		MaxOutputChars:      16_000,
	})
	if err != nil {
		t.Fatalf("start owner process: %v", err)
	}
	if !started.Backgrounded {
		t.Fatalf("owner process must transition to background, got %+v", started)
	}
	if _, err := manager.WriteStdin(context.Background(), WriteRequest{
		SessionID: started.SessionID,
		YieldTime: 15 * time.Second,
	}); err != nil {
		t.Fatalf("harvest owner completion: %v", err)
	}

	select {
	case evt := <-events:
		if evt.Snapshot.OwnerSessionID != "process-owner" {
			t.Fatalf("terminal event owner = %q, want process-owner", evt.Snapshot.OwnerSessionID)
		}
		if evt.NoticeSuppressed {
			t.Fatalf("process owner terminal event must remain unsuppressed after shared-manager harvest, got %+v", evt)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for owner terminal event")
	}
	waitForManagerCount(t, manager, 0, time.Second)
}

func TestTerminalEventEmissionHoldsPollingInteractionLock(t *testing.T) {
	workspace := t.TempDir()
	manager := newShellTestManager(t, 50*time.Millisecond)
	execTool := NewExecCommandToolWithPostprocessor(workspace, 16_000, 200_000, manager, "", postprocessfixture.NewRunner(t, postprocess.Settings{Mode: config.ShellPostprocessingModeBuiltin}))
	terminalHandlerStarted := make(chan struct{})
	releaseTerminalHandler := make(chan struct{})
	events := make(chan Event, 1)
	manager.SetEventHandler(func(evt Event) bool {
		if evt.Type != EventCompleted && evt.Type != EventKilled {
			return true
		}
		close(terminalHandlerStarted)
		<-releaseTerminalHandler
		events <- evt
		return true
	})

	result := callExecCommand(t, execTool, "bg-lock-1", map[string]any{
		"cmd":           "sleep 0.15; echo done",
		"shell":         "/bin/sh",
		"login":         false,
		"yield_time_ms": 50,
	})
	if result.IsError {
		t.Fatalf("unexpected exec_command error: %s", string(result.Output))
	}

	select {
	case <-terminalHandlerStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for terminal event handler")
	}
	pollDone := make(chan struct{})
	go func() {
		_, _ = manager.WriteStdin(context.Background(), WriteRequest{
			SessionID: "1000",
			YieldTime: 250 * time.Millisecond,
		})
		close(pollDone)
	}()
	select {
	case <-pollDone:
		t.Fatal("poll acquired the interaction lock while terminal event delivery was in progress")
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseTerminalHandler)
	select {
	case evt := <-events:
		if evt.NoticeSuppressed {
			t.Fatalf("terminal event claimed notice suppression before polling could acquire the lock: %+v", evt)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for terminal event")
	}
	select {
	case <-pollDone:
	case <-time.After(time.Second):
		t.Fatal("poll did not complete after terminal event delivery")
	}
	waitForManagerCount(t, manager, 0, time.Second)
}

func TestExecCommandClosesStdinForNonInteractiveProcess(t *testing.T) {
	workspace := t.TempDir()
	manager := newBackgroundTestManager(t)
	events := make(chan Event, 1)
	manager.SetEventHandler(func(evt Event) bool {
		events <- evt
		return true
	})
	execTool := NewExecCommandToolWithPostprocessor(workspace, 16_000, 200_000, manager, "", postprocessfixture.NewRunner(t, postprocess.Settings{Mode: config.ShellPostprocessingModeBuiltin}))

	result := callExecCommand(t, execTool, "eof-1", map[string]any{
		"cmd":           "if read line; then echo line:$line; else echo eof; fi",
		"shell":         "/bin/sh",
		"login":         false,
		"yield_time_ms": 1_500,
	})
	if result.IsError {
		t.Fatalf("unexpected exec_command error: %s", string(result.Output))
	}
	var output string
	if err := json.Unmarshal(result.Output, &output); err != nil {
		t.Fatalf("exec_command result must be a JSON string: %v", err)
	}
	if output == "" {
		t.Fatal("foreground EOF completion must have non-empty output")
	}
	if result.PresentationDelta != nil && result.PresentationDelta.MovedToBackground {
		t.Fatalf("foreground EOF completion must not be backgrounded: %+v", result.PresentationDelta)
	}
	waitForManagerCount(t, manager, 0, 3*time.Second)
	select {
	case evt := <-events:
		t.Fatalf("did not expect foreground exec_command event, got %+v", evt)
	default:
	}
}

func TestManagerCloseKillsRunningProcesses(t *testing.T) {
	manager, err := NewManager(t.TempDir(), WithMinimumExecToBgTime(50*time.Millisecond), WithCloseTimeouts(20*time.Millisecond, 200*time.Millisecond))
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	events := make(chan Event, 1)
	manager.SetEventHandler(func(evt Event) bool {
		if evt.Type == EventKilled || evt.Type == EventCompleted {
			select {
			case events <- evt:
			default:
			}
		}
		return true
	})

	result, err := manager.Start(context.Background(), ExecRequest{
		OwnerSessionShortID: testsetup.ShellLogSessionShortID(t),
		Postprocessor:       postprocessfixture.NewRunner(t, postprocess.Settings{Mode: config.ShellPostprocessingModeBuiltin}),
		// Keep the signal-resistant process as the root: a waiting shell can exit
		// normally when its child is killed, yielding a completed event instead.
		Command:        []string{"/bin/sh", "-c", "trap '' TERM INT; exec sleep 30"},
		DisplayCommand: "trap '' TERM INT; exec sleep 30",
		Workdir:        t.TempDir(),
		YieldTime:      50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("start background process: %v", err)
	}
	if !result.MovedToBackground || !result.Running {
		t.Fatalf("expected background process, got %+v", result)
	}
	if manager.Count() != 1 {
		t.Fatalf("manager count = %d, want 1", manager.Count())
	}

	start := time.Now()
	if err := manager.Close(); err != nil {
		t.Fatalf("close manager: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("close took too long: %v", elapsed)
	}

	select {
	case evt := <-events:
		if evt.Type != EventKilled {
			t.Fatalf("terminal event = %s, want killed", evt.Type)
		}
		if evt.Snapshot.ID != result.SessionID {
			t.Fatalf("killed event id = %s, want %s", evt.Snapshot.ID, result.SessionID)
		}
		if evt.Snapshot.State != "killed" {
			t.Fatalf("killed event state = %s, want killed", evt.Snapshot.State)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for killed event")
	}
	waitForManagerCount(t, manager, 0, time.Second)
}
