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

func writeCaseAliasCacheFixture(t *testing.T, expectedRoot string, storedRoot string) string {
	t.Helper()
	if err := os.MkdirAll(storedRoot, 0o755); err != nil {
		t.Fatalf("create differently cased cache root: %v", err)
	}
	expectedInfo, err := os.Stat(expectedRoot)
	if err != nil {
		t.Skipf("filesystem distinguishes cache path casing: %v", err)
	}
	storedInfo, err := os.Stat(storedRoot)
	if err != nil {
		t.Fatalf("stat stored cache root: %v", err)
	}
	if !os.SameFile(expectedInfo, storedInfo) {
		t.Skip("case-variant paths identify distinct directories")
	}
	target := filepath.Join(storedRoot, "fixture.md")
	if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write cache alias fixture: %v", err)
	}
	return target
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

func TestFileAccessPolicyAllowsHomeCacheCaseAlias(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		t.Skip("case-insensitive platform cache path")
	}
	home := nonTemporaryDirectoryForTest(t)
	setUserHomeForFileAccessTest(t, home)
	expectedRoot := filepath.Join(home, ".cache")
	storedRoot := filepath.Join(home, ".Cache")
	target := writeCaseAliasCacheFixture(t, expectedRoot, storedRoot)
	assertFileAccessPolicyAllowsWithoutApproval(t, target)
}

func TestFileAccessPolicyAllowsCacheCreationTargetWithoutApproval(t *testing.T) {
	home := nonTemporaryDirectoryForTest(t)
	setUserHomeForFileAccessTest(t, home)
	target := filepath.Join(home, ".cache", "busy-task-flow", "new-run", "created.md")
	assertFileAccessPolicyAllowsWithoutApproval(t, target)
}

