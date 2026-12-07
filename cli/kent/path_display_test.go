package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	worktreepb "core/shared/protoapi/gen/kent/api/worktree"

	"github.com/google/uuid"
)

func TestProjectListPathDisplay(t *testing.T) {
	fixture := newWorktreeCommandFixture(t)
	root, err := filepath.EvalSymlinks(fixture.a.CanonicalRoot)
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Dir(root)
	t.Setenv("HOME", home)
	t.Chdir(fixture.a.CanonicalRoot)
	t.Run("JSON pages", func(t *testing.T) {
		assertProjectListJSONPages(t, fixture)
	})
	var out, stderr bytes.Buffer
	if code := projectListSubcommand(nil, &out, &stderr); code != 0 {
		t.Fatalf("project list exited %d: %s", code, &stderr)
	}
	id := fixture.a.ProjectID
	if _, err := uuid.Parse(id); err != nil {
		t.Fatalf("new Project ID %q is not a UUID: %v", id, err)
	}
	wantPaths := map[string]string{
		fixture.a.ProjectKey:     "./",
		fixture.other.ProjectKey: "~/" + filepath.Base(fixture.b.CanonicalRoot),
	}
	for _, row := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		label, path, ok := strings.Cut(row, "):")
		open := strings.LastIndexByte(label, '(')
		if !ok || open < 0 {
			t.Fatalf("could not read Project selector and path from row %q", row)
		}
		selector := strings.TrimSpace(label[open+1:])
		wantPath, ok := wantPaths[selector]
		if !ok {
			t.Fatalf("unexpected Project selector %q in row %q", selector, row)
		}
		if path = strings.TrimSpace(path); path != wantPath {
			t.Fatalf("Project %q path = %q, want %q", selector, path, wantPath)
		}
		delete(wantPaths, selector)
	}
	if len(wantPaths) != 0 {
		t.Fatalf("Project list omitted selectors and paths %v", wantPaths)
	}
	out.Reset()
	if code := projectListSubcommand([]string{"--json"}, &out, &stderr); code != 0 {
		t.Fatalf("project list --json exited %d: %s", code, &stderr)
	}
	var projects []struct {
		ID   string `json:"project_id"`
		Key  string `json:"project_key"`
		Root string `json:"root_path"`
	}
	if err := json.Unmarshal(out.Bytes(), &projects); err != nil {
		t.Fatal(err)
	}
	for _, project := range projects {
		if project.ID == id && project.Key == fixture.a.ProjectKey && project.Root == root {
			return
		}
	}
	t.Fatalf("project list JSON omitted the key, UUID, or canonical path: %s", &out)
}

func assertProjectListJSONPages(t *testing.T, fixture worktreeCommandFixture) {
	t.Helper()
	seen := make(map[string]bool)
	for offset, wantRows := range []int{1, 1, 0} {
		var out, stderr bytes.Buffer
		if code := projectListSubcommand([]string{"--json", "--limit", "1", "--offset", strconv.Itoa(offset)}, &out, &stderr); code != 0 {
			t.Fatalf("project list offset %d exited %d: %s", offset, code, &stderr)
		}
		var projects []projectIdentityOutput
		if err := json.Unmarshal(out.Bytes(), &projects); err != nil {
			t.Fatal(err)
		}
		if projects == nil || len(projects) != wantRows {
			t.Fatalf("page at offset %d = %s, want %d projects", offset, &out, wantRows)
		}
		for _, project := range projects {
			if seen[project.ID] {
				t.Fatalf("Project %s appeared on multiple pages", project.ID)
			}
			seen[project.ID] = true
		}
		wantContinuation := ""
		if offset == 0 {
			wantContinuation = nextOffsetLine(1) + "\n"
		}
		if stderr.String() != wantContinuation {
			t.Fatalf("continuation at offset %d = %q, want %q", offset, &stderr, wantContinuation)
		}
	}
	if !seen[fixture.a.ProjectID] || !seen[fixture.other.ProjectID] {
		t.Fatalf("unexpected listed Projects: %v", seen)
	}
}

func TestProjectListRejectsInvalidPagination(t *testing.T) {
	for _, args := range [][]string{{"--offset", "-1"}, {"--offset", "2147483648"}, {"--limit", "0"}, {"--limit", "101"}} {
		var out, stderr bytes.Buffer
		if code := projectListSubcommand(args, &out, &stderr); code != 2 {
			t.Fatalf("project list %v exited %d: %s", args, code, &stderr)
		}
	}
}

func TestWorktreeListPathDisplayPreservesNonPathSelectors(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, "external")
	entries := []*worktreepb.ListEntry{
		{Topology: &worktreepb.TopologyEntry{Topology: &worktreepb.TopologyEntry_External{
			External: &worktreepb.ExternalFacts{Git: &worktreepb.GitFacts{CanonicalRoot: path}},
		}}, Projection: &worktreepb.ListProjection{Selector: path}},
	}
	var out bytes.Buffer
	if err := writeWorktreeList(&out, entries, false); err != nil {
		t.Fatal(err)
	}
	selector := strings.Fields(out.String())[0]
	if selector != "~/external" || entries[0].Projection.Selector != path {
		t.Fatalf("worktree list path = %q; canonical selector = %q", selector, entries[0].Projection.Selector)
	}
	entries[0].Projection.Selector = "feature/path-like-branch"
	out.Reset()
	if err := writeWorktreeList(&out, entries, false); err != nil {
		t.Fatal(err)
	}
	if fields := strings.Fields(out.String()); fields[0] != entries[0].Projection.Selector {
		t.Fatalf("non-path selector changed: %q", fields[0])
	}
}
