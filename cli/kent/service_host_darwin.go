//go:build darwin

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
)

func verifyPerUserService(ctx context.Context) error {
	loaded, output := launchdLoaded(ctx)
	if !loaded {
		return errors.New("the LaunchAgent is not loaded in the current user session")
	}
	if pid := launchdPID(output); pid != os.Getpid() {
		return fmt.Errorf("the LaunchAgent process is %d, current process is %d", pid, os.Getpid())
	}
	return nil
}
