//go:build darwin || linux

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
)

func serviceHostArguments(persistenceRoot string) []string {
	args := []string{"service", "run"}
	if trimmed := strings.TrimSpace(persistenceRoot); trimmed != "" {
		args = append(args, "--persistence-root", trimmed)
	}
	return args
}

func serviceHostRun(spec serviceSpec, _ io.Writer, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := verifyPerUserService(ctx); err != nil {
		_, _ = fmt.Fprintf(stderr, "service run requires the registered per-user service manager: %v\n", err)
		return 1
	}
	return runServeServer(ctx, spec.Config.PersistenceRoot, true, stderr)
}
