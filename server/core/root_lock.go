package core

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/gofrs/flock"
)

var ErrPersistenceRootBusy = errors.New("persistence root is already owned by another app-server process")

type RootLockLease struct {
	path string
	lock *flock.Flock
}

func AcquireRootLock(persistenceRoot string) (*RootLockLease, error) {
	root := strings.TrimSpace(persistenceRoot)
	if root == "" {
		return nil, errors.New("persistence root is required")
	}
	path := filepath.Join(root, "app-server.lock")
	lock := flock.New(path)
	locked, err := lock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("acquire app-server root lock: %w", err)
	}
	if !locked {
		return nil, fmt.Errorf("%w: %s", ErrPersistenceRootBusy, path)
	}
	return &RootLockLease{path: path, lock: lock}, nil
}

// WithActivationRootLease holds the root lock through Core activation. On
// success Core owns the lease; on failure a supplied lease stays with its caller.
func WithActivationRootLease(persistenceRoot string, lease *RootLockLease, activate func(*RootLockLease) (*Core, error)) (app *Core, err error) {
	if lease != nil {
		return activate(lease)
	}
	lease, err = AcquireRootLock(persistenceRoot)
	if err != nil {
		return nil, fmt.Errorf("persistence bundle: root lock: %w", err)
	}
	defer func() {
		if app == nil {
			_ = lease.Close()
		}
	}()
	return activate(lease)
}

func (l *RootLockLease) Close() error {
	if l == nil || l.lock == nil {
		return nil
	}
	if err := l.lock.Unlock(); err != nil {
		return fmt.Errorf("release app-server root lock %s: %w", l.path, err)
	}
	return nil
}
