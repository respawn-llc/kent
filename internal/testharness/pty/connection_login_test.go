//go:build integration && !windows

package pty_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"core/internal/testharness/pty"
	"core/internal/testharness/pty/analyzer"
	"core/internal/testharness/pty/driver"
	"core/shared/config"

	"github.com/BurntSushi/toml"
	"github.com/google/uuid"
)

func TestProductionKentBinaryPTYLoginEditsConnectionReference(t *testing.T) {
	const console = "a-console"
	const goPlan = "b-go"
	const genericEndpoint = "http://127.0.0.1:1/v1"
	for _, mode := range []struct {
		name      string
		protocols [2]config.ConnectionProtocol
		endpoint  *string
	}{
		{name: "OpenCode", protocols: [2]config.ConnectionProtocol{config.ConnectionOpenCodeConsole, config.ConnectionOpenCodeGo}},
		{name: "GenericResponses", protocols: [2]config.ConnectionProtocol{config.ConnectionResponses, config.ConnectionResponses}, endpoint: new(genericEndpoint)},
	} {
		t.Run(mode.name, func(t *testing.T) {
			seed := loginSettings{
				Model: "kimi-k3.1-pro", Default: console,
				Connections: map[string]loginConnection{
					console: {Protocol: mode.protocols[0], Endpoint: mode.endpoint, EnvironmentVariable: "PTY_LOGIN_DEFAULT_OLD"},
					goPlan:  {Protocol: mode.protocols[1], Endpoint: mode.endpoint, EnvironmentVariable: "PTY_LOGIN_OTHER_OLD"},
				},
			}
			for _, target := range []struct {
				scenario, id string
				down         int
			}{{scenario: "NonDefault", id: goPlan, down: 2}, {scenario: "Default", id: console, down: 1}} {
				t.Run(target.scenario, func(t *testing.T) {
					runConnectionReferenceLogin(t, seed, target.id, target.down)
				})
			}
		})
	}
}

type loginSettings struct {
	Model       string                     `toml:"model"`
	Default     string                     `toml:"connection"`
	Connections map[string]loginConnection `toml:"connections"`
}

type loginConnection struct {
	Protocol            config.ConnectionProtocol `toml:"protocol"`
	EnvironmentVariable string                    `toml:"environment_variable"`
	Endpoint            *string                   `toml:"endpoint,omitempty"`
}

