//go:build darwin

package commandenv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"strconv"

	"howett.net/plist"
)

func currentAccount(ctx context.Context) (account, error) {
	uid := os.Getuid()
	if uid == 0 || uid != os.Geteuid() {
		return account{}, errors.New("the service must run as its non-root account")
	}
	current, err := user.Current()
	if err != nil {
		return account{}, fmt.Errorf("resolve the current macOS service account: %w", err)
	}
	resolvedUID, err := strconv.Atoi(current.Uid)
	if err != nil || resolvedUID != uid || current.Username == "" {
		return account{}, errors.New("the macOS account identity does not match the running process")
	}
	dscl, err := bootstrapEnvironmentLookup("dscl")
	if err != nil {
		return account{}, err
	}
	command := exec.CommandContext(ctx, dscl, "-plist", "/Search", "-read", "/Users/"+current.Username, "NFSHomeDirectory", "UserShell")
	command.Env = []string{"PATH=" + bootstrapSearchPath}
	command.Stderr = io.Discard
	output, err := command.Output()
	if err != nil {
		if ctx.Err() != nil {
			return account{}, fmt.Errorf("resolve the macOS service account through Directory Services: %w", ctx.Err())
		}
		return account{}, errors.New("resolve the macOS service account through Directory Services")
	}
	var attributes struct {
		Home  []string `plist:"dsAttrTypeStandard:NFSHomeDirectory"`
		Shell []string `plist:"dsAttrTypeStandard:UserShell"`
	}
	if _, err := plist.Unmarshal(output, &attributes); err != nil {
		return account{}, errors.New("decode the macOS service account record from Directory Services")
	}
	if len(attributes.Home) != 1 || len(attributes.Shell) != 1 {
		return account{}, errors.New("Directory Services did not return one home directory and login shell")
	}
	return account{uid: resolvedUID, username: current.Username, home: attributes.Home[0], shell: attributes.Shell[0]}, nil
}
