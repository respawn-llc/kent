//go:build darwin || linux

package commandenv

import "syscall"

const accessExecute = 1

func canExecute(path string) bool {
	return syscall.Access(path, accessExecute) == nil
}
