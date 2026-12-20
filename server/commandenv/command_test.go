package commandenv

import (
	"context"
	"reflect"
	"testing"
)

func TestCommandContextPreservesNativeEnvironmentEntriesAndOrder(t *testing.T) {
	entries := []string{"=C:=C:\\work", "term=lowercase", "TERM=dumb"}
	command, err := CommandContext(
		context.Background(),
		CommandEnvironment{Native: entries},
		"/absolute/git",
		"status",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(command.Env, entries) {
		t.Fatalf("native command environment = %#v, want %#v", command.Env, entries)
	}
}
