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
		if !hasHomeCache || nativeCacheRootContains(localAppData, homeCache.RealPath) {
			return roots
		}
		return appendNativeCacheRoot(roots, homeCache, hasHomeCache, homeCachePath, home, localAppData)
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
	info, established := nativeCachePathEstablished(realPath, "", false)
	if !established || info == nil || !info.IsDir() {
		return FilesystemRoot{}, false
	}
	return FilesystemRoot{LexicalPath: path, RealPath: realPath, Info: info}, true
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
	contains, err := filesystemRootContains(root, candidate)
	return err != nil || contains
}

func nativeCachePathWithinRoots(identity string, cacheRoots []FilesystemRoot) bool {
	if len(cacheRoots) == 0 {
		return false
	}
	for _, root := range cacheRoots {
		if !filesystemRootLexicallyContains(root.RealPath, identity) {
			continue
		}
		if nativeCacheTargetEstablished(root.RealPath, identity) {
			return true
		}
	}
	return false
}

func nativeCacheTargetEstablished(root string, identity string) bool {
	_, established := nativeCachePathEstablished(identity, root, true)
	return established
}

func nativeCachePathEstablished(path string, boundary string, allowMissingTail bool) (os.FileInfo, bool) {
	path = filepath.Clean(path)
	if boundary != "" {
		boundary = filepath.Clean(boundary)
	}
	var pathInfo os.FileInfo
	current := path
	for {
		if boundary != "" && current == boundary {
			return pathInfo, true
		}
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) && allowMissingTail {
			parent := filepath.Dir(current)
			if parent == current {
				return nil, false
			}
			current = parent
			continue
		}
		if err != nil || !nativeCacheEntryEstablished(info) {
			return nil, false
		}
		if current == path {
			pathInfo = info
		}
		if current != path && !info.IsDir() {
			return nil, false
		}
		if boundary != "" && isFilesystemVolumeRoot(current) {
			return nil, false
		}
		parent := filepath.Dir(current)
		if parent == current {
			return pathInfo, boundary == "" && pathInfo != nil
		}
		current = parent
	}
}
