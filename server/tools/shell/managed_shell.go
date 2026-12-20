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
	environment commandenv.Environment
	argv0       string
}

func prepareManagedShell(invocation managedShellInvocation, selectedEnvironment commandenv.Environment) (preparedManagedShell, error) {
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
	script := invocation.command
	if !invocation.login {
		var err error
		script, selectedEnvironment, err = prepareManagedCommand(shell, script, selectedEnvironment)
		if err != nil {
			return preparedManagedShell{}, err
		}
	}
	shellInvocation := commandenv.BuildShellInvocation(shell, script, invocation.login, !invocation.login)
	command := append([]string{shell}, shellInvocation.Arguments...)
	return preparedManagedShell{command: command, environment: selectedEnvironment, argv0: shellInvocation.Argv0}, nil
}

func prepareManagedCommand(shell, userCommand string, environment commandenv.Environment) (string, commandenv.Environment, error) {
	if value, present := environment.Lookup("BASH_ENV"); present {
		key, err := bashEnvironmentTransferKey(environment)
		if err != nil {
			return "", commandenv.Environment{}, err
		}
		environment = environment.With("BASH_ENV", "/dev/null").With(key, value)
		var prelude string
		switch filepath.Base(shell) {
		case "fish":
			prelude = `set -gx BASH_ENV "$` + key + `"` + "\nset -e " + key + "\n"
		case "csh", "tcsh":
			prelude = `setenv BASH_ENV "$` + key + `"` + "\nunsetenv " + key + "\n"
		default:
			prelude = `export BASH_ENV="$` + key + `"` + "\nunset " + key + "\n"
		}
		return prelude + userCommand, environment, nil
	}
	return userCommand, environment, nil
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
