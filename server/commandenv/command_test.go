package commandenv

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestCommandContextPreservesNativeEnvironmentEntriesAndOrder(t *testing.T) {
	entries := []string{"=C:=C:\\work", "term=lowercase", "TERM=dumb"}
	selected := NativeCommandEnvironment([]string{"PATH=/launch"})
	selected.Exports = entries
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
	selected := ManagedCommandEnvironment(base)
	selected.Exports = []string{
		"PATH=/turn/bin",
		"JAVA_HOME=/turn/java",
		"TERM=dumb",
	}
	command, err := CommandContext(context.Background(), selected, "/absolute/tool")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(command.Env, selected.Exports) {
		t.Fatalf("managed child environment = %#v, want final exports %#v", command.Env, selected.Exports)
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

func TestLookupEntryUsesLastExactExport(t *testing.T) {
	entries := []string{
		"PATH=/startup/bin",
		"PATH_EXTRA=/unrelated/bin",
		"PATH=/turn/bin",
	}
	if got, present := LookupEntry(entries, "PATH"); !present || got != "/turn/bin" {
		t.Fatalf("effective PATH = %q, present %t; want /turn/bin", got, present)
	}
	if got, present := LookupEntry(entries, "PATH_EXTRA"); !present || got != "/unrelated/bin" {
		t.Fatalf("PATH_EXTRA = %q, present %t; want /unrelated/bin", got, present)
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
