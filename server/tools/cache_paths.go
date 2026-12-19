package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"core/shared/config"
)

func nativeFileCacheRoots() ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve server user home: %w", err)
	}
	if !filepath.IsAbs(home) {
		return nil, fmt.Errorf("server user home %q is not absolute", home)
	}
	candidates := []string{filepath.Join(home, ".cache")}
	var localAppDataRoot *string
	switch runtime.GOOS {
	case "darwin":
		candidates = append(candidates, filepath.Join(home, "Library", "Caches"))
	case "linux":
		if xdgCacheHome, set := os.LookupEnv("XDG_CACHE_HOME"); set && filepath.IsAbs(xdgCacheHome) {
			xdgRoot, err := config.CanonicalPathIdentity(xdgCacheHome)
			if err != nil {
				return nil, fmt.Errorf("resolve XDG cache root %q: %w", xdgCacheHome, err)
			}
			homeRoot, err := config.CanonicalPathIdentity(home)
			if err != nil {
				return nil, fmt.Errorf("resolve server user home %q: %w", home, err)
			}
			// Reject cache roots that cover the server user's home or filesystem root.
			if xdgRoot != string(filepath.Separator) && !pathWithinRoot(homeRoot, xdgRoot) {
				candidates = append(candidates, xdgCacheHome)
			}
		}
	case "windows":
		// UserCacheDir returns LocalAppData on Windows.
		localAppData, err := os.UserCacheDir()
		if err != nil {
			return nil, fmt.Errorf("resolve LocalAppData: %w", err)
		}
		if !filepath.IsAbs(localAppData) {
			return nil, fmt.Errorf("LocalAppData %q is not absolute", localAppData)
		}
		root, err := config.CanonicalPathIdentity(localAppData)
		if err != nil {
			return nil, fmt.Errorf("resolve LocalAppData %q: %w", localAppData, err)
		}
		localAppDataRoot = &root
		candidates = append(
			candidates,
			filepath.Join(localAppData, "pip", "Cache"),
			filepath.Join(localAppData, "D3DSCache"),
		)
	}

	roots := make([]string, 0, len(candidates))
	seen := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		root, err := config.CanonicalPathIdentity(candidate)
		if err != nil {
			return nil, fmt.Errorf("resolve cache root %q: %w", candidate, err)
		}
		if _, exists := seen[root]; exists {
			continue
		}
		seen[root] = struct{}{}
		// A candidate may alias LocalAppData or one of its ancestors.
		if localAppDataRoot != nil && pathWithinRoot(*localAppDataRoot, root) {
			continue
		}
		roots = append(roots, root)
	}
	return roots, nil
}
