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
	homeCacheConventional := hasHomeCache && nativeCachePathsEqual(homeCache.RealPath, homeCachePath, homeCache.Info)
	homeCacheAllowed := hasHomeCache && nativeCacheRootAllowed(homeCache, homeCacheConventional, homeRoot)
	switch runtime.GOOS {
	case "darwin":
		roots := make([]FilesystemRoot, 0, 2)
		if homeCacheAllowed {
			roots = append(roots, homeCache)
		}
		cachesPath := filepath.Join(homeRoot.RealPath, "Library", "Caches")
		if root, exists := resolveNativeCacheDirectory(filepath.Join(home, "Library", "Caches")); exists {
			conventional := nativeCachePathsEqual(root.RealPath, cachesPath, root.Info)
			if nativeCacheRootAllowed(root, conventional, homeRoot) {
				roots = append(roots, root)
			}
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
		conventional := nativeCachePathsEqual(xdgRoot.RealPath, xdgCacheHome, xdgRoot.Info)
		if nativeCacheRootAllowed(xdgRoot, conventional, homeRoot) {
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
		return windowsNativeFileCacheRoots(homeCache, homeCacheAllowed, localRoot, homeRoot)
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
	info, _, resolved, err := inspectNativeCachePath(realPath, nil, false)
	if err != nil {
		slog.Warn("native file cache root path inspection failed", "path", path, "resolved_path", realPath, "error", err)
		return FilesystemRoot{}, false
	}
	if !resolved {
		slog.Warn("native file cache root contains a filesystem component Go did not resolve", "path", path, "resolved_path", realPath)
		return FilesystemRoot{}, false
	}
	if info == nil {
		return FilesystemRoot{LexicalPath: path, RealPath: realPath}, true
	}
	if !info.IsDir() {
		slog.Warn("native file cache root unavailable", "path", path, "resolved_path", realPath, "error", "cache root is not a directory")
		return FilesystemRoot{}, false
	}
	return FilesystemRoot{LexicalPath: path, RealPath: realPath, Info: info}, true
}

func inspectNativeCachePath(path string, roots []FilesystemRoot, allowFileAncestors bool) (os.FileInfo, bool, bool, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, false, false, fmt.Errorf("resolve absolute native cache path %q: %w", path, err)
	}
	inside := false
	for _, root := range roots {
		if filesystemRootLexicallyContains(root.RealPath, absolute) {
			inside = true
			break
		}
	}

	var terminalInfo os.FileInfo
	terminal := true
	resolved := true
	err = walkFilesystemAncestors(absolute, func(component string, _ bool) (bool, error) {
		info, err := os.Lstat(component)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				terminal = false
				return false, nil
			}
			if errors.Is(err, syscall.ENOTDIR) {
				if !allowFileAncestors {
					resolved = false
					return true, nil
				}
				terminal = false
				return false, nil
			}
			return false, fmt.Errorf("inspect native cache path component %q: %w", component, err)
		}

		// Go reports unresolved Windows mount points as irregular non-directories.
		// Non-surrogate Cloud Files directories retain ModeDir alongside ModeIrregular.
		if info.Mode()&os.ModeSymlink != 0 || info.Mode()&os.ModeIrregular != 0 && !info.IsDir() {
			resolved = false
			return true, nil
		}
		if !terminal && !info.IsDir() && !allowFileAncestors {
			resolved = false
			return true, nil
		}
		if terminal {
			terminalInfo = info
		}
		if !inside {
			for _, root := range roots {
				if root.Info != nil && os.SameFile(info, root.Info) {
					inside = true
					break
				}
			}
		}
		terminal = false
		return false, nil
	})
	if err != nil {
		return nil, false, false, err
	}
	return terminalInfo, inside, resolved, nil
}

func nativeFileCacheHomeRoot(homeCache FilesystemRoot, exists bool) []FilesystemRoot {
	if !exists {
		return nil
	}
	return []FilesystemRoot{homeCache}
}

