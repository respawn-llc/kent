// Package fileinstall publishes a complete file without exposing partial writes.
package fileinstall

import (
	"errors"
	"os"
	"path/filepath"
)

type Mode uint8

const (
	Create Mode = iota
	Rename
	// Replace uses write-through on Windows for Workflow and Session event logs.
	Replace
)

// Publish installs a closed file. Create leaves the staging link owned by
// the caller, including when the destination already exists.
func Publish(staged, path string, mode Mode) error {
	switch mode {
	case Create:
		return os.Link(staged, path)
	case Rename:
		return os.Rename(staged, path)
	case Replace:
		return replace(staged, path)
	default:
		return errors.New("invalid file installation mode")
	}
}

func Cleanup(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

type Options struct {
	Permissions *os.FileMode
	Sync        bool
}

// Finish owns the open file. A caller with a private staging workspace
// retains ownership of its path and cleanup.
func (o Options) Finish(f *os.File, write func(*os.File) error) error {
	err := write(f)
	if err == nil && o.Permissions != nil {
		err = f.Chmod(*o.Permissions)
	}
	if err == nil && o.Sync {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func (o Options) Stage(dir, pattern string, write func(*os.File) error) (string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	if err = o.Finish(f, write); err != nil {
		return "", errors.Join(err, Cleanup(f.Name()))
	}
	return f.Name(), nil
}

// Write returns whether publication succeeded even if staging cleanup failed.
func (o Options) Write(path string, data []byte, mode Mode, check func(string) error) (published bool, err error) {
	stage, err := o.Stage(filepath.Dir(path), ".kent-tmp-*", func(f *os.File) error {
		_, err := f.Write(data)
		return err
	})
	if err != nil {
		return false, err
	}
	defer func() {
		if !published || mode == Create {
			if cleanup := Cleanup(stage); cleanup != nil {
				err = errors.Join(err, cleanup)
			}
		}
	}()
	if check != nil {
		if err = check(stage); err != nil {
			return false, err
		}
	}
	err = Publish(stage, path, mode)
	return err == nil, err
}
