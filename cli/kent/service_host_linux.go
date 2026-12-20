//go:build linux

package main

import (
	"context"
	"fmt"
	"os"
)

func verifyPerUserService(ctx context.Context) error {
	result, err := runServiceCommand(
		ctx,
		"systemctl",
		"--user",
		"show",
		serviceSystemdUnitName,
		"--property=MainPID",
		"--value",
	)
	if err != nil {
		return fmt.Errorf("inspect the systemd user service: %w", err)
	}
	pid := parsePositiveInt(result.Stdout)
	if pid != os.Getpid() {
		return fmt.Errorf("systemd user service process is %d, current process is %d", pid, os.Getpid())
	}
	return nil
}
