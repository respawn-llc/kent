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
	if !selectedCommandEnvironment.Managed {
		return preparedManagedShell{}, errors.New("managed shell command requires a managed environment")
	}
	shell := ""
	if invocation.shell != nil {
		shell = strings.TrimSpace(*invocation.shell)
	} else {
		shell, _ = commandenv.LookupEntry(selectedCommandEnvironment.Exports, "SHELL")
		shell = strings.TrimSpace(shell)
	}
	if shell == "" {
		return preparedManagedShell{}, errors.New("managed shell command has no configured account shell")
	}
	script := invocation.command
	if !invocation.login && commandenv.ConfiguredShellFamily(shell) == commandenv.ShellFamilyBash {
		var err error
		script, selectedCommandEnvironment.Exports, err = prepareManagedBash(
			script,
			selectedCommandEnvironment.Exports,
		)
		if err != nil {
			return preparedManagedShell{}, err
		}
	}
	shellInvocation := commandenv.BuildShellInvocation(shell, script, invocation.login, !invocation.login)
	command := append([]string{shell}, shellInvocation.Arguments...)
	return preparedManagedShell{
		command: command, environment: selectedCommandEnvironment, argv0: shellInvocation.Argv0,
	}, nil
}

func prepareManagedBash(userCommand string, environment []string) (string, []string, error) {
	if value, present := commandenv.LookupEntry(environment, "BASH_ENV"); present {
		key, err := bashEnvironmentTransferKey(environment)
		if err != nil {
			return "", nil, err
		}
		environment = append(environment, "BASH_ENV=/dev/null", key+"="+value)
		prelude := `export BASH_ENV="$` + key + `"` + "\nunset " + key + "\n"
		return prelude + userCommand, environment, nil
	}
	return userCommand, environment, nil
}

func bashEnvironmentTransferKey(environment []string) (string, error) {
	id, err := uuid.NewRandom()
	if err != nil {
		return "", fmt.Errorf("prepare Bash startup environment transfer: %w", err)
	}
	key := "KENT_INTERNAL_BASH_ENV_" + strings.ReplaceAll(id.String(), "-", "_")
	if _, present := commandenv.LookupEntry(environment, key); present {
		return "", errors.New("Bash startup environment transfer key already exists")
	}
	return key, nil
}
