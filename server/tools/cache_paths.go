package tools

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"core/shared/config"
)

func nativeFileCacheRoots() []FilesystemRoot {
	home, err := os.UserHomeDir()
	if err != nil {
		slog.Warn("native file cache roots unavailable", "error", err)
		return nil
	}
	if !filepath.IsAbs(home) {
		slog.Warn("native file cache roots unavailable", "home", home, "error", "home is not absolute")
		return nil
	}

	homeCache, hasHomeCache := resolveNativeCacheDirectory(filepath.Join(home, ".cache"))
	switch runtime.GOOS {
	case "darwin":
		roots := make([]FilesystemRoot, 0, 2)
		if hasHomeCache {
			roots = appendUniqueNativeCacheRoot(roots, homeCache)
		}
		if root, exists := resolveNativeCacheDirectory(filepath.Join(home, "Library", "Caches")); exists {
			roots = appendUniqueNativeCacheRoot(roots, root)
		}
		return roots
	case "linux":
		roots := make([]FilesystemRoot, 0, 2)
		if hasHomeCache {
			roots = appendUniqueNativeCacheRoot(roots, homeCache)
		}
		xdgCacheHome, set := os.LookupEnv("XDG_CACHE_HOME")
		if !set || !filepath.IsAbs(xdgCacheHome) {
			return roots
		}
		xdgRoot, exists := resolveNativeCacheDirectory(xdgCacheHome)
		if !exists {
			return roots
		}
		homeRoot, exists := resolveNativeCacheDirectory(home)
		if !exists {
			return roots
		}
		coversHome, err := filesystemRootContains(xdgRoot, homeRoot.RealPath)
		if err != nil {
			slog.Warn("native XDG cache root boundary check failed", "path", xdgCacheHome, "error", err)
			return roots
		}
		if !coversHome {
			roots = appendUniqueNativeCacheRoot(roots, xdgRoot)
		}
		return roots
	case "windows":
		localAppData, err := os.UserCacheDir()
		if err != nil {
			slog.Warn("Windows native file cache roots unavailable", "error", err)
			return nil
		}
		if !filepath.IsAbs(localAppData) {
			slog.Warn("Windows native file cache roots unavailable", "path", localAppData, "error", "LocalAppData is not absolute")
			return nil
		}
		localRoot, exists := resolveNativeCacheDirectory(localAppData)
		if !exists {
			return nil
		}
		return windowsNativeFileCacheRoots(homeCache, hasHomeCache, localRoot)
	default:
		if hasHomeCache {
			return []FilesystemRoot{homeCache}
		}
		return nil
	}
}

func resolveNativeCacheDirectory(path string) (FilesystemRoot, bool) {
	realPath, err := config.ResolveExistingAncestorRealPath(path)
	if err != nil {
		slog.Warn("native file cache root unavailable", "path", path, "error", err)
		return FilesystemRoot{}, false
	}
	info, err := os.Stat(realPath)
	if errors.Is(err, os.ErrNotExist) {
		return FilesystemRoot{}, false
	}
	if err != nil {
		slog.Warn("native file cache root unavailable", "path", path, "resolved_path", realPath, "error", err)
		return FilesystemRoot{}, false
	}
	if !info.IsDir() {
		slog.Warn("native file cache root unavailable", "path", path, "resolved_path", realPath, "error", "cache root is not a directory")
		return FilesystemRoot{}, false
	}
	return FilesystemRoot{LexicalPath: path, RealPath: realPath, Info: info}, true
}

func appendUniqueNativeCacheRoot(roots []FilesystemRoot, candidate FilesystemRoot) []FilesystemRoot {
	for _, root := range roots {
		if os.SameFile(root.Info, candidate.Info) {
			return roots
		}
	}
	return append(roots, candidate)
}

func windowsNativeFileCacheRoots(homeCache FilesystemRoot, hasHomeCache bool, localAppData FilesystemRoot) []FilesystemRoot {
	localRoots := make([]FilesystemRoot, 0, 2)
	for _, path := range []string{
		filepath.Join(localAppData.RealPath, "pip", "Cache"),
		filepath.Join(localAppData.RealPath, "D3DSCache"),
	} {
		root, exists := resolveNativeCacheDirectory(path)
		if !exists {
			continue
		}
		hasReparsePoint, err := pathHasReparsePointBelow(localAppData.RealPath, path)
		if err != nil {
			slog.Warn("Windows native file cache root unavailable", "path", path, "error", err)
			continue
		}
		if hasReparsePoint {
			slog.Warn("Windows native file cache root traverses a junction or symbolic link", "path", path, "resolved_path", root.RealPath)
			continue
		}
		withinLocalAppData, err := filesystemRootContains(localAppData, root.RealPath)
		if err != nil {
			slog.Warn("Windows native file cache root boundary check failed", "path", path, "error", err)
			continue
		}
		if withinLocalAppData {
			localRoots = appendUniqueNativeCacheRoot(localRoots, root)
		}
	}

	roots := append([]FilesystemRoot(nil), localRoots...)
	if !hasHomeCache {
		return roots
	}
	withinLocalAppData, err := filesystemRootContains(localAppData, homeCache.RealPath)
	if err != nil {
		slog.Warn("Windows home cache boundary check failed", "path", homeCache.LexicalPath, "error", err)
		return roots
	}
	containsLocalAppData, err := filesystemRootContains(homeCache, localAppData.RealPath)
	if err != nil {
		slog.Warn("Windows home cache boundary check failed", "path", homeCache.LexicalPath, "error", err)
		return roots
	}
	if containsLocalAppData {
		return roots
	}
	if withinLocalAppData {
		withinApprovedCache := false
		for _, root := range localRoots {
			within, err := filesystemRootContains(root, homeCache.RealPath)
			if err != nil {
				slog.Warn("Windows home cache boundary check failed", "path", homeCache.LexicalPath, "error", err)
				return roots
			}
			if within {
				withinApprovedCache = true
				break
			}
		}
		if !withinApprovedCache {
			return roots
		}
	}
	return appendUniqueNativeCacheRoot(roots, homeCache)
}

func pathHasReparsePointBelow(root, path string) (bool, error) {
	relative, err := filepath.Rel(root, path)
	if err != nil {
		return false, fmt.Errorf("relate cache path to LocalAppData: %w", err)
	}
	if relative == "." {
		return false, nil
	}
	current := root
	for _, component := range strings.Split(relative, string(filepath.Separator)) {
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if err != nil {
			return false, fmt.Errorf("inspect cache path component %q: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return true, nil
		}
	}
	return false, nil
}
