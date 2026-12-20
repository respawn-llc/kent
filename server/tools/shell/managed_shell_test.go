package shell

import (
	"slices"
	"strings"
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
		}, environment)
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
	}, environment)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.argv0 != "-tcsh" || !slices.Equal(prepared.command, []string{"/bin/tcsh", "-c", "command"}) {
		t.Fatalf("login invocation = %#v", prepared)
	}
}

func TestPrepareManagedBashStagesSelectedBASHENVOutsideWrapperEnvironment(t *testing.T) {
	for _, test := range []struct {
		name  string
		value *string
	}{
		{name: "absent"},
		{name: "empty", value: stringPointer("")},
		{name: "set", value: stringPointer("/developer/bashrc")},
	} {
		t.Run(test.name, func(t *testing.T) {
			entries := []string{"PATH=/developer/bin"}
			if test.value != nil {
				entries = append(entries, "BASH_ENV="+*test.value)
			}
			environment, err := commandenv.NewEnvironment(entries)
			if err != nil {
				t.Fatal(err)
			}
			prepared, err := prepareManagedShell(managedShellInvocation{
				shell: stringPointer("/bin/bash"), command: "command",
			}, environment)
			if err != nil {
				t.Fatal(err)
			}
			if _, present := prepared.environment.Lookup("BASH_ENV"); present {
				t.Fatal("BASH_ENV is active during wrapper startup")
			}
			if test.value == nil {
				if len(prepared.environment.Entries()) != 1 || len(prepared.command) != 5 {
					t.Fatal("wrapper added a BASH_ENV transfer when the variable was absent")
				}
				return
			}
			var transferKey string
			for _, entry := range prepared.environment.Entries() {
				key, value, ok := strings.Cut(entry, "=")
				if ok && key != "PATH" {
					if transferKey != "" || value != *test.value {
						t.Fatalf("unexpected transferred environment entry %q", entry)
					}
					transferKey = key
				}
			}
			if transferKey == "" {
				t.Fatalf("BASH_ENV was not safely staged for the submitted command: %#v", prepared.command)
			}
		})
	}
}

func stringPointer(value string) *string {
	return &value
}
