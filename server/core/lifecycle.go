package core

import (
	"context"
	"errors"
	"fmt"
)

func (s *Core) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		record := func(name string, err error) {
			if err != nil {
				s.closeErr = errors.Join(s.closeErr, fmt.Errorf("%s: %w", name, err))
			}
		}
		record("server operations", s.operations.Close())
		s.sleep.Close()
		record("workflow execution controller", s.controller.Close())
		record("session runtime authority", s.runtimeAuthority.Close(context.Background()))
		record("update status service", s.updates.Close())
		if s.background != nil {
			record("background manager", s.background.Close())
		}
		record("metadata store", s.metadataStore.Close())
		record("persistence root lock", s.rootLease.Close())
		record("Session settings observation", s.settingsChanges.Close())
	})
	return s.closeErr
}

// BundleResourceRequiredError reports that a required resource for a server
// bundle was not supplied. It carries the bundle and resource names so callers
// match the specific missing dependency with errors.As instead of parsing the
// rendered message.
type BundleResourceRequiredError struct {
	BundleName   string
	ResourceName string
}

func (e BundleResourceRequiredError) Error() string {
	return fmt.Sprintf("%s bundle: %s is required", e.BundleName, e.ResourceName)
}

func bundleResourceRequiredError(bundleName string, resourceName string) error {
	return BundleResourceRequiredError{BundleName: bundleName, ResourceName: resourceName}
}
