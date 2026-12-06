package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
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
	var out, stderr bytes.Buffer
	if code := projectListSubcommand(nil, &out, &stderr); code != 0 {
		t.Fatalf("project list exited %d: %s", code, &stderr)
	}
	id := fixture.a.ProjectID
	if _, err := uuid.Parse(id); err != nil {
		t.Fatalf("new Project ID %q is not a UUID: %v", id, err)
	}
	if !strings.Contains(out.String(), id[:8]) || !strings.Contains(out.String(), "./") {
		t.Fatalf("project list omitted the readable project identifier or path: %s", &out)
	}
	out.Reset()
	if code := projectListSubcommand([]string{"--json"}, &out, &stderr); code != 0 {
		t.Fatalf("project list --json exited %d: %s", code, &stderr)
	}
	var projects []struct {
		ID   string `json:"project_id"`
		Root string `json:"root_path"`
	}
	if err := json.Unmarshal(out.Bytes(), &projects); err != nil {
		t.Fatal(err)
	}
	for _, project := range projects {
		if project.ID == id && project.Root == root {
			return
		}
	}
	t.Fatalf("project list JSON omitted the canonical ID and path: %s", &out)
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
