package startupconfig

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"core/shared/config"
	"core/shared/sessioncontract"
	"core/shared/sessionenv"
)

type Request struct {
	WorkspaceRoot string
	LoadOptions   config.LoadOptions
}

type SessionConfigResult struct {
	Config config.Connection
	Local  config.LocalPreferences
}

func ResolveSessionConfig(req Request) (SessionConfigResult, error) {
	workspaceRoot, err := ResolveWorkspaceRoot(req.WorkspaceRoot)
	if err != nil {
		return SessionConfigResult{}, err
	}
	connection, local, err := config.LoadInteractiveConnectionDiscovery(workspaceRoot, req.LoadOptions)
	if err != nil {
		return SessionConfigResult{}, err
	}
	return SessionConfigResult{Config: connection, Local: local}, nil
}

func ResolveRunPromptConfig(req Request) (config.Connection, error) {
	workspaceRoot, err := ResolveWorkspaceRoot(req.WorkspaceRoot)
	if err != nil {
		return config.Connection{}, err
	}
	return config.LoadConnectionDiscovery(workspaceRoot, req.LoadOptions)
}

func ResolveWorkspaceRoot(workspaceRoot string) (string, error) {
	trimmed := strings.TrimSpace(workspaceRoot)
	if trimmed == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		trimmed = cwd
	}
	return filepath.Abs(trimmed)
}

// ErrWorkspaceContextSessionUnavailable marks the implicit workspace-context
// lookup that could not find or access the referenced Session in the selected Project.
// It wraps sessioncontract.ErrSessionNotFound so callers and tests can
// distinguish the workspace-context guidance path from a strict explicit
// session lookup with errors.Is rather than matching rendered message text.
var ErrWorkspaceContextSessionUnavailable = errors.New("workspace context session is unavailable")

func WorkspaceContextSessionError(sessionID string, err error) error {
	if errors.Is(err, sessioncontract.ErrSessionNotFound) {
		return fmt.Errorf("The calling Kent session %s could not be found or is unavailable. Check the selected Project, unset %s, or run from a live Kent shell: %w: %w", strings.TrimSpace(sessionID), sessionenv.SessionIDEnv, ErrWorkspaceContextSessionUnavailable, err)
	}
	return fmt.Errorf("resolve %s workspace context %q: %w", sessionenv.SessionIDEnv, strings.TrimSpace(sessionID), err)
}
