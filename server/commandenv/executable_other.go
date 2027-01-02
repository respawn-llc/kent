//go:build !darwin && !linux

package commandenv

import "os"

func canExecute(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}