func TestFileAccessPolicyAllowsCacheFileToDirectoryReplacementWithoutApproval(t *testing.T) {
	home := nonTemporaryDirectoryForTest(t)
	setUserHomeForFileAccessTest(t, home)
	blocker := filepath.Join(home, ".cache", "busy-task-flow", "tools")
	if err := os.MkdirAll(filepath.Dir(blocker), 0o755); err != nil {
		t.Fatalf("create cache fixture: %v", err)
	}
	if err := os.WriteFile(blocker, []byte("old file"), 0o644); err != nil {
		t.Fatalf("write file to replace: %v", err)
	}

	harness := newFileAccessPolicyHarnessForTest(
		t,
		FileAccessMutation,
		nonTemporaryDirectoryForTest(t),
		FileAccessApprovalDeny,
	)
	outcome := harness.policy.BeginCall().Prepare(context.Background(), []FileAccessTarget{
		{RequestedPath: blocker, ResolvedPath: blocker},
		{RequestedPath: filepath.Join(blocker, "main.go"), ResolvedPath: filepath.Join(blocker, "main.go")},
	})
	if !outcome.IsAllowed() {
		t.Fatalf("prepare file-to-directory replacement = %+v", outcome)
	}
	if harness.approvalCalls != 0 {
		t.Fatalf("approval calls = %d, want 0", harness.approvalCalls)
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

func TestFileAccessPolicyRequiresSafeXDGCacheHome(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux XDG cache path")
	}
	for _, test := range []struct {
		name  string
		setup func(t *testing.T) (home string, xdg string, target string)
	}{
		{
			name: "relative",
			setup: func(t *testing.T) (string, string, string) {
				home := nonTemporaryDirectoryForTest(t)
				targetRoot := nonTemporaryDirectoryForTest(t)
				workingDirectory, err := os.Getwd()
				if err != nil {
					t.Fatalf("resolve working directory: %v", err)
				}
				relativeRoot, err := filepath.Rel(workingDirectory, targetRoot)
				if err != nil {
					t.Fatalf("make relative cache path: %v", err)
				}
				return home, relativeRoot, filepath.Join(targetRoot, "fixture.md")
			},
		},
		{
			name: "home",
			setup: func(t *testing.T) (string, string, string) {
				home := nonTemporaryDirectoryForTest(t)
				return home, home, filepath.Join(home, "outside-cache", "fixture.md")
			},
		},
		{
			name: "home through symlink",
			setup: func(t *testing.T) (string, string, string) {
				home := nonTemporaryDirectoryForTest(t)
				alias := filepath.Join(nonTemporaryDirectoryForTest(t), "home-alias")
				if err := os.Symlink(home, alias); err != nil {
					t.Skipf("directory symlink unavailable: %v", err)
				}
				return home, alias, filepath.Join(home, "outside-cache", "fixture.md")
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
			name: "ancestor of home through symlink",
			setup: func(t *testing.T) (string, string, string) {
				ancestor := nonTemporaryDirectoryForTest(t)
				home := filepath.Join(ancestor, "home")
				if err := os.MkdirAll(home, 0o755); err != nil {
					t.Fatalf("create home fixture: %v", err)
				}
				alias := filepath.Join(nonTemporaryDirectoryForTest(t), "ancestor-alias")
				if err := os.Symlink(ancestor, alias); err != nil {
					t.Skipf("directory symlink unavailable: %v", err)
				}
				return home, alias, filepath.Join(ancestor, "outside-home", "fixture.md")
			},
		},
		{
			name: "filesystem root",
			setup: func(t *testing.T) (string, string, string) {
				home := nonTemporaryDirectoryForTest(t)
				targetRoot := nonTemporaryDirectoryForTest(t)
				return home, string(filepath.Separator), filepath.Join(targetRoot, "fixture.md")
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

func TestFileAccessPolicyRejectsFileAsXDGCacheHome(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux XDG cache path")
	}
	home := nonTemporaryDirectoryForTest(t)
	xdgFile := filepath.Join(nonTemporaryDirectoryForTest(t), "cache-file")
	if err := os.WriteFile(xdgFile, []byte("ordinary file"), 0o644); err != nil {
		t.Fatalf("write XDG control: %v", err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", xdgFile)
	assertFileAccessPolicyRequestsApproval(t, xdgFile)
}

func TestFileAccessPolicyUnusableXDGCacheHomeLeavesHomeCacheAvailable(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux XDG cache path")
	}
	home := nonTemporaryDirectoryForTest(t)
	loop := filepath.Join(nonTemporaryDirectoryForTest(t), "cache-loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Skipf("symlink loop unavailable: %v", err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", loop)
	target := filepath.Join(home, ".cache", "fixture.md")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatalf("create home cache: %v", err)
	}
	if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write home cache fixture: %v", err)
	}
	assertFileAccessPolicyAllowsWithoutApproval(t, target)
}

func TestFileAccessPolicyUnusableXDGCacheHomePreservesOutsideApproval(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux XDG cache path")
	}
	home := nonTemporaryDirectoryForTest(t)
	loop := filepath.Join(nonTemporaryDirectoryForTest(t), "cache-loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Skipf("symlink loop unavailable: %v", err)
	}
	target := filepath.Join(nonTemporaryDirectoryForTest(t), "ordinary.md")
	if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write ordinary fixture: %v", err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", loop)
	harness := newFileAccessPolicyHarnessForTest(
		t,
		FileAccessMutation,
		nonTemporaryDirectoryForTest(t),
		FileAccessApprovalAllowOnce,
	)
	if outcome := harness.authorize(target, target); !outcome.IsAllowed() {
		t.Fatalf("authorize ordinary target = %+v", outcome)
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

func TestFileAccessPolicyAllowsWindowsLocalAppDataCacheRedirect(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows cache paths")
	}
	for _, relative := range []string{
		filepath.Join("pip", "Cache"),
		"D3DSCache",
	} {
		t.Run(relative, func(t *testing.T) {
			home := nonTemporaryDirectoryForTest(t)
			localAppData := nonTemporaryDirectoryForTest(t)
			cacheDestination := filepath.Join(nonTemporaryDirectoryForTest(t), "redirected-cache")
			cachePath := filepath.Join(localAppData, relative)
			if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
				t.Fatalf("create LocalAppData cache parent: %v", err)
			}
			if err := os.MkdirAll(cacheDestination, 0o755); err != nil {
				t.Fatalf("create redirected cache destination: %v", err)
			}
			if err := os.Symlink(cacheDestination, cachePath); err != nil {
				t.Skipf("Windows directory symlink unavailable: %v", err)
			}
			target := filepath.Join(cacheDestination, "fixture.md")
			if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
				t.Fatalf("write redirected cache fixture: %v", err)
			}
			t.Setenv("USERPROFILE", home)
			t.Setenv("LOCALAPPDATA", localAppData)

			assertFileAccessPolicyAllowsWithoutApproval(t, target)
		})
	}
}

func TestFileAccessPolicyAllowsWindowsCacheCreationThroughParentCaseAlias(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows cache paths")
	}
	home := nonTemporaryDirectoryForTest(t)
	localAppData := nonTemporaryDirectoryForTest(t)
	storedParent := filepath.Join(localAppData, "PIP")
	if err := os.MkdirAll(storedParent, 0o755); err != nil {
		t.Fatalf("create LocalAppData cache parent: %v", err)
	}
	expectedParent := filepath.Join(localAppData, "pip")
	expectedInfo, expectedErr := os.Stat(expectedParent)
	storedInfo, storedErr := os.Stat(storedParent)
	if expectedErr != nil || storedErr != nil || !os.SameFile(expectedInfo, storedInfo) {
		t.Skip("filesystem distinguishes case-variant parent directories")
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", localAppData)

	target := filepath.Join(storedParent, "Cache", "created.md")
	assertFileAccessPolicyAllowsWithoutApproval(t, target)
}

func TestFileAccessPolicyRejectsWindowsCacheRedirectContainingLocalAppData(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows cache paths")
	}
	home := nonTemporaryDirectoryForTest(t)
	redirectRoot := nonTemporaryDirectoryForTest(t)
	localAppData := filepath.Join(redirectRoot, "local-app-data")
	cachePath := filepath.Join(localAppData, "pip", "Cache")
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		t.Fatalf("create LocalAppData cache parent: %v", err)
	}
	if err := os.Symlink(redirectRoot, cachePath); err != nil {
		t.Skipf("Windows directory symlink unavailable: %v", err)
	}
	target := filepath.Join(cachePath, "fixture.md")
	if err := os.WriteFile(filepath.Join(redirectRoot, "fixture.md"), []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write redirected cache fixture: %v", err)
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", localAppData)

	harness := newFileAccessPolicyHarnessForTest(
		t,
		FileAccessMutation,
		nonTemporaryDirectoryForTest(t),
		FileAccessApprovalDeny,
	)
	outcome := harness.authorize(target, filepath.Join(redirectRoot, "fixture.md"))
	if outcome.Kind != FileAccessDeniedByUser {
		t.Fatalf("authorize target resolving above LocalAppData = %+v", outcome)
	}
	if harness.approvalCalls != 1 {
		t.Fatalf("approval calls = %d, want 1", harness.approvalCalls)
	}
}

