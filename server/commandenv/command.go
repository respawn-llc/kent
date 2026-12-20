package commandenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func CommandContext(
	ctx context.Context,
	environment CommandEnvironment,
	name string,
	args ...string,
) (*exec.Cmd, error) {
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("command executable is required")
	}
	if environment.ResolveExecutable && environment.Values == nil {
		return nil, errors.New("command environment is required for executable lookup")
	}
	executable := name
	if environment.ResolveExecutable {
		resolved, err := resolveExecutable(name, *environment.Values)
		if err != nil {
			return nil, err
		}
		executable = resolved
	}
	command := exec.CommandContext(ctx, executable, args...)
	command.Args[0] = name
	if environment.Values != nil {
		command.Env = environment.Values.Entries()
	}
	return command, nil
}

func resolveExecutable(name string, environment Environment) (string, error) {
	if strings.ContainsRune(name, filepath.Separator) {
		return name, nil
	}
	path, present := environment.Lookup("PATH")
	if !present {
		return "", fmt.Errorf("resolve executable %q without an effective PATH: %w", name, exec.ErrNotFound)
	}
	for _, directory := range filepath.SplitList(path) {
		if directory == "" {
			directory = "."
		}
		candidate := filepath.Join(directory, name)
		info, err := os.Stat(candidate)
		if err != nil || !info.Mode().IsRegular() || !canExecute(candidate) {
			continue
		}
		if !filepath.IsAbs(candidate) {
			absolute, err := filepath.Abs(candidate)
			if err != nil {
				return "", err
			}
			candidate = absolute
		}
		return candidate, nil
	}
	return "", fmt.Errorf("resolve executable %q in effective PATH: %w", name, exec.ErrNotFound)
}
