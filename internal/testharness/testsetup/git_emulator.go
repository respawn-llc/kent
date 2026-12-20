package testsetup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"core/shared/config"
)

const fixtureCommit = "1234567890abcdef1234567890abcdef12345678"

var errFixtureGitRef = errors.New("fixture Git ref not found")

type GitEmulator struct {
	mu           sync.Mutex
	repositories map[string]*fixtureGitRepository
}

type fixtureGitRepository struct {
	root      string
	worktrees map[string]fixtureGitWorktree
	branches  map[string]string
}

type fixtureGitWorktree struct {
	branch *string
	commit string
}

func NewGitEmulator() *GitEmulator {
	return &GitEmulator{repositories: map[string]*fixtureGitRepository{}}
}

func (g *GitEmulator) RegisterRepository(t testing.TB, root string) {
	t.Helper()
	canonical, err := config.CanonicalWorkspaceRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(canonical, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.repositories[canonical] = &fixtureGitRepository{
		root: canonical, branches: map[string]string{"main": fixtureCommit},
		worktrees: map[string]fixtureGitWorktree{canonical: {branch: new("main"), commit: fixtureCommit}},
	}
}

func (g *GitEmulator) Output(ctx context.Context, dir string, args ...string) ([]byte, error) {
	output, _, err := g.Run(ctx, dir, args...)
	return output, err
}

func (g *GitEmulator) Run(ctx context.Context, dir string, args ...string) ([]byte, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, -1, err
	}
	dir, err := config.CanonicalWorkspaceRoot(dir)
	if err != nil {
		return nil, 128, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, repo := range g.repositories {
		if worktree, ok := repo.worktrees[dir]; ok {
			result, err := repo.run(dir, worktree, args)
			switch {
			case err == nil:
				return []byte(result), 0, nil
			case errors.Is(err, errFixtureGitRef):
				return nil, 1, err
			default:
				return nil, 128, err
			}
		}
	}
	return nil, 128, fmt.Errorf("no fixture Git repository at %s", dir)
}

func (r *fixtureGitRepository) run(dir string, tree fixtureGitWorktree, args []string) (string, error) {
	switch {
	case slices.Equal(args, []string{"rev-parse", "--show-toplevel"}):
		return dir + "\n", nil
	case slices.Equal(args, []string{"rev-parse", "--git-common-dir"}),
		slices.Equal(args, []string{"rev-parse", "--path-format=absolute", "--git-common-dir"}):
		return filepath.Join(r.root, ".git") + "\n", nil
	case slices.Equal(args, []string{"symbolic-ref", "--quiet", "HEAD"}):
		if tree.branch != nil {
			return "refs/heads/" + *tree.branch + "\n", nil
		}
		return "", errFixtureGitRef
	case slices.Equal(args, []string{"symbolic-ref", "--quiet", "--short", "HEAD"}):
		if tree.branch != nil {
			return *tree.branch + "\n", nil
		}
		return "", errFixtureGitRef
	case slices.Equal(args, []string{"remote"}), slices.Equal(args, []string{"status", "--porcelain=v1", "-z"}):
		return "", nil
	case slices.Equal(args, []string{"worktree", "list", "--porcelain"}):
		var out strings.Builder
		r.writeWorktree(&out, r.root)
		for _, path := range slices.Sorted(maps.Keys(r.worktrees)) {
			if path != r.root {
				r.writeWorktree(&out, path)
			}
		}
		return out.String(), nil
	case slices.Equal(args, []string{"for-each-ref", "--format=%(refname) %(objectname)", "refs/heads"}):
		var out strings.Builder
		for _, branch := range slices.Sorted(maps.Keys(r.branches)) {
			fmt.Fprintf(&out, "refs/heads/%s %s\n", branch, r.branches[branch])
		}
		return out.String(), nil
	case len(args) == 4 && slices.Equal(args[:3], []string{"rev-parse", "--verify", "--quiet"}):
		ref := strings.TrimSuffix(strings.TrimSuffix(args[3], "^{object}"), "^{commit}")
		commit, _, err := r.resolve(ref, tree)
		return commit, err
	case len(args) == 5 && slices.Equal(args[:4], []string{"rev-parse", "--symbolic-full-name", "--verify", "--quiet"}):
		_, branch, err := r.resolve(args[4], tree)
		if branch != nil {
			return "refs/heads/" + *branch + "\n", err
		}
		return "", err
	case len(args) >= 2 && args[0] == "check-ref-format":
		return args[len(args)-1] + "\n", nil
	case len(args) >= 4 && slices.Equal(args[:2], []string{"worktree", "add"}):
		return "", r.add(tree, args[2:])
	case (len(args) == 3 || len(args) == 4) && slices.Equal(args[:2], []string{"worktree", "remove"}):
		return "", r.remove(args[len(args)-1])
	case len(args) == 3 && args[0] == "branch" && (args[1] == "-d" || args[1] == "-D"):
		if _, ok := r.branches[args[2]]; !ok {
			return "", errFixtureGitRef
		}
		delete(r.branches, args[2])
		return "", nil
	default:
		return "", fmt.Errorf("unsupported fixture Git command: %q", args)
	}
}

func (r *fixtureGitRepository) resolve(ref string, tree fixtureGitWorktree) (string, *string, error) {
	if ref == "HEAD" {
		return tree.commit, tree.branch, nil
	}
	name := strings.TrimPrefix(ref, "refs/heads/")
	if commit, ok := r.branches[name]; ok {
		return commit, &name, nil
	}
	if ref == fixtureCommit {
		return ref, nil, nil
	}
	return "", nil, errFixtureGitRef
}

func (r *fixtureGitRepository) writeWorktree(out *strings.Builder, path string) {
	tree := r.worktrees[path]
	fmt.Fprintf(out, "worktree %s\nHEAD %s\n", path, tree.commit)
	if tree.branch == nil {
		out.WriteString("detached\n\n")
		return
	}
	fmt.Fprintf(out, "branch refs/heads/%s\n\n", *tree.branch)
}

func (r *fixtureGitRepository) add(source fixtureGitWorktree, args []string) error {
	var branch *string
	if args[0] == "-b" && len(args) >= 3 {
		branch = &args[1]
		args = args[2:]
	}
	if len(args) < 1 || len(args) > 2 {
		return fmt.Errorf("invalid fixture worktree add: %q", args)
	}
	path, ref := args[0], "HEAD"
	if len(args) == 2 {
		ref = args[1]
	}
	commit, resolvedBranch, err := r.resolve(ref, source)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(path, ".git"), 0o755); err != nil {
		return err
	}
	path, err = config.CanonicalWorkspaceRoot(path)
	if err != nil {
		return err
	}
	if branch != nil {
		r.branches[*branch] = commit
	} else {
		branch = resolvedBranch
	}
	r.worktrees[path] = fixtureGitWorktree{branch: branch, commit: commit}
	return nil
}

func (r *fixtureGitRepository) remove(path string) error {
	if _, ok := r.worktrees[path]; path == r.root || !ok {
		return fmt.Errorf("invalid fixture worktree removal target: %q", path)
	}
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	delete(r.worktrees, path)
	return nil
}
