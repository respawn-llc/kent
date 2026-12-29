package runtimewire

import (
	"path/filepath"
	"testing"

	"core/shared/config"
)

func TestFilesystemContextProtectsNamespaceWithoutCurrentWorktree(t *testing.T) {
	baseDir := t.TempDir()
	workspace := t.TempDir()
	roots := ExecutionRoots{Workspace: workspace, Workdir: workspace}
	filesystem, err := roots.FilesystemContext("project", baseDir, []string{filepath.Join(baseDir, "other-agent")})
	if err != nil {
		t.Fatal(err)
	}
	pathContext := filesystem.ManagedWorktree
	if pathContext == nil {
		t.Fatal("configured managed-worktree base has no protection")
	}
	foreignPath := filepath.Join(baseDir, "other-agent", "file.txt")
	resolvedPath, err := config.ResolveExistingAncestorRealPath(foreignPath)
	if err != nil {
		t.Fatalf("ResolveExistingAncestorRealPath: %v", err)
	}
	if !pathContext.IsForeignManagedWorktreePath(resolvedPath) {
		t.Fatal("managed-worktree namespace path was not classified as foreign without a current Worktree")
	}
}
