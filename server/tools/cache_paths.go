package tools

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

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

	homeRoot, exists := resolveNativeCacheDirectory(home)
	if !exists || homeRoot.Info == nil {
		slog.Warn("native file cache roots unavailable", "home", home, "error", "home directory is unavailable")
		return nil
	}
	homeCachePath := filepath.Join(homeRoot.RealPath, ".cache")
	homeCache, hasHomeCache := resolveNativeCacheDirectory(filepath.Join(home, ".cache"))
	homeCacheAllowed := hasHomeCache && nativeCacheRootAllowed(homeCache, homeCachePath, homeRoot)
	homeCacheConventional := hasHomeCache && nativeCachePathsEqual(homeCache.RealPath, homeCachePath)
	switch runtime.GOOS {
	case "darwin":
		roots := make([]FilesystemRoot, 0, 2)
		if homeCacheAllowed {
			roots = append(roots, homeCache)
		}
		cachesPath := filepath.Join(homeRoot.RealPath, "Library", "Caches")
		if root, exists := resolveNativeCacheDirectory(filepath.Join(home, "Library", "Caches")); exists &&
			nativeCacheRootAllowed(root, cachesPath, homeRoot) {
			roots = append(roots, root)
		}
		return roots
	case "linux":
		roots := make([]FilesystemRoot, 0, 2)
		if homeCacheAllowed {
			roots = append(roots, homeCache)
		}
		xdgCacheHome, set := os.LookupEnv("XDG_CACHE_HOME")
		if !set || !filepath.IsAbs(xdgCacheHome) {
			return roots
		}
		xdgRoot, exists := resolveNativeCacheDirectory(xdgCacheHome)
		if !exists {
			return roots
		}
		if nativeCacheRootAllowed(xdgRoot, xdgCacheHome, homeRoot) {
			roots = append(roots, xdgRoot)
		}
		return roots
	case "windows":
		localAppData, err := os.UserCacheDir()
		if err != nil {
			slog.Warn("Windows LocalAppData cache roots unavailable", "error", err)
			return nativeFileCacheHomeRoot(homeCache, homeCacheConventional)
		}
		if !filepath.IsAbs(localAppData) {
			slog.Warn("Windows LocalAppData cache roots unavailable", "path", localAppData, "error", "LocalAppData is not absolute")
			return nativeFileCacheHomeRoot(homeCache, homeCacheConventional)
		}
		localRoot, exists := resolveNativeCacheDirectory(localAppData)
		if !exists {
			return nativeFileCacheHomeRoot(homeCache, homeCacheConventional)
		}
		if localRoot.Info == nil {
			slog.Warn("Windows LocalAppData cache roots unavailable", "path", localAppData, "error", "LocalAppData is not an existing directory")
			return nativeFileCacheHomeRoot(homeCache, homeCacheConventional)
		}
		return windowsNativeFileCacheRoots(homeCache, homeCacheAllowed, localRoot)
	default:
		if homeCacheAllowed {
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
	resolved, err := nativeCachePathIsResolved(realPath)
	if err != nil {
		slog.Warn("native file cache root path inspection failed", "path", path, "resolved_path", realPath, "error", err)
		return FilesystemRoot{}, false
	}
	if !resolved {
		slog.Warn("native file cache root contains a filesystem component Go did not resolve", "path", path, "resolved_path", realPath)
		return FilesystemRoot{}, false
	}
	info, err := os.Stat(realPath)
	if errors.Is(err, os.ErrNotExist) {
		return FilesystemRoot{LexicalPath: path, RealPath: realPath}, true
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

func nativeCachePathIsResolved(path string) (bool, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return false, fmt.Errorf("resolve absolute native cache path %q: %w", path, err)
	}
	current := filepath.Clean(absolute)
	target := true
	for {
		info, err := os.Lstat(current)
		if err == nil {
			// Go reports unresolved Windows mount points as ModeIrregular.
			if info.Mode()&(os.ModeIrregular|os.ModeSymlink) != 0 {
				return false, nil
			}
			if !target && !info.IsDir() {
				return false, nil
			}
		} else if errors.Is(err, syscall.ENOTDIR) {
			return false, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("inspect native cache path component %q: %w", current, err)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return true, nil
		}
		current = parent
		target = false
	}
}

func nativeFileCacheHomeRoot(homeCache FilesystemRoot, exists bool) []FilesystemRoot {
	if !exists {
		return nil
	}
	return []FilesystemRoot{homeCache}
}

func nativeCacheRootAllowed(root FilesystemRoot, conventionalPath string, homeRoot FilesystemRoot) bool {
	if isFilesystemVolumeRoot(root.RealPath) {
		slog.Warn("native file cache root resolves to a volume root", "path", root.LexicalPath, "resolved_path", root.RealPath)
		return false
	}
	conventional := nativeCachePathsEqual(root.RealPath, conventionalPath)
	if root.Info == nil && !conventional {
		slog.Warn("native file cache root redirect is not an existing directory", "path", root.LexicalPath, "resolved_path", root.RealPath)
		return false
	}
	coversHome, err := filesystemRootContains(root, homeRoot.RealPath)
	if err != nil {
		slog.Warn("native file cache root boundary check failed", "path", root.LexicalPath, "error", err)
		return false
	}
	if coversHome {
		slog.Warn("native file cache root resolves to the server home or one of its ancestors", "path", root.LexicalPath, "resolved_path", root.RealPath)
		return false
	}
	return true
}

func nativeCachePathsEqual(left string, right string) bool {
	left = filepath.Clean(left)
	right = filepath.Clean(right)
	if left == right {
		return true
	}
	caseInsensitivePlatform := runtime.GOOS == "windows" || runtime.GOOS == "darwin"
	if !caseInsensitivePlatform || !strings.EqualFold(left, right) {
		return false
	}
	rightInfo, rightErr := os.Lstat(right)
	if rightErr != nil || rightInfo.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return false
	}
	leftInfo, leftErr := os.Stat(left)
	return leftErr == nil && rightErr == nil && os.SameFile(leftInfo, rightInfo)
}

func windowsNativeFileCacheRoots(homeCache FilesystemRoot, hasHomeCache bool, localAppData FilesystemRoot) []FilesystemRoot {
	localRoots := make([]FilesystemRoot, 0, 2)
	for _, relative := range []string{
		filepath.Join("pip", "Cache"),
		"D3DSCache",
	} {
		path := filepath.Join(localAppData.RealPath, relative)
		root, exists := resolveNativeCacheDirectory(path)
		if !exists {
			continue
		}
		if !nativeCachePathsEqual(root.RealPath, path) {
			slog.Warn("Windows native file cache root resolves outside its designated directory", "path", path, "resolved_path", root.RealPath)
			continue
		}
		localRoots = append(localRoots, root)
	}

	roots := localRoots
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
		return roots
	}
	return append(roots, homeCache)
}
