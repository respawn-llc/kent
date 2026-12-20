package shell

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"core/server/tools/shell/postprocess"
	"core/shared/textutil"
	"core/shared/toolspec"
)

// ErrOutputLogExceedsFullReadLimit is returned when a captured output log is
// larger than the permitted full-read byte limit. Callers and tests match this
// with errors.Is rather than comparing rendered message text.
var ErrOutputLogExceedsFullReadLimit = errors.New("output log exceeds full-read limit")

func (m *Manager) applyPostprocessing(ctx context.Context, entry *processEntry, output string, exitCode *int, backgrounded bool, maxOutputChars int) (postprocess.Result, error) {
	if entry == nil || entry.postprocessor == nil {
		return postprocess.Result{}, errors.New("shell process has no captured postprocessor")
	}
	return entry.postprocessor.Apply(ctx, postprocess.Request{
		ToolName:        toolspec.ToolExecCommand,
		CommandText:     entry.command,
		Workdir:         entry.workdir,
		OwnerSessionID:  entry.ownerSessionID,
		Environment:     append([]string(nil), entry.environment...),
		ExitCode:        textutil.Pointer(exitCode),
		Raw:             entry.raw,
		Output:          output,
		MaxDisplayChars: maxOutputChars,
		Backgrounded:    backgrounded,
	})
}

func limitModelVisibleFallbackOutput(output string, preservesRaw bool) string {
	if preservesRaw {
		return output
	}
	return postprocess.LimitOutputLines(output)
}
func mergeOperationalWarning(existing postprocess.Warning, message string) (postprocess.Warning, error) {
	warning, err := postprocess.NewWarning(message)
	if err != nil {
		return nil, err
	}
	return postprocess.MergeWarnings(existing, warning), nil
}

func readOutputFileLimited(path string, maxBytes int64) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return "", fmt.Errorf("output log path is empty")
	}
	return readCapturedOutputLimited(fileOutputReader(trimmed), maxBytes)
}

type outputReader func() (io.ReadCloser, error)

func fileOutputReader(path string) outputReader {
	return func() (io.ReadCloser, error) { return os.Open(path) }
}

func readCapturedOutputLimited(open outputReader, maxBytes int64) (string, error) {
	reader, err := open()
	if err != nil {
		return "", err
	}
	defer func() { _ = reader.Close() }()
	return readOutputLimited(reader, maxBytes)
}

func readOutputLimited(reader io.Reader, maxBytes int64) (string, error) {
	if maxBytes > 0 {
		reader = io.LimitReader(reader, maxBytes+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return "", err
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return "", fmt.Errorf("%w %d", ErrOutputLogExceedsFullReadLimit, maxBytes)
	}
	return string(data), nil
}
