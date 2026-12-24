package tools

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

type fileAccessPolicyHarness struct {
	policy        *FileAccessPolicy
	approvalCalls int
}

func newFileAccessPolicyHarnessForTest(
	t *testing.T,
	mode FileAccessMode,
	workspace string,
	approvalKind FileAccessApprovalKind,
) *fileAccessPolicyHarness {
	t.Helper()
	harness := &fileAccessPolicyHarness{}
	harness.policy = newFileAccessPolicyForTest(t, FileAccessPolicyConfig{
		Context:               filesystemContextForTest(t, workspace),
		Mode:                  mode,
		AllowOutsideWorkspace: false,
		Approver: testFileAccessApprover(func(context.Context, FileAccessApprovalRequest) (FileAccessApproval, error) {
			harness.approvalCalls++
			return FileAccessApproval{Kind: approvalKind}, nil
		}),
	})
	return harness
}

func (h *fileAccessPolicyHarness) authorize(requested, resolved string) FileAccessOutcome {
	return h.policy.BeginCall().Authorize(context.Background(), requested, resolved)
}

func assertFileAccessPolicyAllowsWithoutApproval(t *testing.T, target string) {
	assertFileAccessPolicyAllowsWithoutApprovalInMode(t, FileAccessMutation, target)
}

func assertFileAccessPolicyAllowsWithoutApprovalInMode(t *testing.T, mode FileAccessMode, target string) {
	t.Helper()
	harness := newFileAccessPolicyHarnessForTest(
		t,
		mode,
		nonTemporaryDirectoryForTest(t),
		FileAccessApprovalDeny,
	)
	if outcome := harness.authorize(target, target); !outcome.IsAllowed() {
		t.Fatalf("authorize cache target = %+v", outcome)
	}
	if harness.approvalCalls != 0 {
		t.Fatalf("approval calls = %d, want 0", harness.approvalCalls)
	}
}

func assertFileAccessPolicyRequestsApproval(t *testing.T, target string) {
	t.Helper()
	harness := newFileAccessPolicyHarnessForTest(
		t,
		FileAccessMutation,
		nonTemporaryDirectoryForTest(t),
		FileAccessApprovalDeny,
	)
	if outcome := harness.authorize(target, target); outcome.Kind != FileAccessDeniedByUser {
		t.Fatalf("authorize ordinary path = %+v", outcome)
	}
	if harness.approvalCalls != 1 {
		t.Fatalf("approval calls = %d, want 1", harness.approvalCalls)
	}
}

func TestFileAccessPolicyAllowsNestedHomeCacheWithoutApproval(t *testing.T) {
	home := nonTemporaryDirectoryForTest(t)
	setUserHomeForFileAccessTest(t, home)
	cacheFile := filepath.Join(home, ".cache", "busy-task-flow", "run", "live-verification.md")
	if err := os.MkdirAll(filepath.Dir(cacheFile), 0o755); err != nil {
		t.Fatalf("create cache fixture: %v", err)
	}
	if err := os.WriteFile(cacheFile, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write cache fixture: %v", err)
	}

	for _, test := range []struct {
		name string
		mode FileAccessMode
	}{
		{name: "mutation", mode: FileAccessMutation},
		{name: "read", mode: FileAccessRead},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertFileAccessPolicyAllowsWithoutApprovalInMode(t, test.mode, cacheFile)
		})
	}
}

func TestFileAccessPolicyAllowsCacheCreationTargetUnderExistingCache(t *testing.T) {
	home := nonTemporaryDirectoryForTest(t)
	setUserHomeForFileAccessTest(t, home)
	if err := os.MkdirAll(filepath.Join(home, ".cache"), 0o755); err != nil {
		t.Fatalf("create existing cache root: %v", err)
	}
	target := filepath.Join(home, ".cache", "busy-task-flow", "new-run", "created.md")
	assertFileAccessPolicyAllowsWithoutApproval(t, target)
}

