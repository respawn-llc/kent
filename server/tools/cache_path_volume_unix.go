//go:build darwin || linux

package tools

import (
	"os"
	"path/filepath"
	"syscall"
)

func isFilesystemVolumeRoot(path string) bool {
	cleaned := filepath.Clean(path)
	if !filepath.IsAbs(cleaned) {
		return false
	}
	parent := filepath.Dir(cleaned)
	if parent == cleaned {
		return true
	}

	info, err := os.Stat(cleaned)
	if err != nil {
		return false
	}
	parentInfo, err := os.Stat(parent)
	if err != nil {
		return false
	}
	// Mounted volume roots have a different device identity from their parent.
	infoStat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	parentStat, ok := parentInfo.Sys().(*syscall.Stat_t)
	return ok && infoStat.Dev != parentStat.Dev
}
