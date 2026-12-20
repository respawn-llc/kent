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
	parent := filepath.Dir(cleaned)
	if parent == cleaned {
		return true
	}

	rootMountID, rootKnown := linuxMountID(cleaned)
	parentMountID, parentKnown := linuxMountID(parent)
	// Treat every mount boundary as uncertain, including whole-volume bind mounts.
	return !rootKnown || !parentKnown || rootMountID != parentMountID
}

func linuxMountID(path string) (uint64, bool) {
	var stat unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, 0, unix.STATX_MNT_ID, &stat); err != nil ||
		stat.Mask&unix.STATX_MNT_ID == 0 {
		return 0, false
	}
	return stat.Mnt_id, true
}
