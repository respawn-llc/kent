package commandenv

import (
	"context"
	"reflect"
	"strings"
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
	got := make(map[string]string, len(command.Env))
	for _, entry := range command.Env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("managed command export has no separator: %q", entry)
		}
		got[key] = value
	}
	want := map[string]string{
		"JAVA_HOME": "/turn/java",
		"PATH":      "/turn/bin",
		"TERM":      "dumb",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("managed command exports = %#v, want %#v", got, want)
	}
}

func TestCommandContextTreatsZeroValueAsNativeInheritance(t *testing.T) {
	command, err := CommandContext(context.Background(), CommandEnvironment{}, "/absolute/tool")
	if err != nil {
		t.Fatal(err)
	}
	if command.Env != nil {
		t.Fatalf("zero-value command environment = %#v, want inherited process environment", command.Env)
	}
}

func TestCommandContextPreservesExplicitEmptyNativeEnvironment(t *testing.T) {
	command, err := CommandContext(context.Background(), NativeCommandEnvironment([]string{}), "/absolute/tool")
	if err != nil {
		t.Fatal(err)
	}
	if command.Env == nil || len(command.Env) != 0 {
		t.Fatalf("explicit empty command environment = %#v, want a non-nil empty list", command.Env)
	}
}
