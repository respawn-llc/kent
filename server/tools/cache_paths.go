package tools

import (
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
		roots = appendNativeCacheRoot(roots, homeCache, hasHomeCache, home)
		caches, exists := resolveNativeCacheDirectory(filepath.Join(homePath, "Library", "Caches"))
		return appendNativeCacheRoot(roots, caches, exists, home)
	case "linux":
		roots = appendNativeCacheRoot(roots, homeCache, hasHomeCache, home)
		xdgCacheHome, set := os.LookupEnv("XDG_CACHE_HOME")
		if !set || !filepath.IsAbs(xdgCacheHome) {
			return roots
		}
		xdg, exists := resolveNativeCacheDirectory(xdgCacheHome)
		return appendNativeCacheRoot(roots, xdg, exists, home)
	case "windows":
		localAppDataPath, err := os.UserCacheDir()
		if err != nil || !filepath.IsAbs(localAppDataPath) {
			return appendNativeCacheRoot(roots, homeCache, hasHomeCache, home)
		}
		localAppData, exists := resolveNativeCacheDirectory(localAppDataPath)
		if !exists {
			return appendNativeCacheRoot(roots, homeCache, hasHomeCache, home)
		}

		localRoots := make([]FilesystemRoot, 0, 2)
		for _, relative := range []string{
			filepath.Join("pip", "Cache"),
			"D3DSCache",
		} {
			path := filepath.Join(localAppData.RealPath, relative)
			root, exists := resolveNativeCacheDirectory(path)
			if !exists || !nativeCacheRootAllowed(root, home, localAppData) {
				continue
			}
			if filesystemRootLexicallyContains(localAppData.RealPath, root.RealPath) &&
				!filesystemRootLexicallyContains(path, root.RealPath) {
				continue
			}
			localRoots = append(localRoots, root)
		}
		roots = append(roots, localRoots...)
		if !hasHomeCache || !nativeCacheRootAllowed(homeCache, home, localAppData) {
			return roots
		}
		if filesystemRootLexicallyContains(localAppData.RealPath, homeCache.RealPath) &&
			!nativeCachePathWithinRoots(homeCache.RealPath, localRoots) {
			return roots
		}
		return append(roots, homeCache)
	default:
		return appendNativeCacheRoot(roots, homeCache, hasHomeCache, home)
	}
}

func resolveNativeCacheDirectory(path string) (FilesystemRoot, bool) {
	realPath, err := config.ResolveExistingAncestorRealPath(path)
	if err != nil {
		return FilesystemRoot{}, false
	}
	info, err := os.Stat(realPath)
	if err != nil || !info.IsDir() {
		return FilesystemRoot{}, false
	}
	return FilesystemRoot{LexicalPath: path, RealPath: realPath, Info: info}, true
}

func appendNativeCacheRoot(roots []FilesystemRoot, root FilesystemRoot, exists bool, home FilesystemRoot) []FilesystemRoot {
	if exists && nativeCacheRootAllowed(root, home) {
		return append(roots, root)
	}
	return roots
}

func nativeCacheRootAllowed(root FilesystemRoot, protectedRoots ...FilesystemRoot) bool {
	if isFilesystemVolumeRoot(root.RealPath) {
		return false
	}
	for _, protected := range protectedRoots {
		if filesystemRootLexicallyContains(root.RealPath, protected.RealPath) {
			return false
		}
	}
	return true
}

func nativeCachePathWithinRoots(path string, roots []FilesystemRoot) bool {
	for _, root := range roots {
		if filesystemRootLexicallyContains(root.RealPath, path) {
			return true
		}
	}
	return false
}

func (p *FileAccessPolicy) isWithinCacheRoot(resolvedPath string, cacheRoots []FilesystemRoot) bool {
	if len(cacheRoots) == 0 {
		return false
	}
	realPath, err := config.ResolveExistingAncestorRealPath(resolvedPath)
	if err != nil {
		return false
	}
	return nativeCachePathWithinRoots(realPath, cacheRoots)
}
