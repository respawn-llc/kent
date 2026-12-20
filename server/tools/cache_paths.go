package tools

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"core/shared/config"
)

func nativeFileCacheRoots() []FilesystemRoot {
	homePath, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(homePath) {
		return nil
	}
	home, ok := resolveNativeCacheDirectory(homePath)
	if !ok {
		return nil
	}

	homeCache, hasHomeCache := resolveNativeCacheDirectory(filepath.Join(homePath, ".cache"))
	roots := make([]FilesystemRoot, 0, 4)
	switch runtime.GOOS {
	case "darwin":
		homeCachePath := filepath.Join(home.RealPath, ".cache")
		roots = appendNativeCacheRoot(roots, homeCache, hasHomeCache, homeCachePath, home)
		cachesPath := filepath.Join(home.RealPath, "Library", "Caches")
		caches, exists := resolveNativeCacheDirectory(filepath.Join(homePath, "Library", "Caches"))
		return appendNativeCacheRoot(roots, caches, exists, cachesPath, home)
	case "linux":
		homeCachePath := filepath.Join(home.RealPath, ".cache")
		roots = appendNativeCacheRoot(roots, homeCache, hasHomeCache, homeCachePath, home)
		xdgCacheHome, set := os.LookupEnv("XDG_CACHE_HOME")
		if !set || !filepath.IsAbs(xdgCacheHome) {
			return roots
		}
		xdg, exists := resolveNativeCacheDirectory(xdgCacheHome)
		return appendNativeCacheRoot(roots, xdg, exists, xdgCacheHome, home)
	case "windows":
		localAppDataPath, err := os.UserCacheDir()
		homeCachePath := filepath.Join(home.RealPath, ".cache")
		if err != nil {
			return appendNativeCacheRoot(roots, homeCache, hasHomeCache, homeCachePath, home)
		}
		if !filepath.IsAbs(localAppDataPath) {
			return roots
		}
		localAppData, exists := resolveNativeCacheDirectory(localAppDataPath)
		if !exists {
			return roots
		}

		for _, relative := range []string{
			filepath.Join("pip", "Cache"),
			"D3DSCache",
		} {
			path := filepath.Join(localAppData.RealPath, relative)
			root, exists := resolveNativeCacheDirectory(path)
			roots = appendNativeCacheRoot(roots, root, exists, path, home, localAppData)
		}
		if !hasHomeCache || !nativeCacheRootAllowed(homeCache, home, localAppData) ||
			filepath.Clean(homeCache.RealPath) != filepath.Clean(homeCachePath) {
			return roots
		}
		if nativeCacheRootContains(localAppData, homeCache.RealPath) {
			return roots
		}
		return append(roots, homeCache)
	default:
		homeCachePath := filepath.Join(home.RealPath, ".cache")
		return appendNativeCacheRoot(roots, homeCache, hasHomeCache, homeCachePath, home)
	}
}

func resolveNativeCacheDirectory(path string) (FilesystemRoot, bool) {
	realPath, err := config.ResolveExistingAncestorRealPath(path)
	if err != nil {
		return FilesystemRoot{}, false
	}
	info, established := nativeCacheDirectoryEstablished(realPath)
	if !established {
		return FilesystemRoot{}, false
	}
	return FilesystemRoot{LexicalPath: path, RealPath: realPath, Info: info}, true
}

func nativeCacheDirectoryEstablished(path string) (os.FileInfo, bool) {
	root := filepath.Clean(path)
	var rootInfo os.FileInfo
	for current := filepath.Clean(path); ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil || !nativeCacheEntryEstablished(info) || !info.IsDir() {
			return nil, false
		}
		if current == root {
			rootInfo = info
		}
		parent := filepath.Dir(current)
		if parent == current {
			return rootInfo, rootInfo != nil
		}
	}
}

func nativeCacheEntryEstablished(info os.FileInfo) bool {
	return info.Mode()&os.ModeSymlink == 0 &&
		(info.Mode()&os.ModeIrregular == 0 || info.IsDir())
}

func appendNativeCacheRoot(
	roots []FilesystemRoot,
	root FilesystemRoot,
	exists bool,
	expectedPath string,
	protectedRoots ...FilesystemRoot,
) []FilesystemRoot {
	if exists && filepath.Clean(root.RealPath) == filepath.Clean(expectedPath) &&
		nativeCacheRootAllowed(root, protectedRoots...) {
		return append(roots, root)
	}
	return roots
}

func nativeCacheRootAllowed(root FilesystemRoot, protectedRoots ...FilesystemRoot) bool {
	if isFilesystemVolumeRoot(root.RealPath) {
		return false
	}
	for _, protected := range protectedRoots {
		if nativeCacheRootContains(root, protected.RealPath) {
			return false
		}
	}
	return true
}

func nativeCacheRootContains(root FilesystemRoot, candidate string) bool {
	if _, contains := filesystemRootRelative(root.RealPath, candidate); contains {
		return true
	}
	if root.Info == nil {
		return true
	}

	// An uncertain protected-root boundary must withhold the cache exemption.
	for current := filepath.Clean(candidate); ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		if err != nil {
			return true
		}
		if os.SameFile(info, root.Info) {
			return true
		}
		parent := filepath.Dir(current)
		if parent == current {
			return false
		}
	}
}

func nativeCachePathWithinRoots(identity string, cacheRoots []FilesystemRoot) bool {
	if len(cacheRoots) == 0 {
		return false
	}
	for _, root := range cacheRoots {
		_, inside := filesystemRootRelative(root.RealPath, identity)
		if !inside {
			continue
		}
		if nativeCacheTargetEstablished(root.RealPath, identity) {
			return true
		}
	}
	return false
}

func nativeCacheTargetEstablished(root string, identity string) bool {
	root = filepath.Clean(root)
	target := filepath.Clean(identity)
	current := target
	for {
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) && current != root {
			parent := filepath.Dir(current)
			if parent == current {
				return false
			}
			current = parent
			continue
		}
		// Go can report an unresolved Windows junction as an irregular non-directory.
		if err != nil || !nativeCacheEntryEstablished(info) {
			return false
		}
		if current == root {
			return info.IsDir()
		}
		if current != target && !info.IsDir() {
			return false
		}
		parent := filepath.Dir(current)
		if parent == current {
			return false
		}
		current = parent
	}
}
