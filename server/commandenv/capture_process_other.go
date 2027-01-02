//go:build !darwin && !linux

package commandenv

import "os/exec"

func configureCaptureProcess(command *exec.Cmd) {}
