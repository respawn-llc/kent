//go:build darwin

package tools

import (
	"os"
	"path/filepath"
	"syscall"
)

func isFilesystemVolumeRoot(path string) bool {
	cleaned := filepath.Clean(path)
	if !filepath.IsAbs(cleaned) {
		return true
	}
	parent := filepath.Dir(cleaned)
	if parent == cleaned {
		return true
	}

	info, err := os.Stat(cleaned)
	if err != nil {
		return true
	}
	parentInfo, err := os.Stat(parent)
	if err != nil {
		return true
	}
	// Mounted volume roots have a different device identity from their parent.
	infoStat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return true
	}
	parentStat, ok := parentInfo.Sys().(*syscall.Stat_t)
	return !ok || infoStat.Dev != parentStat.Dev
}
