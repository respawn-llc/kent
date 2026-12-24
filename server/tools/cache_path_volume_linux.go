//go:build linux

package tools

import (
	"path/filepath"

	"golang.org/x/sys/unix"
)

func isFilesystemVolumeRoot(path string) bool {
	cleaned := filepath.Clean(path)
	if !filepath.IsAbs(cleaned) {
		return true
	}
	if filepath.Dir(cleaned) == cleaned {
		return true
	}
	var stat unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, cleaned, 0, unix.STATX_BASIC_STATS, &stat); err != nil {
		return true
	}
	mountRootSupported := stat.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT != 0
	return !mountRootSupported || stat.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0
}