func TestFileAccessPolicyDoesNotFoldWindowsCacheChildNames(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows cache paths")
	}
	home := nonTemporaryDirectoryForTest(t)
	localAppData := nonTemporaryDirectoryForTest(t)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", localAppData)

	approvedRoot := filepath.Join(localAppData, "pip", "Cache")
	otherRoot := filepath.Join(localAppData, "pip", "cache")
	if err := os.MkdirAll(otherRoot, 0o755); err != nil {
		t.Fatalf("create case-variant LocalAppData directory: %v", err)
	}
	target := filepath.Join(otherRoot, "fixture.md")
	if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write case-variant fixture: %v", err)
	}
	approvedInfo, approvedErr := os.Stat(approvedRoot)
	otherInfo, err := os.Stat(otherRoot)
	if err != nil {
		t.Fatalf("stat case-variant LocalAppData directory: %v", err)
	}
	if approvedErr == nil && os.SameFile(approvedInfo, otherInfo) {
		t.Skip("filesystem treats case-variant paths as the same directory")
	}

	assertFileAccessPolicyRequestsApproval(t, target)
}

func TestFileAccessPolicyAllowsWindowsCacheChildCaseAlias(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows cache paths")
	}
	home := nonTemporaryDirectoryForTest(t)
	localAppData := nonTemporaryDirectoryForTest(t)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", localAppData)

	expectedRoot := filepath.Join(localAppData, "pip", "Cache")
	storedRoot := filepath.Join(localAppData, "pip", "cache")
	target := writeCaseAliasCacheFixture(t, expectedRoot, storedRoot)

	assertFileAccessPolicyAllowsWithoutApproval(t, target)
}

func TestFileAccessPolicyRejectsWindowsCacheParentRedirect(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows cache paths")
	}
	home := nonTemporaryDirectoryForTest(t)
	localAppData := nonTemporaryDirectoryForTest(t)
	physicalParent := filepath.Join(localAppData, "PIP")
	if err := os.MkdirAll(filepath.Join(physicalParent, "Cache"), 0o755); err != nil {
		t.Fatalf("create redirected cache destination: %v", err)
	}
	if err := os.Symlink(physicalParent, filepath.Join(localAppData, "pip")); err != nil {
		t.Skipf("Windows directory symlink unavailable: %v", err)
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", localAppData)
	target := filepath.Join(physicalParent, "Cache", "fixture.md")
	if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write redirected cache fixture: %v", err)
	}

	assertFileAccessPolicyRequestsApproval(t, target)
}