func TestPreparedCacheTargetRetainsAuthorizationAfterCacheDisappears(t *testing.T) {
	home := nonTemporaryDirectoryForTest(t)
	setUserHomeForFileAccessTest(t, home)
	cacheRoot := filepath.Join(home, ".cache")
	if err := os.Mkdir(cacheRoot, 0o755); err != nil {
		t.Fatalf("create cache root: %v", err)
	}
	target := filepath.Join(cacheRoot, "new-run", "created.md")
	approvalCalls := 0
	policy := newFileAccessPolicyForTest(t, FileAccessPolicyConfig{
		Context: filesystemContextForTest(t, nonTemporaryDirectoryForTest(t)),
		Mode:    FileAccessMutation,
		Approver: testFileAccessApprover(func(_ context.Context, request FileAccessApprovalRequest) (FileAccessApproval, error) {
			approvalCalls++
			if len(request.Targets) != 1 || request.Targets[0].ResolvedPath != target {
				t.Fatalf("approval targets = %+v", request.Targets)
			}
			return FileAccessApproval{Kind: FileAccessApprovalAllowOnce}, nil
		}),
	})

	call := policy.BeginCall()
	if outcome := call.Prepare(context.Background(), []FileAccessTarget{{
		RequestedPath: target,
		ResolvedPath:  target,
	}}); !outcome.IsAllowed() {
		t.Fatalf("prepare cache target = %+v", outcome)
	}
	if approvalCalls != 0 {
		t.Fatalf("preparation approval calls = %d, want 0", approvalCalls)
	}
	if err := os.Remove(cacheRoot); err != nil {
		t.Fatalf("remove cache root fixture: %v", err)
	}

	if outcome := call.Authorize(context.Background(), target, target); !outcome.IsAllowed() {
		t.Fatalf("authorize target after cache removal = %+v", outcome)
	}
	if approvalCalls != 0 {
		t.Fatalf("prepared call approval calls = %d, want 0", approvalCalls)
	}
	if outcome := policy.BeginCall().Authorize(context.Background(), target, target); !outcome.IsAllowed() {
		t.Fatalf("authorize target in fresh call = %+v", outcome)
	}
	if approvalCalls != 1 {
		t.Fatalf("fresh call approval calls = %d, want 1", approvalCalls)
	}
}

func TestPreparedCacheGrantRemainsUsableAfterApprovalForOtherTarget(t *testing.T) {
	home := nonTemporaryDirectoryForTest(t)
	setUserHomeForFileAccessTest(t, home)
	cacheRoot := filepath.Join(home, ".cache")
	if err := os.Mkdir(cacheRoot, 0o755); err != nil {
		t.Fatalf("create cache root: %v", err)
	}
	cacheTarget := filepath.Join(cacheRoot, "new-run", "created.md")
	outsideTarget := filepath.Join(nonTemporaryDirectoryForTest(t), "outside.md")
	approvalCalls := 0
	policy := newFileAccessPolicyForTest(t, FileAccessPolicyConfig{
		Context: filesystemContextForTest(t, nonTemporaryDirectoryForTest(t)),
		Mode:    FileAccessMutation,
		Approver: testFileAccessApprover(func(_ context.Context, request FileAccessApprovalRequest) (FileAccessApproval, error) {
			approvalCalls++
			if len(request.Targets) != 1 || request.Targets[0].ResolvedPath != outsideTarget {
				t.Fatalf("approval targets = %+v", request.Targets)
			}
			return FileAccessApproval{Kind: FileAccessApprovalAllowOnce}, nil
		}),
	})
	call := policy.BeginCall()
	if outcome := call.Prepare(context.Background(), []FileAccessTarget{
		{RequestedPath: cacheTarget, ResolvedPath: cacheTarget},
		{RequestedPath: outsideTarget, ResolvedPath: outsideTarget},
	}); !outcome.IsAllowed() {
		t.Fatalf("prepare targets = %+v", outcome)
	}
	if approvalCalls != 1 {
		t.Fatalf("preparation approval calls = %d, want 1", approvalCalls)
	}
	if err := os.Remove(cacheRoot); err != nil {
		t.Fatalf("remove cache root fixture: %v", err)
	}
	if outcome := call.Authorize(context.Background(), cacheTarget, cacheTarget); !outcome.IsAllowed() {
		t.Fatalf("authorize prepared cache target after Approval = %+v", outcome)
	}
	if approvalCalls != 1 {
		t.Fatalf("approval calls after cache removal = %d, want 1", approvalCalls)
	}
}

