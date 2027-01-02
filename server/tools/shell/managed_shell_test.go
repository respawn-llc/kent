package shell

import (
	"context"
	"testing"

	"core/server/commandenv"
)

func TestPrepareManagedBashRestoresBASHENVForCommand(t *testing.T) {
	value := "/developer/bash startup\nprofile"
	environment, err := commandenv.NewEnvironment([]string{
		"PATH=/usr/bin:/bin",
		"SHELL=/bin/bash",
		"BASH_ENV=" + value,
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := prepareManagedShell(managedShellInvocation{
		command: `printf '%s' "$BASH_ENV"`,
	}, commandenv.ManagedCommandEnvironment(environment))
	if err != nil {
		t.Fatal(err)
	}
	command, err := commandenv.CommandContext(
		context.Background(),
		prepared.environment,
		prepared.command[0],
		prepared.command[1:]...,
	)
	if err != nil {
		t.Fatal(err)
	}
	output, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := string(output); got != value {
		t.Fatalf("command BASH_ENV = %q, want the captured value", got)
	}
}

func TestPrepareManagedShellPreservesBASHENVForOtherShellFamilies(t *testing.T) {
	value := "/developer/bash\nstartup"
	environment, err := commandenv.NewEnvironment([]string{
		"PATH=/developer/bin",
		"BASH_ENV=" + value,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, shell := range []string{"/bin/tcsh", "/usr/bin/fish", "/usr/bin/nu", "/bin/sh"} {
		t.Run(shell, func(t *testing.T) {
			prepared, err := prepareManagedShell(managedShellInvocation{
				shell: stringPointer(shell), command: "command",
			}, commandenv.ManagedCommandEnvironment(environment))
			if err != nil {
				t.Fatal(err)
			}
			if !prepared.environment.Managed {
				t.Fatal("prepared command lost its managed environment")
			}
			if got, present := commandenv.LookupEntry(prepared.environment.Exports, "BASH_ENV"); !present || got != value {
				t.Fatalf("selected BASH_ENV = %q, present %t; want the captured value", got, present)
			}
			if prepared.command[len(prepared.command)-1] != "command" {
				t.Fatalf("submitted command changed for %s: %#v", shell, prepared.command)
			}
		})
	}
}

func stringPointer(value string) *string {
	return &value
}
