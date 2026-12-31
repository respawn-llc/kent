package tools

import (
	"path/filepath"
	"strings"
	"sync"
)

var (
	pathMu      sync.Mutex
	activePaths = make(map[string]chan struct{})
)

func LockFileAccessPaths(paths []string) func() {
	keys := make([]string, 0, len(paths))
	for _, path := range paths {
		if key := canonicalLockKey(path); key != "" {
			keys = append(keys, key)
		}
	}
	// Claim the complete set together so overlapping patches never wait
	// while holding a partial set of paths.
	released := make(chan struct{})
retry:
	for {
		pathMu.Lock()
		for _, key := range keys {
			if owner := activePaths[key]; owner != nil {
				pathMu.Unlock()
				<-owner
				continue retry
			}
		}
		for _, key := range keys {
			activePaths[key] = released
		}
		pathMu.Unlock()
		break
	}
	return func() {
		pathMu.Lock()
		defer pathMu.Unlock()
		for _, key := range keys {
			delete(activePaths, key)
		}
		close(released)
	}
}

func canonicalLockKey(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	if abs, err := filepath.Abs(trimmed); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(trimmed)
}
