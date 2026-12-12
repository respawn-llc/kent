//go:build !unix

package startup

import (
	"net"

	"core/shared/config"
)

func listenLocalSocket(config.App) (net.Listener, bool, error) {
	return nil, false, nil
}
