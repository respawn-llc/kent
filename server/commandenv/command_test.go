package commandenv

import (
	"context"
	"reflect"
	"testing"
)

func TestCommandContextPreservesNativeEnvironmentEntriesAndOrder(t *testing.T) {
	entries := []string{"=C:=C:\\work", "term=lowercase", "TERM=dumb"}
	selected, err := NativeCommandEnvironment([]string{"PATH=/launch"}).WithEntries(entries)
	if err != nil {
		t.Fatal(err)
	}
	command, err := CommandContext(
		context.Background(),
		selected,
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

func TestCommandContextKeepsManagedEnvironmentAfterEntryOverlays(t *testing.T) {
	base, err := NewEnvironment([]string{"PATH=/startup/bin", "JAVA_HOME=/startup/java"})
	if err != nil {
		t.Fatal(err)
	}
	selected, err := ManagedCommandEnvironment(base).WithEntries([]string{
		"PATH=/turn/bin",
		"JAVA_HOME=/turn/java",
		"TERM=dumb",
	})
	if err != nil {
		t.Fatal(err)
	}
	command, err := CommandContext(context.Background(), selected, "/absolute/tool")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"JAVA_HOME=/turn/java", "PATH=/turn/bin", "TERM=dumb"}
	if !reflect.DeepEqual(command.Env, want) {
		t.Fatalf("managed command environment = %#v, want %#v", command.Env, want)
	}
}