func TestFileAccessPolicyAllowsMacOSUserCacheWithoutApproval(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS cache path")
	}
	home := nonTemporaryDirectoryForTest(t)
	t.Setenv("HOME", home)
	cacheFile := filepath.Join(home, "Library", "Caches", "kent", "fixture.md")
	if err := os.MkdirAll(filepath.Dir(cacheFile), 0o755); err != nil {
		t.Fatalf("create cache fixture: %v", err)
	}
	if err := os.WriteFile(cacheFile, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write cache fixture: %v", err)
	}
	assertFileAccessPolicyAllowsWithoutApproval(t, cacheFile)
}

func TestFileAccessPolicyAllowsXDGCacheHomeWithoutApproval(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux XDG cache path")
	}
	home := nonTemporaryDirectoryForTest(t)
	cacheRoot := nonTemporaryDirectoryForTest(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", cacheRoot)
	cacheFile := filepath.Join(cacheRoot, "kent", "fixture.md")
	if err := os.MkdirAll(filepath.Dir(cacheFile), 0o755); err != nil {
		t.Fatalf("create cache fixture: %v", err)
	}
	if err := os.WriteFile(cacheFile, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write cache fixture: %v", err)
	}
	assertFileAccessPolicyAllowsWithoutApproval(t, cacheFile)
}

func TestFileAccessPolicyRequiresApprovalOutsideCacheRoots(t *testing.T) {
	home := nonTemporaryDirectoryForTest(t)
	setUserHomeForFileAccessTest(t, home)
	target := filepath.Join(home, ".cache-neighbor", "fixture.md")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatalf("create sibling fixture: %v", err)
	}
	if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write sibling fixture: %v", err)
	}
	assertFileAccessPolicyRequestsApproval(t, target)
}

func TestFileAccessPolicyRejectsBroadXDGCacheRoots(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux XDG cache path")
	}
	for _, test := range []struct {
		name  string
		setup func(t *testing.T) (string, string, string)
	}{
		{
			name: "home",
			setup: func(t *testing.T) (string, string, string) {
				home := nonTemporaryDirectoryForTest(t)
				return home, home, filepath.Join(home, "outside-cache", "fixture.md")
			},
		},
		{
			name: "ancestor of home",
			setup: func(t *testing.T) (string, string, string) {
				ancestor := nonTemporaryDirectoryForTest(t)
				home := filepath.Join(ancestor, "home")
				if err := os.MkdirAll(home, 0o755); err != nil {
					t.Fatalf("create home fixture: %v", err)
				}
				return home, ancestor, filepath.Join(ancestor, "outside-home", "fixture.md")
			},
		},
		{
			name: "volume root",
			setup: func(t *testing.T) (string, string, string) {
				return nonTemporaryDirectoryForTest(t), string(filepath.Separator), filepath.Join(nonTemporaryDirectoryForTest(t), "fixture.md")
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			home, xdg, target := test.setup(t)
			t.Setenv("HOME", home)
			t.Setenv("XDG_CACHE_HOME", xdg)
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatalf("create control fixture: %v", err)
			}
			if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
				t.Fatalf("write control fixture: %v", err)
			}
			assertFileAccessPolicyRequestsApproval(t, target)
		})
	}
}

func TestFileAccessPolicyRejectsHomeWideAndAncestorCacheRoots(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(t *testing.T) (string, string)
	}{
		{
			name: "home",
			setup: func(t *testing.T) (string, string) {
				home := nonTemporaryDirectoryForTest(t)
				return home, filepath.Join(home, "ordinary.md")
			},
		},
		{
			name: "ancestor of home",
			setup: func(t *testing.T) (string, string) {
				ancestor := nonTemporaryDirectoryForTest(t)
				home := filepath.Join(ancestor, "home")
				if err := os.MkdirAll(home, 0o755); err != nil {
					t.Fatalf("create home fixture: %v", err)
				}
				return home, filepath.Join(ancestor, "ordinary.md")
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			home, target := test.setup(t)
			setUserHomeForFileAccessTest(t, home)
			if err := os.Symlink(filepath.Dir(target), filepath.Join(home, ".cache")); err != nil {
				t.Skipf("directory symlink unavailable: %v", err)
			}
			if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
				t.Fatalf("write control fixture: %v", err)
			}
			assertFileAccessPolicyRequestsApproval(t, target)
		})
	}
}

