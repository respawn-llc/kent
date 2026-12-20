//go:build darwin || linux

package main

import (
	"context"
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
	return runServeServer(ctx, spec.Config.PersistenceRoot, true, stderr)
}