func TestFileAccessPolicyAllowsWindowsHomeCacheCaseAliasWithoutLocalAppData(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows home cache path")
	}
	home := nonTemporaryDirectoryForTest(t)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", "")

	expectedRoot := filepath.Join(home, ".cache")
	storedRoot := filepath.Join(home, ".Cache")
	target := writeCaseAliasCacheFixture(t, expectedRoot, storedRoot)

	assertFileAccessPolicyAllowsWithoutApproval(t, target)
}

func TestFileAccessPolicyMissingLocalAppDataPreservesOrdinaryAccess(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows LocalAppData")
	}
	home := nonTemporaryDirectoryForTest(t)
	workspace := nonTemporaryDirectoryForTest(t)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", "")
	homeCacheFile := filepath.Join(home, ".cache", "fixture.md")
	if err := os.MkdirAll(filepath.Dir(homeCacheFile), 0o755); err != nil {
		t.Fatalf("create home cache: %v", err)
	}
	if err := os.WriteFile(homeCacheFile, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write home cache fixture: %v", err)
	}
	assertFileAccessPolicyAllowsWithoutApproval(t, homeCacheFile)

	target := filepath.Join(workspace, "workspace.md")
	if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write workspace fixture: %v", err)
	}
	policy := newFileAccessPolicyForTest(t, FileAccessPolicyConfig{
		Context: filesystemContextForTest(t, workspace),
		Mode:    FileAccessMutation,
	})
	if outcome := policy.BeginCall().Authorize(context.Background(), target, target); !outcome.IsAllowed() {
		t.Fatalf("authorize workspace target = %+v", outcome)
	}

	outside := filepath.Join(nonTemporaryDirectoryForTest(t), "outside.md")
	harness := newFileAccessPolicyHarnessForTest(
		t,
		FileAccessMutation,
		workspace,
		FileAccessApprovalDeny,
	)
	if outcome := harness.authorize(outside, outside); outcome.Kind != FileAccessDeniedByUser {
		t.Fatalf("authorize outside target = %+v", outcome)
	}
	if harness.approvalCalls != 1 {
		t.Fatalf("approval calls = %d, want 1", harness.approvalCalls)
	}
}

func TestFileAccessPolicyUncreatedLocalAppDataPreservesHomeCache(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows LocalAppData")
	}
	home := nonTemporaryDirectoryForTest(t)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(nonTemporaryDirectoryForTest(t), "not-created"))
	target := filepath.Join(home, ".cache", "fixture.md")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatalf("create home cache: %v", err)
	}
	if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write home cache fixture: %v", err)
	}
	assertFileAccessPolicyAllowsWithoutApproval(t, target)
}

func TestFileAccessPolicyCacheBoundaryUsesResolvedDestination(t *testing.T) {
	home := nonTemporaryDirectoryForTest(t)
	setUserHomeForFileAccessTest(t, home)
	cacheRoot := filepath.Join(home, ".cache")
	cacheTarget := filepath.Join(cacheRoot, "kent", "inside.md")
	outsideRoot := nonTemporaryDirectoryForTest(t)
	outsideTarget := filepath.Join(outsideRoot, "outside.md")
	for _, target := range []string{cacheTarget, outsideTarget} {
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatalf("create target directory: %v", err)
		}
		if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
			t.Fatalf("write target: %v", err)
		}
	}

	alias := filepath.Join(nonTemporaryDirectoryForTest(t), "cache-alias")
	if err := os.Symlink(cacheRoot, alias); err != nil {
		t.Skipf("directory symlink unavailable: %v", err)
	}
	escape := filepath.Join(cacheRoot, "escape")
	if err := os.Symlink(outsideRoot, escape); err != nil {
		t.Skipf("directory symlink unavailable: %v", err)
	}

	harness := newFileAccessPolicyHarnessForTest(
		t,
		FileAccessMutation,
		nonTemporaryDirectoryForTest(t),
		FileAccessApprovalDeny,
	)
	aliasTarget := filepath.Join(alias, "kent", "inside.md")
	if outcome := harness.authorize(aliasTarget, cacheTarget); !outcome.IsAllowed() {
		t.Fatalf("authorize alias into cache = %+v", outcome)
	}
	if harness.approvalCalls != 0 {
		t.Fatalf("approval calls after cache alias = %d, want 0", harness.approvalCalls)
	}

	escapedRequest := filepath.Join(escape, "outside.md")
	if outcome := harness.authorize(escapedRequest, outsideTarget); outcome.Kind != FileAccessDeniedByUser {
		t.Fatalf("authorize target escaping cache = %+v", outcome)
	}
	if harness.approvalCalls != 1 {
		t.Fatalf("approval calls = %d, want 1", harness.approvalCalls)
	}
}

