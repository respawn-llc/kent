package shell

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"

	"core/shared/invariant"
	"core/shared/runtimeids"
)

type outputCapture interface {
	Destination() captureDestination
	Open() (io.ReadCloser, error)
	FilePath() *string
	RetainCompletion(string) (completionArtifact, error)
	Release()
}

type completionArtifact interface {
	Read() (string, error)
	Release()
}

func requireOutputPath(path *string, processID string) (string, error) {
	if path != nil && *path != "" {
		return *path, nil
	}
	err := errors.New("shell process publication requires an output file")
	invariant.NewPolicy(invariant.WithSink(invariant.SinkFunc(func(diagnostic invariant.Diagnostic) {
		slog.Error("shell publication invariant", "diagnostic", diagnostic)
	}))).Check(false, invariant.BackgroundEventDiagnostic(invariant.BackgroundEventDiagnosticInput{
		Operation: "publish_shell_output",
		ProcessID: processID,
		Cause:     err.Error(),
	}))
	return "", err
}

type captureSlotOpener func(id string) (outputCapture, error)

type fileCapture struct {
	log *os.File
	id  string
}

func prepareFileCapture(identity runtimeids.SessionIdentity) (captureSlotOpener, error) {
	root := "/tmp"
	if runtime.GOOS == "windows" {
		root = os.TempDir()
	}
	directory := filepath.Join(root, "kent", identity.String())
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, fmt.Errorf("prepare background shell log directory: %w", err)
	}
	return func(id string) (outputCapture, error) {
		log, err := os.OpenFile(filepath.Join(directory, id+".log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, fmt.Errorf("create background shell log: %w", err)
		}
		return &fileCapture{log: log, id: id}, nil
	}, nil
}

func (c *fileCapture) Destination() captureDestination { return c.log }
func (c *fileCapture) Open() (io.ReadCloser, error)    { return os.Open(c.log.Name()) }
func (c *fileCapture) FilePath() *string               { return new(c.log.Name()) }

func (c *fileCapture) RetainCompletion(output string) (completionArtifact, error) {
	artifact := c.completionArtifact()
	return artifact, os.WriteFile(artifact.path, []byte(output), 0o600)
}

func (c *fileCapture) completionArtifact() fileCompletionArtifact {
	return fileCompletionArtifact{id: c.id, path: c.log.Name() + ".completion"}
}

func (c *fileCapture) Release() {
	removeShellArtifact(c.id, c.log.Name())
	c.completionArtifact().Release()
}

type fileCompletionArtifact struct{ id, path string }

func (a fileCompletionArtifact) Read() (string, error) {
	return readOutputFileLimited(a.path, maxFullLogPostprocessBytes)
}

func (a fileCompletionArtifact) Release() { removeShellArtifact(a.id, a.path) }

func removeShellArtifact(processID string, path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Error("remove background shell output artifact", "process_id", processID, "path", path, "error", err)
	}
}
