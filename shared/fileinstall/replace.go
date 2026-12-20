//go:build !windows

package fileinstall

import (
	"fmt"
	"os"
)

func replace(stagedPath, path string) error {
	if err := os.Rename(stagedPath, path); err != nil {
		return fmt.Errorf("install staged file: %w", err)
	}
	return nil
}