func runConnectionReferenceLogin(t *testing.T, seed loginSettings, id string, down int) {
	t.Helper()
	before := seed.Connections[id]
	replacement := before.EnvironmentVariable + "_REPLACED"
	// Reference editing must work before either credential is available.
	for _, connection := range seed.Connections {
		t.Setenv(connection.EnvironmentVariable, "")
	}
	t.Setenv(replacement, "")
	var settings strings.Builder
	if err := toml.NewEncoder(&settings).Encode(seed); err != nil {
		t.Fatal(err)
	}
	environment := startMemorySmokeEnvironment(t, t.TempDir(), []byte(settings.String()), nil)
	if err := environment.WaitReady(); err != nil {
		t.Fatal(err)
	}
	if err := environment.BindProject(); err != nil {
		t.Fatal(err)
	}
	binary, err := filepath.Abs("../../../.generated/test-binaries/kent")
	if err != nil {
		t.Fatal(err)
	}
	env, err := environment.ClientEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	terminal, err := driver.StartSession(driver.SessionSpec{
		Path: binary,
		Args: []string{"--force-interactive", "--persistence-root", environment.Root, "--session", prepareSmokeSession(t, environment)},
		Dir:  environment.Workspace, Env: env, Dimensions: pty.MustDimensions(40, 120),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupPTYSmoke(t, terminal, nil) })
	write := func(keys string) {
		t.Helper()
		if err := terminal.Enqueue(driver.SessionCommand{ID: uuid.New(), Kind: driver.SessionCommandWrite, Bytes: []byte(keys)}); err != nil {
			t.Fatal(err)
		}
	}
	var after int64
	wait := func(stage string, accept func(loginTerminalState) bool) loginTerminalState {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), smokeEventWait)
		defer cancel()
		state, err := waitLoginTerminal(ctx, terminal, after, accept)
		if err != nil {
			t.Fatalf("wait for %s: %v (alternate: %t, entries: %d, chat: %t)\n%s",
				stage, err, state.alternate, state.entries, state.chat, state.screen.RenderText())
		}
		after = state.entry.ByteRange.End
		return state
	}
	exitChat := func() {
		t.Helper()
		write("/exit\r")
		ctx, cancel := context.WithTimeout(t.Context(), smokeEventWait)
		defer cancel()
		select {
		case <-terminal.Done():
			capture, err := terminal.Capture()
			if err != nil || capture.ProcessExit == nil || capture.ProcessExit.Code != 0 {
				t.Fatalf("exit chat: process exit = %+v, error = %v", capture.ProcessExit, err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	wait("chat before /login", func(state loginTerminalState) bool { return state.chat })
	write("/login\r")
	// A catalog read runs in its own alternate screen before the picker.
	wait("connection picker", func(state loginTerminalState) bool { return state.alternate && state.entries == 2 })
	write(strings.Repeat("\x1b[B", down) + "\r")

	ctx, cancel := context.WithTimeout(t.Context(), smokeEventWait)
	defer cancel()
	editor, err := waitLoginTerminal(ctx, terminal, after, func(state loginTerminalState) bool {
		return state.editable || state.chat
	})
	path := filepath.Join(environment.Root, "config.toml")
	if errors.Is(err, context.DeadlineExceeded) || (err == nil && editor.chat) {
		persisted := readLoginSettings(t, path)
		t.Errorf("selected %s: expected editable reference; persisted environment_variable = %q, want %q (chat resumed: %t, alternate screen: %t)",
			id, persisted.Connections[id].EnvironmentVariable, replacement, editor.chat, editor.alternate)
		if editor.alternate {
			write("\x1b") // Cancel the unexpected picker.
			wait("chat after canceling the alternate screen", func(state loginTerminalState) bool { return state.chat })
		}
		if editor.chat || editor.alternate {
			exitChat()
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	assertLoginPrefill(t, editor.screen, before.EnvironmentVariable)
	after = editor.entry.ByteRange.End
	write("\x05\x15" + replacement + "\r") // End of input, clear to beginning, type, submit.
	if id != seed.Default {
		// ConfigureConnection runs before Kent offers to change the default.
		wait("default picker", func(state loginTerminalState) bool { return state.alternate && state.entries == 2 })
		write("\r") // Keep the current default.
	}
	wait("chat after /login", func(state loginTerminalState) bool { return state.chat })

	want := maps.Clone(seed.Connections)
	before.EnvironmentVariable = replacement
	want[id] = before
	persisted := readLoginSettings(t, path)
	if persisted.Model != seed.Model || persisted.Default != seed.Default || !maps.EqualFunc(persisted.Connections, want, sameLoginConnection) {
		t.Errorf("after editing %s: model=%q default=%q connections=%+v; want model=%q default=%q connections=%+v",
			id, persisted.Model, persisted.Default, persisted.Connections, seed.Model, seed.Default, want)
	}
	exitChat()
}

func sameLoginConnection(a, b loginConnection) bool {
	if a.Protocol != b.Protocol || a.EnvironmentVariable != b.EnvironmentVariable {
		return false
	}
	if a.Endpoint == nil || b.Endpoint == nil {
		return a.Endpoint == nil && b.Endpoint == nil
	}
	return *a.Endpoint == *b.Endpoint
}

func readLoginSettings(t *testing.T, path string) loginSettings {
	t.Helper()
	var persisted loginSettings
	if _, err := toml.DecodeFile(path, &persisted); err != nil {
		t.Fatal(err)
	}
	return persisted
}

func assertLoginPrefill(t *testing.T, screen analyzer.ScreenSnapshot, want string) {
	t.Helper()
	cursor := screen.Cursor
	if cursor.Col < len(want) {
		t.Fatalf("editor cursor is at column %d, original reference needs %d columns", cursor.Col, len(want))
	}
	got := screen.TextInRegion(analyzer.Region{Top: cursor.Row, Bottom: cursor.Row + 1, Left: cursor.Col - len(want), Right: cursor.Col})
	if got != want {
		t.Fatalf("editor prefilled with %q before cursor, want %q", got, want)
	}
}

type loginTerminalState struct {
	entry     *analyzer.PrivateModeChange
	screen    analyzer.ScreenSnapshot
	entries   int
	alternate bool
	editable  bool
	chat      bool
}

func waitLoginTerminal(ctx context.Context, terminal *driver.Session, after int64, accept func(loginTerminalState) bool) (loginTerminalState, error) {
	var state loginTerminalState
	for {
		select {
		case <-ctx.Done():
			return state, ctx.Err()
		case event, open := <-terminal.Events():
			if !open {
				return state, errors.New("terminal exited")
			}
			if event.Err != nil {
				return state, event.Err
			}
			if event.Kind == driver.SessionEventProcessExit {
				return state, fmt.Errorf("terminal exited: %+v", event.ProcessExit)
			}
			if event.Analysis != nil {
				state = loginStateAt(*event.Analysis, after)
				if state.entry != nil && !state.screen.IsBlank() && accept(state) {
					return state, nil
				}
			}
		}
	}
}

func loginStateAt(analysis analyzer.Analysis, after int64) loginTerminalState {
	var alternate, visible bool
	var alternateEntry, chatEntry *analyzer.PrivateModeChange
	entries := 0
	for _, mode := range analysis.PrivateModeChanges {
		switch mode.Mode {
		case 1049: // Alternate Screen
			visible = false
			if mode.Enabled {
				if !alternate && mode.ByteRange.End > after {
					entries++
					alternateEntry = &mode
				}
			} else {
				alternateEntry = nil
			}
			alternate = mode.Enabled
		case 25: // Cursor visibility
			visible = mode.Enabled
		case 1004: // Session TUI focus reporting
			if mode.Enabled && mode.ByteRange.End > after {
				chatEntry = &mode
			} else {
				chatEntry = nil
			}
		}
	}
	entry := chatEntry
	if alternate {
		entry = alternateEntry
	}
	return loginTerminalState{
		entry: entry, screen: analysis.Screen, entries: entries, alternate: alternate,
		editable: alternate && visible && analysis.Screen.Cursor.Row < analysis.Dimensions.Rows-1,
		chat:     !alternate && visible && chatEntry != nil,
	}
}
