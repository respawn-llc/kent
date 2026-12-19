//go:build windows

package tools

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// Resolve junctions through an open handle; EvalSymlinks does not resolve them.
func nativeCacheFilesystemPath(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve absolute cache path %q: %w", path, err)
	}
	absolute = filepath.Clean(absolute)
	current := absolute
	for {
		if _, err := os.Stat(current); err == nil {
			resolved, err := nativeCacheFinalPath(current)
			if err != nil {
				return "", err
			}
			relative, err := filepath.Rel(current, absolute)
			if err != nil {
				return "", fmt.Errorf("resolve cache path tail for %q: %w", absolute, err)
			}
			return filepath.Clean(filepath.Join(resolved, relative)), nil
		} else if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return "", fmt.Errorf("inspect cache path ancestor %q: %w", current, err)
		}

		parent := filepath.Dir(current)
		if parent == current {
			return "", fmt.Errorf("resolve cache path %q: no existing ancestor", absolute)
		}
		current = parent
	}
}

func nativeCacheFinalPath(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open cache path %q: %w", path, err)
	}
	defer file.Close()

	raw, err := file.SyscallConn()
	if err != nil {
		return "", fmt.Errorf("access cache path handle %q: %w", path, err)
	}
	var finalPath string
	var callErr error
	if err := raw.Control(func(handle uintptr) {
		buffer := make([]uint16, 32768)
		size, err := windows.GetFinalPathNameByHandle(
			windows.Handle(handle),
			&buffer[0],
			uint32(len(buffer)),
			0,
		)
		if err != nil {
			callErr = err
			return
		}
		if size >= uint32(len(buffer)) {
			callErr = fmt.Errorf("final cache path exceeds Windows path limit")
			return
		}
		finalPath = windows.UTF16ToString(buffer[:size])
	}); err != nil {
		return "", fmt.Errorf("resolve final cache path %q: %w", path, err)
	}
	if callErr != nil {
		return "", fmt.Errorf("resolve final cache path %q: %w", path, callErr)
	}
	if strings.HasPrefix(finalPath, `\\?\UNC\`) {
		finalPath = `\\` + strings.TrimPrefix(finalPath, `\\?\UNC\`)
	} else {
		finalPath = strings.TrimPrefix(finalPath, `\\?\`)
	}
	return filepath.Clean(finalPath), nil
}
