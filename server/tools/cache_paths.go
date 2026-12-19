package tools

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"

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
	homeCacheConventional := false
	if hasHomeCache {
		homeCacheConventional, err = nativeCachePathsEqual(homeCache.RealPath, homeCachePath)
		if err != nil {
			slog.Warn("native home cache path comparison failed", "path", homeCache.LexicalPath, "error", err)
		}
	}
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
		coversHome, err := filesystemRootContains(xdgRoot, homeRoot.RealPath)
		if err != nil {
			slog.Warn("native XDG cache root boundary check failed", "path", xdgCacheHome, "error", err)
			return roots
		}
		if !coversHome {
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
	realPath, err := nativeCacheFilesystemPath(path)
	if err != nil {
		slog.Warn("native file cache root unavailable", "path", path, "error", err)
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

func nativeFileCacheHomeRoot(homeCache FilesystemRoot, exists bool) []FilesystemRoot {
	if !exists {
		return nil
	}
	return []FilesystemRoot{homeCache}
}

func nativeCacheRootAllowed(root FilesystemRoot, conventionalPath string, homeRoot FilesystemRoot) bool {
	// Redirected cache roots must not contain the server home.
	conventional, err := nativeCachePathsEqual(root.RealPath, conventionalPath)
	if err != nil {
		slog.Warn("native file cache root path comparison failed", "path", root.LexicalPath, "error", err)
		return false
	}
	if conventional {
		return true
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

func nativeCachePathsEqual(left string, right string) (bool, error) {
	leftIdentity, err := config.CanonicalLexicalPathIdentity(left)
	if err != nil {
		return false, err
	}
	rightIdentity, err := config.CanonicalLexicalPathIdentity(right)
	if err != nil {
		return false, err
	}
	return leftIdentity == rightIdentity, nil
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
		expectedPath, err := config.CanonicalLexicalPathIdentity(path)
		if err != nil {
			slog.Warn("Windows native file cache root path unavailable", "path", path, "error", err)
			continue
		}
		resolvedPath, err := config.CanonicalLexicalPathIdentity(root.RealPath)
		if err != nil {
			slog.Warn("Windows native file cache root path unavailable", "path", path, "resolved_path", root.RealPath, "error", err)
			continue
		}
		if resolvedPath != expectedPath {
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
