package shell

import (
	"testing"

	"core/server/commandenv"
)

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
			preparedEnvironment, managed := prepared.environment.ManagedEnvironment()
			if !managed {
				t.Fatal("prepared command lost its managed environment")
			}
			if got, present := preparedEnvironment.Lookup("BASH_ENV"); !present || got != value {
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
