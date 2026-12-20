package shell

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"core/server/commandenv"
	"github.com/google/uuid"
)

type managedShellInvocation struct {
	shell   *string
	command string
	login   bool
}

type preparedManagedShell struct {
	command     []string
	environment []string
}

func prepareManagedShell(invocation managedShellInvocation, environment []string) (preparedManagedShell, error) {
	selectedEnvironment, err := commandenv.NewEnvironment(environment)
	if err != nil {
		return preparedManagedShell{}, err
	}
	shell := ""
	if invocation.shell != nil {
		shell = strings.TrimSpace(*invocation.shell)
	} else {
		shell, _ = selectedEnvironment.Lookup("SHELL")
		shell = strings.TrimSpace(shell)
	}
	if shell == "" {
		return preparedManagedShell{}, errors.New("managed shell command has no configured account shell")
	}
	if invocation.login {
		return preparedManagedShell{
			command:     []string{shell, "-lc", invocation.command},
			environment: selectedEnvironment.Entries(),
		}, nil
	}
	switch filepath.Base(shell) {
	case "bash":
		return prepareManagedBash(shell, invocation.command, selectedEnvironment)
	case "zsh":
		return preparedManagedShell{
			command:     []string{shell, "-f", "-c", invocation.command},
			environment: selectedEnvironment.Entries(),
		}, nil
	case "fish":
		return preparedManagedShell{
			command:     []string{shell, "--no-config", "-c", invocation.command},
			environment: selectedEnvironment.Entries(),
		}, nil
	case "csh", "tcsh":
		return preparedManagedShell{
			command:     []string{shell, "-f", "-c", invocation.command},
			environment: selectedEnvironment.Entries(),
		}, nil
	case "sh":
		return preparedManagedShell{
			command:     []string{shell, "-c", invocation.command},
			environment: selectedEnvironment.Entries(),
		}, nil
	default:
		return preparedManagedShell{}, fmt.Errorf("managed command startup suppression is unsupported for shell %q", shell)
	}
}

func prepareManagedBash(shell string, userCommand string, environment commandenv.Environment) (preparedManagedShell, error) {
	script := userCommand
	if value, present := environment.Lookup("BASH_ENV"); present {
		key, err := bashEnvironmentTransferKey(environment)
		if err != nil {
			return preparedManagedShell{}, err
		}
		environment = environment.Without("BASH_ENV").With(key, value)
		script = `export BASH_ENV="$` + key + `"` + "\nunset " + key + "\n" + userCommand
	}
	return preparedManagedShell{
		command:     []string{shell, "--noprofile", "--norc", "-c", script},
		environment: environment.Entries(),
	}, nil
}

func bashEnvironmentTransferKey(environment commandenv.Environment) (string, error) {
	id, err := uuid.NewRandom()
	if err != nil {
		return "", fmt.Errorf("prepare Bash startup environment transfer: %w", err)
	}
	key := "KENT_INTERNAL_BASH_ENV_" + strings.ReplaceAll(id.String(), "-", "_")
	if _, present := environment.Lookup(key); present {
		return "", errors.New("Bash startup environment transfer key already exists")
	}
	return key, nil
}
