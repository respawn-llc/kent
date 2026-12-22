package commandenv

import (
	"reflect"
	"testing"
)

func TestBuildShellInvocationPreservesConfiguredLoginConventions(t *testing.T) {
	for _, test := range []struct {
		name      string
		shell     string
		argv0     string
		arguments []string
	}{
		{name: "bash", shell: "/bin/bash", argv0: "-bash", arguments: []string{"-l", "-c", "command"}},
		{name: "fish", shell: "/usr/bin/fish", argv0: "fish", arguments: []string{"--login", "-c", "command"}},
		{name: "csh", shell: "/bin/csh", argv0: "-csh", arguments: []string{"-c", "command"}},
		{name: "tcsh", shell: "/bin/tcsh", argv0: "-tcsh", arguments: []string{"-c", "command"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := BuildShellInvocation(test.shell, "command", true, false)
			if got.Argv0 != test.argv0 || !reflect.DeepEqual(got.Arguments, test.arguments) {
				t.Fatalf("login invocation = %#v, want argv0 %q and arguments %#v", got, test.argv0, test.arguments)
			}
		})
	}
}

func TestBuildShellInvocationKeepsExplicitNonLoginShells(t *testing.T) {
	for _, test := range []struct {
		shell string
		argv0 string
	}{
		{shell: "/bin/dash", argv0: "dash"},
		{shell: "/bin/ksh", argv0: "ksh"},
	} {
		got := BuildShellInvocation(test.shell, "command", false, true)
		if got.Argv0 != test.argv0 || !reflect.DeepEqual(got.Arguments, []string{"-c", "command"}) {
			t.Fatalf("%s invocation = %#v", test.shell, got)
		}
	}
}

func TestConfiguredShellFamilyRecognizesVersionedBash(t *testing.T) {
	for _, shell := range []string{"/bin/bash", "/bin/bash-3.2", "/opt/bin/bash-5.2"} {
		if family := ConfiguredShellFamily(shell); family != ShellFamilyBash {
			t.Errorf("shell family for %q = %d, want Bash", shell, family)
		}
	}
}

func TestBuildShellInvocationSuppressesManagedUserStartupByFamily(t *testing.T) {
	for _, test := range []struct {
		shell     string
		arguments []string
	}{
		{shell: "/bin/zsh", arguments: []string{"-f", "-c", "command"}},
		{shell: "/usr/bin/fish", arguments: []string{"--no-config", "-c", "command"}},
		{shell: "/bin/tcsh", arguments: []string{"-f", "-c", "command"}},
		{shell: "/opt/bin/bash-3.2", arguments: []string{"-c", "command"}},
	} {
		got := BuildShellInvocation(test.shell, "command", false, true)
		if !reflect.DeepEqual(got.Arguments, test.arguments) {
			t.Errorf("%s invocation arguments = %#v, want %#v", test.shell, got.Arguments, test.arguments)
		}
	}
}
