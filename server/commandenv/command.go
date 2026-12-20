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
	service *ServiceEnvironment,
	name string,
	environment []string,
	args ...string,
) (*exec.Cmd, error) {
	if service == nil {
		command := exec.CommandContext(ctx, name, args...)
		if environment != nil {
			command.Env = append([]string(nil), environment...)
		}
		return command, nil
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("command executable is required")
	}
	effective, err := NewEnvironment(environment)
	if err != nil {
		return nil, err
	}
	resolved, err := resolveExecutable(name, effective)
	if err != nil {
		return nil, err
	}
	command := exec.CommandContext(ctx, resolved, args...)
	command.Args[0] = name
	command.Path = resolved
	command.Env = effective.Entries()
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
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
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
