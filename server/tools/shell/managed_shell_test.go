package shell

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"core/server/commandenv"
)

func TestManagedBashRestoresBASHENVForTheCommandAndItsChild(t *testing.T) {
	for _, test := range []struct {
		name      string
		value     *string
		wantState string
	}{
		{name: "absent", wantState: "unset:"},
		{name: "empty", value: stringPointer(""), wantState: "set:"},
		{name: "set", value: stringPointer("/canary/user-startup"), wantState: "set:/canary/user-startup"},
	} {
		t.Run(test.name, func(t *testing.T) {
			environment := []string{"PATH=/bin:/usr/bin"}
			if test.value != nil {
				environment = append(environment, "BASH_ENV="+*test.value)
			}
			prepared, err := prepareManagedShell(managedShellInvocation{
				shell: stringPointer("/bin/bash"),
				command: `if [ "${BASH_ENV+x}" = x ]; then printf 'set:%s|' "$BASH_ENV"; else printf 'unset:|'; fi` +
					`; /bin/sh -c 'if [ "${BASH_ENV+x}" = x ]; then printf "set:%s" "$BASH_ENV"; else printf "unset:"; fi'`,
			}, environment)
			if err != nil {
				t.Fatal(err)
			}
			selected, err := commandenv.NewEnvironment(prepared.environment)
			if err != nil {
				t.Fatal(err)
			}
			if _, present := selected.Lookup("BASH_ENV"); present {
				t.Fatal("BASH_ENV was active while the wrapper shell started")
			}
			if test.value != nil && slices.Contains(prepared.command, *test.value) {
				t.Fatal("BASH_ENV value was interpolated into shell arguments")
			}
			command := exec.CommandContext(t.Context(), prepared.command[0], prepared.command[1:]...)
			command.Env = prepared.environment
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("run managed shell command: %v: %s", err, output)
			}
			want := test.wantState + "|" + test.wantState
			if strings.TrimSpace(string(output)) != want {
				t.Fatalf("command environment output = %q, want %q", output, want)
			}
		})
	}
}

func stringPointer(value string) *string {
	return &value
}