func TestFileAccessPolicyRejectsHomeWideCacheRedirect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("home cache redirection")
	}
	home := nonTemporaryDirectoryForTest(t)
	setUserHomeForFileAccessTest(t, home)
	if err := os.Symlink(home, filepath.Join(home, ".cache")); err != nil {
		t.Skipf("directory symlink unavailable: %v", err)
	}
	target := filepath.Join(home, "ordinary.md")
	if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write ordinary fixture: %v", err)
	}
	assertFileAccessPolicyRequestsApproval(t, target)
}

func TestFileAccessPolicyRejectsAncestorCacheRedirect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("home cache redirection")
	}
	ancestor := nonTemporaryDirectoryForTest(t)
	home := filepath.Join(ancestor, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatalf("create home fixture: %v", err)
	}
	setUserHomeForFileAccessTest(t, home)
	if err := os.Symlink(ancestor, filepath.Join(home, ".cache")); err != nil {
		t.Skipf("directory symlink unavailable: %v", err)
	}
	target := filepath.Join(ancestor, "ordinary.md")
	if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write ordinary fixture: %v", err)
	}
	assertFileAccessPolicyRequestsApproval(t, target)
}

func TestFileAccessPolicyAllowsNarrowCacheRedirect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("home cache redirection")
	}
	home := nonTemporaryDirectoryForTest(t)
	cache := nonTemporaryDirectoryForTest(t)
	setUserHomeForFileAccessTest(t, home)
	if err := os.Symlink(cache, filepath.Join(home, ".cache")); err != nil {
		t.Skipf("directory symlink unavailable: %v", err)
	}
	target := filepath.Join(cache, "fixture.md")
	if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write redirected cache fixture: %v", err)
	}
	assertFileAccessPolicyAllowsWithoutApproval(t, target)
}

func TestFileAccessPolicyDoesNotTrustCacheSibling(t *testing.T) {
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

func TestFileAccessPolicyDoesNotFoldDistinctCacheDirectories(t *testing.T) {
	home := nonTemporaryDirectoryForTest(t)
	setUserHomeForFileAccessTest(t, home)
	cacheRoot := filepath.Join(home, ".cache")
	otherRoot := filepath.Join(home, ".Cache")
	target := filepath.Join(otherRoot, "fixture.md")
	for _, path := range []string{cacheRoot, filepath.Dir(target)} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatalf("create case-variant roots: %v", err)
		}
	}
	cacheInfo, err := os.Stat(cacheRoot)
	if err != nil {
		t.Fatalf("stat cache root: %v", err)
	}
	otherInfo, err := os.Stat(otherRoot)
	if err != nil {
		t.Fatalf("stat case-variant root: %v", err)
	}
	if os.SameFile(cacheInfo, otherInfo) {
		t.Skip("filesystem treats case-variant paths as the same directory")
	}
	if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write case-variant fixture: %v", err)
	}
	assertFileAccessPolicyRequestsApproval(t, target)
}

func TestFileAccessPolicyDoesNotFoldUncreatedCacheDirectory(t *testing.T) {
	home := nonTemporaryDirectoryForTest(t)
	setUserHomeForFileAccessTest(t, home)
	cacheRoot := filepath.Join(home, ".cache")
	otherRoot := filepath.Join(home, ".Cache")
	target := filepath.Join(otherRoot, "fixture.md")
	if err := os.MkdirAll(otherRoot, 0o755); err != nil {
		t.Fatalf("create case-variant directory: %v", err)
	}
	if err := os.WriteFile(target, []byte("fixture"), 0o644); err != nil {
		t.Fatalf("write case-variant fixture: %v", err)
	}
	cacheInfo, cacheErr := os.Stat(cacheRoot)
	otherInfo, err := os.Stat(otherRoot)
	if err != nil {
		t.Fatalf("stat case-variant directory: %v", err)
	}
	if cacheErr == nil && os.SameFile(cacheInfo, otherInfo) {
		t.Skip("filesystem treats case-variant paths as the same directory")
	}

	assertFileAccessPolicyRequestsApproval(t, target)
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
