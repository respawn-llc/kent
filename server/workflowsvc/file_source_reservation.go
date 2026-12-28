package workflowsvc

import (
	"context"
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"core/server/workflowfile"
	"core/shared/fileinstall"
	"core/shared/runtimeids"
)

func (s *Service) checkWorkflowSourceReservation(ctx context.Context, id runtimeids.WorkflowID, path string) (err error) {
	parent, name := filepath.Dir(path), filepath.Base(path)
	dirInfo, err := os.Stat(parent)
	if err != nil {
		return err
	}
	var probe filenameProbe
	defer func() {
		if probe.info != nil {
			if cleanup := fileinstall.Cleanup(probe.path); cleanup != nil {
				err = cleanup
			}
		}
	}()
	return s.metadata.CheckWorkflowSourceReservation(ctx, id, path, func(candidate string) (bool, error) {
		if candidateParent := filepath.Dir(candidate); candidateParent != parent {
			info, err := os.Stat(candidateParent)
			switch {
			case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
				return false, nil
			case err != nil:
				return false, err
			case !os.SameFile(dirInfo, info):
				return false, nil
			}
		}
		candidateName := filepath.Base(candidate)
		if candidateName == name {
			return true, nil
		}
		if file, err := os.Lstat(path); err == nil {
			return sameFileAt(file, candidate)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		if probe.info == nil {
			p, err := openFilenameProbe(parent, name)
			if err != nil {
				return false, err
			}
			probe = p
		}
		alias := filepath.Join(parent, strings.TrimSuffix(candidateName, workflowfile.Extension)+probe.extension)
		return sameFileAt(probe.info, alias)
	})
}

func sameFileAt(file fs.FileInfo, path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil && os.SameFile(file, info), err
}

type filenameProbe struct {
	path, extension string
	info            fs.FileInfo
}

func openFilenameProbe(parent, name string) (filenameProbe, error) {
	// Replace the common .kwf suffix to preserve the filename length and ask
	// the actual destination directory to compare the two stems.
	stem := strings.TrimSuffix(name, workflowfile.Extension)
	for range 8 {
		extension := ".0" + rand.Text()[:2]
		path := filepath.Join(parent, stem+extension)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return filenameProbe{}, err
		}
		info, statErr := f.Stat()
		if err := errors.Join(statErr, f.Close()); err != nil {
			return filenameProbe{}, errors.Join(err, fileinstall.Cleanup(path))
		}
		return filenameProbe{path: path, extension: extension, info: info}, nil
	}
	return filenameProbe{}, errors.New("could not allocate a temporary filename to check Workflow source reservations")
}
