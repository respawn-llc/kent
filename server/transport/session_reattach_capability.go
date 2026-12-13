package transport

import (
	"core/shared/fileinstall"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const sessionReattachAuthorityKeyFile = "session-reattach.key"

var sessionReattachAuthorityFileMu sync.Mutex

type sessionReattachAuthority struct {
	key [sha256.Size]byte
}

func loadSessionReattachAuthority(persistenceRoot string) (*sessionReattachAuthority, error) {
	root := strings.TrimSpace(persistenceRoot)
	if root == "" {
		return nil, errors.New("Session reattach persistence root is required")
	}
	sessionReattachAuthorityFileMu.Lock()
	defer sessionReattachAuthorityFileMu.Unlock()

	path := filepath.Join(root, sessionReattachAuthorityKeyFile)
	key, err := readSessionReattachAuthorityKey(path)
	if err == nil {
		return sessionReattachAuthorityFromKey(key)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("create Session reattach authority directory: %w", err)
	}
	authority := &sessionReattachAuthority{}
	if _, err := rand.Read(authority.key[:]); err != nil {
		return nil, fmt.Errorf("generate Session reattach authority: %w", err)
	}
	if err := writeSessionReattachAuthorityKey(path, authority.key[:]); err != nil {
		return nil, err
	}
	return authority, nil
}

func readSessionReattachAuthorityKey(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("Session reattach authority must be a regular file: %s", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(path, 0o600); err != nil {
			return nil, fmt.Errorf("set Session reattach authority permissions: %w", err)
		}
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read Session reattach authority: %w", err)
	}
	return key, nil
}

func sessionReattachAuthorityFromKey(key []byte) (*sessionReattachAuthority, error) {
	if len(key) != sha256.Size {
		return nil, fmt.Errorf("Session reattach authority key has %d bytes, want %d", len(key), sha256.Size)
	}
	authority := &sessionReattachAuthority{}
	copy(authority.key[:], key)
	return authority, nil
}

func writeSessionReattachAuthorityKey(path string, key []byte) error {
	stage := fileinstall.Options{Permissions: new(os.FileMode(0600))}
	if _, err := stage.Write(path, key, fileinstall.Replace, nil); err != nil {
		return fmt.Errorf("replace Session reattach authority: %w", err)
	}
	return nil
}

func (a *sessionReattachAuthority) issue(sessionID string) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	if a == nil {
		return "", errors.New("Session reattach authority is required")
	}
	return base64.RawURLEncoding.EncodeToString(a.signCapability(nil, []byte(sessionID))), nil
}

func (a *sessionReattachAuthority) signCapability(purpose, payload []byte) []byte {
	mac := hmac.New(sha256.New, a.key[:])
	_, _ = mac.Write(purpose)
	_, _ = mac.Write(payload)
	return mac.Sum(nil)
}

func (a *sessionReattachAuthority) authorizes(sessionID string, capability *string) bool {
	if a == nil || capability == nil {
		return false
	}
	expected, err := a.issue(sessionID)
	if err != nil {
		return false
	}
	return hmac.Equal([]byte(*capability), []byte(expected))
}
