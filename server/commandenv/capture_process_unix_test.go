//go:build darwin || linux

package commandenv

import (
	"bytes"
	"context"
	"os/exec"
	"testing"
	"time"
)

func TestRunCaptureCommandDrainsExitTrapAndBoundsDescendantStdout(t *testing.T) {
	const endMarker = "KENT_CAPTURE_COMPLETE"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	command := exec.CommandContext(
		ctx,
		"/bin/sh",
		"-c",
		`sleep 7 2>/dev/null & trap 'dd if=/dev/zero bs=262144 count=1 2>/dev/null' EXIT; printf '%s' `+endMarker,
	)
	configureCaptureProcess(command)
	defer func() { _ = command.Cancel() }()

	output, err := runCaptureCommand(ctx, command)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(output, []byte(endMarker)) {
		t.Fatal("capture output did not contain its completion frame")
	}
	if got, want := len(output), len(endMarker)+262144; got != want {
		t.Fatalf("capture output size = %d, want %d", got, want)
	}
}
