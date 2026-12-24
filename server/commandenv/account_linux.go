//go:build linux

package commandenv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

func currentAccount(ctx context.Context) (account, error) {
	uid := os.Getuid()
	if uid == 0 || uid != os.Geteuid() {
		return account{}, errors.New("the service must run as its non-root account")
	}
	getent, err := bootstrapEnvironmentLookup("getent")
	if err != nil {
		return account{}, err
	}
	command := exec.CommandContext(ctx, getent, "passwd", strconv.Itoa(uid))
	command.Env = []string{"PATH=" + bootstrapSearchPath}
	command.Stderr = io.Discard
	output, err := command.Output()
	if err != nil {
		if ctx.Err() != nil {
			return account{}, fmt.Errorf("resolve the service account through NSS: %w", ctx.Err())
		}
		return account{}, errors.New("resolve the service account through NSS")
	}
	fields := strings.SplitN(strings.TrimSpace(string(output)), ":", 7)
	if len(fields) != 7 {
		return account{}, errors.New("NSS did not return the current service account")
	}
	resolvedUID, err := strconv.Atoi(fields[2])
	if err != nil || resolvedUID != uid {
		return account{}, errors.New("NSS returned a different service account identity")
	}
	return account{uid: resolvedUID, username: fields[0], home: fields[5], shell: fields[6]}, nil
}
