//go:build !darwin && !linux

package commandenv

import (
	"context"
	"errors"
)

func currentAccount(context.Context) (account, error) {
	return account{}, errors.New("managed developer environment capture is supported on macOS and Linux only")
}
