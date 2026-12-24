package shell

import (
	"errors"
	"fmt"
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
	environment commandenv.CommandEnvironment
	argv0       string
}

func prepareManagedShell(
	invocation managedShellInvocation,
	selectedCommandEnvironment commandenv.CommandEnvironment,
) (preparedManagedShell, error) {
	selectedEnvironment, managed := selectedCommandEnvironment.ManagedEnvironment()
	if !managed {
		return preparedManagedShell{}, errors.New("managed shell command requires a managed environment")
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
	script := invocation.command
	if !invocation.login && commandenv.ConfiguredShellFamily(shell) == commandenv.ShellFamilyBash {
		var err error
		script, selectedEnvironment, err = prepareManagedBash(script, selectedEnvironment)
		if err != nil {
			return preparedManagedShell{}, err
		}
	}
	shellInvocation := commandenv.BuildShellInvocation(shell, script, invocation.login, !invocation.login)
	command := append([]string{shell}, shellInvocation.Arguments...)
	preparedEnvironment, err := selectedCommandEnvironment.WithManagedEnvironment(selectedEnvironment)
	if err != nil {
		return preparedManagedShell{}, err
	}
	return preparedManagedShell{command: command, environment: preparedEnvironment, argv0: shellInvocation.Argv0}, nil
}

func prepareManagedBash(userCommand string, environment commandenv.Environment) (string, commandenv.Environment, error) {
	if value, present := environment.Lookup("BASH_ENV"); present {
		key, err := bashEnvironmentTransferKey(environment)
		if err != nil {
			return "", commandenv.Environment{}, err
		}
		environment = environment.With("BASH_ENV", "/dev/null").With(key, value)
		prelude := `export BASH_ENV="$` + key + `"` + "\nunset " + key + "\n"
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
