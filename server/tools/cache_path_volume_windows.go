//go:build windows

package tools

import "path/filepath"

func isFilesystemVolumeRoot(path string) bool {
	cleaned := filepath.Clean(path)
	return filepath.IsAbs(cleaned) && filepath.Dir(cleaned) == cleaned
}