func nativeCacheRootAllowed(root FilesystemRoot, conventional bool, homeRoot FilesystemRoot) bool {
	if !conventional && isFilesystemVolumeRoot(root.RealPath) {
		slog.Warn("native file cache root resolves to a volume root", "path", root.LexicalPath, "resolved_path", root.RealPath)
		return false
	}
	if root.Info == nil && !conventional {
		slog.Warn("native file cache root redirect is not an existing directory", "path", root.LexicalPath, "resolved_path", root.RealPath)
		return false
	}
	coversHome, err := nativeCacheRootContains(root, homeRoot.RealPath)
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

func nativeCachePathsEqual(left string, right string, leftInfo os.FileInfo) bool {
	left = filepath.Clean(left)
	right = filepath.Clean(right)
	if left == right {
		return true
	}
	caseInsensitivePlatform := runtime.GOOS == "windows" || runtime.GOOS == "darwin"
	if !caseInsensitivePlatform || !strings.EqualFold(left, right) {
		return false
	}
	if leftInfo == nil {
		_, _, leftResolved, leftErr := inspectNativeCachePath(left, nil, false)
		_, _, rightResolved, rightErr := inspectNativeCachePath(right, nil, false)
		return leftErr == nil && rightErr == nil && leftResolved && rightResolved &&
			nativeCachePathsShareExistingAncestor(left, right)
	}
	rightInfo, _, resolved, err := inspectNativeCachePath(right, nil, false)
	if err != nil || !resolved || rightInfo == nil {
		return false
	}
	return os.SameFile(leftInfo, rightInfo)
}

func nativeCachePathsShareExistingAncestor(left string, right string) bool {
	leftTail := ""
	rightTail := ""
	for {
		leftInfo, leftErr := os.Stat(left)
		rightInfo, rightErr := os.Stat(right)
		if leftErr == nil && rightErr == nil {
			return leftTail == rightTail && os.SameFile(leftInfo, rightInfo)
		}
		if !errors.Is(leftErr, os.ErrNotExist) || !errors.Is(rightErr, os.ErrNotExist) {
			return false
		}
		leftParent := filepath.Dir(left)
		rightParent := filepath.Dir(right)
		if leftParent == left || rightParent == right {
			return false
		}
		leftTail = filepath.Join(filepath.Base(left), leftTail)
		rightTail = filepath.Join(filepath.Base(right), rightTail)
		left = leftParent
		right = rightParent
	}
}

func nativeCacheRootContains(root FilesystemRoot, candidate string) (bool, error) {
	_, inside, resolved, err := inspectNativeCachePath(candidate, []FilesystemRoot{root}, false)
	if err != nil {
		return false, err
	}
	return inside && resolved, nil
}

func windowsNativeFileCacheRoots(
	homeCache FilesystemRoot,
	hasHomeCache bool,
	localAppData FilesystemRoot,
	homeRoot FilesystemRoot,
) []FilesystemRoot {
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
		conventional := nativeCachePathsEqual(root.RealPath, path, root.Info)
		if !nativeCacheRootAllowed(root, conventional, homeRoot) {
			continue
		}
		withinLocalAppData, err := nativeCacheRootContains(localAppData, root.RealPath)
		if err != nil {
			slog.Warn("Windows native file cache root boundary check failed", "path", path, "error", err)
			continue
		}
		containsLocalAppData, err := nativeCacheRootContains(root, localAppData.RealPath)
		if err != nil {
			slog.Warn("Windows native file cache root boundary check failed", "path", path, "error", err)
			continue
		}
		if containsLocalAppData {
			slog.Warn("Windows native file cache root contains LocalAppData", "path", path, "resolved_path", root.RealPath)
			continue
		}
		if withinLocalAppData && !conventional {
			slog.Warn("Windows native file cache root resolves outside its designated directory", "path", path, "resolved_path", root.RealPath)
			continue
		}
		localRoots = append(localRoots, root)
	}

	roots := localRoots
	if !hasHomeCache {
		return roots
	}
	withinLocalAppData, err := nativeCacheRootContains(localAppData, homeCache.RealPath)
	if err != nil {
		slog.Warn("Windows home cache boundary check failed", "path", homeCache.LexicalPath, "error", err)
		return roots
	}
	containsLocalAppData, err := nativeCacheRootContains(homeCache, localAppData.RealPath)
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
