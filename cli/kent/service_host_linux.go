//go:build linux

package main

import (
	"context"
	"fmt"
	"os"
)

func verifyPerUserService(ctx context.Context) error {
	runtime, err := loadSystemdRuntime(ctx)
	if err != nil {
		return fmt.Errorf("inspect the systemd user service: %w", err)
	}
	if runtime.MainPID != os.Getpid() {
		return fmt.Errorf("systemd user service process is %d, current process is %d", runtime.MainPID, os.Getpid())
	}
	return nil
}
