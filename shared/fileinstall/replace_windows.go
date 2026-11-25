//go:build windows

package fileinstall

import (
	"fmt"

	"golang.org/x/sys/windows"
)

func Replace(stagedPath, path string) error {
	staged, err := windows.UTF16PtrFromString(stagedPath)
	if err != nil {
		return fmt.Errorf("encode staged file path: %w", err)
	}
	target, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("encode file path: %w", err)
	}
	if err := windows.MoveFileEx(
		staged,
		target,
		windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH,
	); err != nil {
		return fmt.Errorf("install staged file: %w", err)
	}
	return nil
}