func TestFileAccessPolicyResolvedCacheEscapeRequiresApproval(t *testing.T) {
	home := nonTemporaryDirectoryForTest(t)
	setUserHomeForFileAccessTest(t, home)
	cacheRoot := filepath.Join(home, ".cache")
	outsideRoot := nonTemporaryDirectoryForTest(t)
	escape := filepath.Join(cacheRoot, "escape")
	outsideTarget := filepath.Join(outsideRoot, "outside.md")
	if err := os.MkdirAll(cacheRoot, 0o755); err != nil {
		t.Fatalf("create cache root: %v", err)
	}
	if err := os.Symlink(outsideRoot, escape); err != nil {
		t.Skipf("directory symlink unavailable: %v", err)
	}
	if err := os.WriteFile(outsideTarget, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write outside fixture: %v", err)
	}

	harness := newFileAccessPolicyHarnessForTest(
		t,
		FileAccessMutation,
		nonTemporaryDirectoryForTest(t),
		FileAccessApprovalDeny,
	)
	requested := filepath.Join(escape, "outside.md")
	if outcome := harness.authorize(requested, outsideTarget); outcome.Kind != FileAccessDeniedByUser {
		t.Fatalf("authorize resolved cache escape = %+v", outcome)
	}
	if harness.approvalCalls != 1 {
		t.Fatalf("approval calls = %d, want 1", harness.approvalCalls)
	}
}

func TestFileAccessPolicyAllowsOnlySelectedWindowsCacheRoots(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows cache paths")
	}
	home := nonTemporaryDirectoryForTest(t)
	localAppData := nonTemporaryDirectoryForTest(t)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", localAppData)

	for _, relative := range []string{
		filepath.Join("pip", "Cache"),
		"D3DSCache",
	} {
		t.Run(relative, func(t *testing.T) {
			cacheFile := filepath.Join(localAppData, relative, "fixture.bin")
			if err := os.MkdirAll(filepath.Dir(cacheFile), 0o755); err != nil {
				t.Fatalf("create cache fixture: %v", err)
			}
			if err := os.WriteFile(cacheFile, []byte("fixture"), 0o644); err != nil {
				t.Fatalf("write cache fixture: %v", err)
			}
			assertFileAccessPolicyAllowsWithoutApproval(t, cacheFile)
		})
	}

	ordinaryFile := filepath.Join(localAppData, "ordinary", "fixture.txt")
	if err := os.MkdirAll(filepath.Dir(ordinaryFile), 0o755); err != nil {
		t.Fatalf("create LocalAppData control: %v", err)
	}
	if err := os.WriteFile(ordinaryFile, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write LocalAppData control: %v", err)
	}
	assertFileAccessPolicyRequestsApproval(t, ordinaryFile)
}

func TestFileAccessPolicyAllowsHomeCacheWhenLocalAppDataIsUnavailable(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows cache paths")
	}
	missingLocalAppData := filepath.Join(nonTemporaryDirectoryForTest(t), "missing")
	for _, test := range []struct {
		name         string
		localAppData string
	}{
		{name: "missing directory", localAppData: missingLocalAppData},
		{name: "relative path", localAppData: "relative-local-app-data"},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := nonTemporaryDirectoryForTest(t)
			t.Setenv("USERPROFILE", home)
			t.Setenv("LOCALAPPDATA", test.localAppData)

			cacheFile := filepath.Join(home, ".cache", "fixture.md")
			if err := os.MkdirAll(filepath.Dir(cacheFile), 0o755); err != nil {
				t.Fatalf("create home cache fixture: %v", err)
			}
			if err := os.WriteFile(cacheFile, []byte("fixture"), 0o644); err != nil {
				t.Fatalf("write home cache fixture: %v", err)
			}
			assertFileAccessPolicyAllowsWithoutApproval(t, cacheFile)

			ordinaryFile := filepath.Join(home, "ordinary", "fixture.md")
			if err := os.MkdirAll(filepath.Dir(ordinaryFile), 0o755); err != nil {
				t.Fatalf("create ordinary home fixture: %v", err)
			}
			if err := os.WriteFile(ordinaryFile, []byte("fixture"), 0o644); err != nil {
				t.Fatalf("write ordinary home fixture: %v", err)
			}
			assertFileAccessPolicyRequestsApproval(t, ordinaryFile)
		})
	}
}

