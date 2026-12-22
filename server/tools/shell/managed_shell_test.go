package shell

import (
	"slices"
	"testing"

	"core/server/commandenv"
)

func TestPrepareManagedShellKeepsExplicitNonLoginShellChoices(t *testing.T) {
	environment, err := commandenv.NewEnvironment([]string{"PATH=/developer/bin"})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		shell string
		argv0 string
	}{
		{shell: "/bin/dash", argv0: "dash"},
		{shell: "/bin/ksh", argv0: "ksh"},
	} {
		prepared, err := prepareManagedShell(managedShellInvocation{
			shell: stringPointer(test.shell), command: "command",
		}, commandenv.ManagedCommandEnvironment(environment))
		if err != nil {
			t.Fatalf("%s: %v", test.shell, err)
		}
		if prepared.argv0 != test.argv0 || !slices.Equal(prepared.command, []string{test.shell, "-c", "command"}) {
			t.Errorf("%s invocation = %#v", test.shell, prepared)
		}
	}
}

func TestPrepareManagedShellUsesSharedLoginConvention(t *testing.T) {
	environment, err := commandenv.NewEnvironment([]string{"PATH=/developer/bin"})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := prepareManagedShell(managedShellInvocation{
		shell: stringPointer("/bin/tcsh"), command: "command", login: true,
	}, commandenv.ManagedCommandEnvironment(environment))
	if err != nil {
		t.Fatal(err)
	}
	if prepared.argv0 != "-tcsh" || !slices.Equal(prepared.command, []string{"/bin/tcsh", "-c", "command"}) {
		t.Fatalf("login invocation = %#v", prepared)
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
