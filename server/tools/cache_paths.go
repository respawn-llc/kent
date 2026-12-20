package tools

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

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
			return appendConventionalHomeCacheRoot(roots, homeCache, hasHomeCache, home)
		}
		localAppData, exists := resolveNativeCacheDirectory(localAppDataPath)
		if !exists {
			return appendConventionalHomeCacheRoot(roots, homeCache, hasHomeCache, home)
		}

		for _, relative := range []string{
			filepath.Join("pip", "Cache"),
			"D3DSCache",
		} {
			path := filepath.Join(localAppData.RealPath, relative)
			root, exists := resolveNativeCacheDirectory(path)
			if !exists || root.RealPath != filepath.Clean(path) || !nativeCacheRootAllowed(root, home, localAppData) {
				continue
			}
			roots = append(roots, root)
		}
		if !hasHomeCache || !nativeCacheRootAllowed(homeCache, home, localAppData) {
			return roots
		}
		if filesystemRootLexicallyContains(localAppData.RealPath, homeCache.RealPath) {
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
	if !nativeCacheDirectoryEstablished(realPath) {
		return FilesystemRoot{}, false
	}
	info, err := os.Stat(realPath)
	if err != nil || !info.IsDir() {
		return FilesystemRoot{}, false
	}
	return FilesystemRoot{LexicalPath: path, RealPath: realPath, Info: info}, true
}

func nativeCacheDirectoryEstablished(path string) bool {
	for current := filepath.Clean(path); ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil || !nativeCacheDirectoryComponent(info) {
			return false
		}
		parent := filepath.Dir(current)
		if parent == current {
			return true
		}
	}
}

func nativeCacheDirectoryComponent(info os.FileInfo) bool {
	return info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

func appendNativeCacheRoot(roots []FilesystemRoot, root FilesystemRoot, exists bool, home FilesystemRoot) []FilesystemRoot {
	if exists && nativeCacheRootAllowed(root, home) {
		return append(roots, root)
	}
	return roots
}

func appendConventionalHomeCacheRoot(roots []FilesystemRoot, root FilesystemRoot, exists bool, home FilesystemRoot) []FilesystemRoot {
	if !exists || root.RealPath != filepath.Join(home.RealPath, ".cache") {
		return roots
	}
	return appendNativeCacheRoot(roots, root, true, home)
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

func nativeCachePathWithinRoots(identity string, cacheRoots []FilesystemRoot) bool {
	if len(cacheRoots) == 0 {
		return false
	}
	for _, root := range cacheRoots {
		relative, err := filepath.Rel(root.RealPath, identity)
		if err != nil || !relativePathIsWithinRoot(relative) {
			continue
		}
		if nativeCacheTargetEstablished(root.RealPath, relative) {
			return true
		}
	}
	return false
}

func nativeCacheTargetEstablished(root string, relative string) bool {
	if relative == "." {
		return true
	}

	current := root
	components := strings.Split(relative, string(filepath.Separator))
	for index, component := range components {
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return true
		}
		// Go can report an unresolved Windows junction as an irregular non-directory.
		if err != nil || info.Mode()&os.ModeSymlink != 0 ||
			info.Mode()&os.ModeIrregular != 0 && !info.IsDir() {
			return false
		}
		if index < len(components)-1 && !info.IsDir() {
			return false
		}
	}
	return true
}