func TestFileAccessPolicyResolvedCacheEscapeIntoOtherLocalAppDataTreeRequiresApproval(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows cache paths")
	}
	home := nonTemporaryDirectoryForTest(t)
	localAppData := nonTemporaryDirectoryForTest(t)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", localAppData)

	cacheRoot := filepath.Join(localAppData, "pip", "Cache")
	ordinaryRoot := filepath.Join(localAppData, "ordinary")
	if err := os.MkdirAll(cacheRoot, 0o755); err != nil {
		t.Fatalf("create cache root: %v", err)
	}
	if err := os.MkdirAll(ordinaryRoot, 0o755); err != nil {
		t.Fatalf("create unrelated LocalAppData tree: %v", err)
	}
	if err := os.Symlink(ordinaryRoot, filepath.Join(cacheRoot, "escape")); err != nil {
		t.Skipf("directory symlink unavailable: %v", err)
	}
	ordinaryTarget := filepath.Join(ordinaryRoot, "fixture.md")
	if err := os.WriteFile(ordinaryTarget, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write unrelated LocalAppData fixture: %v", err)
	}

	harness := newFileAccessPolicyHarnessForTest(
		t,
		FileAccessMutation,
		nonTemporaryDirectoryForTest(t),
		FileAccessApprovalDeny,
	)
	requested := filepath.Join(cacheRoot, "escape", "fixture.md")
	if outcome := harness.authorize(requested, ordinaryTarget); outcome.Kind != FileAccessDeniedByUser {
		t.Fatalf("authorize resolved unrelated LocalAppData target = %+v", outcome)
	}
	if harness.approvalCalls != 1 {
		t.Fatalf("approval calls = %d, want 1", harness.approvalCalls)
	}
}

func TestFileAccessCallDoesNotShareAuthorizationAcrossCaseDistinctPaths(t *testing.T) {
	home := nonTemporaryDirectoryForTest(t)
	setUserHomeForFileAccessTest(t, home)
	cacheRoot := filepath.Join(home, ".cache")
	otherRoot := filepath.Join(home, ".Cache")
	cacheTarget := filepath.Join(cacheRoot, "fixture.md")
	otherTarget := filepath.Join(otherRoot, "fixture.md")
	for _, root := range []string{cacheRoot, otherRoot} {
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatalf("create case-variant root: %v", err)
		}
	}
	for _, target := range []string{cacheTarget, otherTarget} {
		if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
			t.Fatalf("write case-variant fixture: %v", err)
		}
	}
	cacheInfo, err := os.Stat(cacheTarget)
	if err != nil {
		t.Fatalf("stat cache fixture: %v", err)
	}
	otherInfo, err := os.Stat(otherTarget)
	if err != nil {
		t.Fatalf("stat case-variant fixture: %v", err)
	}
	if os.SameFile(cacheInfo, otherInfo) {
		t.Skip("filesystem treats case-variant paths as the same file")
	}

	harness := newFileAccessPolicyHarnessForTest(
		t,
		FileAccessMutation,
		nonTemporaryDirectoryForTest(t),
		FileAccessApprovalDeny,
	)
	if outcome := harness.authorize(otherTarget, otherTarget); outcome.Kind != FileAccessDeniedByUser {
		t.Fatalf("authorize distinct case-variant target = %+v", outcome)
	}
	if harness.approvalCalls != 1 {
		t.Fatalf("approval calls for distinct target = %d, want 1", harness.approvalCalls)
	}

	policy := newFileAccessPolicyForTest(t, FileAccessPolicyConfig{
		Context: filesystemContextForTest(t, nonTemporaryDirectoryForTest(t)),
		Mode:    FileAccessMutation,
	})
	call := policy.BeginCall()
	if outcome := call.Prepare(context.Background(), []FileAccessTarget{{
		RequestedPath: cacheTarget,
		ResolvedPath:  cacheTarget,
	}}); !outcome.IsAllowed() {
		t.Fatalf("prepare cache target = %+v", outcome)
	}
	if outcome := call.Authorize(context.Background(), cacheTarget, otherTarget); outcome.IsAllowed() {
		t.Fatalf("case-distinct target inherited cache authorization: %+v", outcome)
	}
}
