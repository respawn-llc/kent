package session

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"core/shared/fileinstall"
	"core/shared/imagefileio"

	"github.com/google/uuid"
)

const webpArtifactDirectory = "webp"
const webpArtifactExtension = ".webp"

type WebPAttachment struct {
	File *WebPArtifact `json:"file,omitempty"`
}

// A nil image means the original is unavailable under the current read policy.
type WebPRecovery func(WebPArtifact) ([]byte, error)

type WebPArtifact struct {
	ID             uuid.UUID `json:"id"`
	OriginalPath   string    `json:"original_path"`
	OriginalDigest string    `json:"original_sha256"`
	Raw            bool      `json:"raw"`
	Detail         string    `json:"detail"`
	Digest         string    `json:"sha256"`
}

func (a WebPArtifact) validate() error {
	if !validWebPArtifactID(a.ID) ||
		!filepath.IsAbs(a.OriginalPath) || (a.Detail != "auto" && a.Detail != "original") ||
		!validWebPDigest(a.Digest) || !validWebPDigest(a.OriginalDigest) {
		return fmt.Errorf("invalid WebP artifact %s", a.ID)
	}
	return nil
}

func validWebPDigest(value string) bool {
	digest, err := hex.DecodeString(value)
	return err == nil && len(digest) == sha256.Size
}

func validWebPArtifactID(id uuid.UUID) bool {
	return id.Version() == 4 && id.Variant() == uuid.RFC4122
}

func (s *Store) UsesExternalWebP() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta.ImageStorageLayout != nil && *s.meta.ImageStorageLayout == ImageStorageExternalWebP
}

func (s *Store) StageWebP(data []byte, originalPath, originalDigest string, raw bool, detail string) (WebPArtifact, error) {
	artifact := WebPArtifact{
		ID: uuid.New(), OriginalPath: originalPath, OriginalDigest: originalDigest, Raw: raw, Detail: detail, Digest: imagefileio.SHA256(data),
	}
	if err := artifact.validate(); err != nil {
		return WebPArtifact{}, err
	}
	if err := installWebP(s.Dir(), artifact.ID, data, fileinstall.Create); err != nil {
		return WebPArtifact{}, fmt.Errorf("save Session WebP %s: %w", artifact.ID, err)
	}
	return artifact, nil
}

func webpArtifactPath(sessionDir string, id uuid.UUID) string {
	return filepath.Join(sessionDir, webpArtifactDirectory, id.String()+webpArtifactExtension)
}

func installWebP(sessionDir string, id uuid.UUID, data []byte, mode fileinstall.Mode) error {
	dir := filepath.Join(sessionDir, webpArtifactDirectory)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("WebP artifact directory is not a directory: %s", dir)
	}
	path := webpArtifactPath(sessionDir, id)
	published, err := (fileinstall.Options{Sync: true}).Write(path, data, mode, nil)
	if err == nil {
		err = errors.Join(syncSessionDirectory(dir), syncSessionDirectory(sessionDir))
	}
	if published && err != nil {
		return errors.Join(err, fileinstall.Cleanup(path))
	}
	return err
}

func (s *Store) ReleaseWebP(artifact WebPArtifact) error {
	dir := s.Dir()
	info, err := os.Lstat(filepath.Join(dir, webpArtifactDirectory))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("invalid Session WebP directory in %s", dir)
	}
	return fileinstall.Cleanup(webpArtifactPath(dir, artifact.ID))
}

func (s *Store) RestoreWebP(artifact WebPArtifact, recoverOriginal WebPRecovery) ([]byte, error) {
	dir := s.Dir()
	data, err := readWebP(dir, artifact)
	if errors.Is(err, os.ErrNotExist) {
		return recoverWebP(dir, artifact, recoverOriginal)
	}
	if err != nil {
		return nil, fmt.Errorf("read Session WebP %s: %w", artifact.ID, err)
	}
	return data, nil
}

func recoverWebP(dir string, artifact WebPArtifact, recoverOriginal WebPRecovery) ([]byte, error) {
	if recoverOriginal == nil {
		return nil, nil
	}
	data, err := recoverOriginal(artifact)
	if err != nil || data == nil {
		return nil, err
	}
	if !artifact.Matches(data) {
		return nil, nil
	}
	if err := installWebP(dir, artifact.ID, data, fileinstall.Replace); err != nil {
		return nil, fmt.Errorf("save recovered WebP %s: %w", artifact.ID, err)
	}
	return data, nil
}

func readWebP(sessionDir string, artifact WebPArtifact) ([]byte, error) {
	dir := filepath.Join(sessionDir, webpArtifactDirectory)
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("invalid Session WebP directory: %s", dir)
	}
	f, err := openRegularSessionFile(webpArtifactPath(sessionDir, artifact.ID), "WebP artifact")
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, imagefileio.MaxAttachmentBytes+1))
	if err := errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	if int64(len(data)) > imagefileio.MaxAttachmentBytes || !artifact.Matches(data) {
		return nil, errors.New("WebP artifact contents do not match the saved attachment")
	}
	return data, nil
}

func (a WebPArtifact) Matches(data []byte) bool {
	return imagefileio.SHA256(data) == a.Digest
}

func eventWebPArtifact(record EventRecord) (*WebPArtifact, error) {
	if kind, err := record.Kind(); err != nil || kind != EventKindToolCompletion {
		return nil, err
	}
	payload, err := record.Payload()
	if err != nil {
		return nil, err
	}
	completion := payload.(ToolCompletionRecord)
	if completion.WebP == nil {
		return nil, nil
	}
	return completion.WebP.File, nil
}

type missingSourceWebPError struct {
	id  uuid.UUID
	err error
}

func (e *missingSourceWebPError) Error() string {
	return fmt.Sprintf("source Session WebP %s is missing: %v", e.id, e.err)
}

func (e *missingSourceWebPError) Unwrap() error { return e.err }

func copyWebPArtifact(sourceDir, destinationDir string, file WebPArtifact) error {
	data, err := readWebP(sourceDir, file)
	if errors.Is(err, os.ErrNotExist) {
		return &missingSourceWebPError{id: file.ID, err: err}
	}
	if err != nil {
		return fmt.Errorf("read source Session WebP %s: %w", file.ID, err)
	}
	// A resumed, unstarted clone can already contain the same copied file.
	// The source digest fixes the bytes for this identity.
	if err := installWebP(destinationDir, file.ID, data, fileinstall.Replace); err != nil {
		return fmt.Errorf("copy Session WebP %s: %w", file.ID, err)
	}
	return nil
}
