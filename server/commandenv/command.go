package commandenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	if environment.Managed != nil && environment.Native != nil {
		return nil, errors.New("command environment cannot contain both native and managed exports")
	}
	executable := name
	if environment.Managed != nil {
		resolved, err := resolveExecutable(name, *environment.Managed)
		if err != nil {
			return nil, err
		}
		executable = resolved
	}
	command := exec.CommandContext(ctx, executable, args...)
	command.Args[0] = name
	if environment.Managed != nil {
		command.Env = environment.Managed.Entries()
	} else if environment.Native != nil {
		command.Env = slices.Clone(environment.Native)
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
