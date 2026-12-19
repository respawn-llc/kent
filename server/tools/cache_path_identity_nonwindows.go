//go:build !windows

package tools

import "core/shared/config"

func nativeCacheFilesystemPath(path string) (string, error) {
	return config.ResolveExistingAncestorRealPath(path)
}
