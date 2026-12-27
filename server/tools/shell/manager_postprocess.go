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

// A burst can overflow pendingOutput between foreground drains. Only a
// finalized, complete capture may replace the collected bytes before hooks.
func (entry *processEntry) initialOutput(collected []byte, backgrounded bool) (string, error) {
	if backgrounded || entry.pendingOmitted == 0 {
		return string(collected), nil
	}
	if entry.logErr != nil {
		// The log failure itself is reported by applyPostprocessing.
		return string(collected), errors.New("foreground output was truncated before processing")
	}
	full, err := readCapturedOutputLimited(entry.capture.Open, maxFullLogPostprocessBytes)
	if err != nil {
		return string(collected), fmt.Errorf("foreground output was truncated before processing: %w", logWarningCause(err))
	}
	if int64(len(full)) != int64(len(collected))+entry.pendingOmitted {
		return string(collected), errors.New("foreground output was truncated and the log size changed")
	}
	return full, nil
}

func (m *Manager) applyPostprocessing(ctx context.Context, entry *processEntry, output string, exitCode *int, backgrounded bool, maxOutputChars int) (postprocess.Result, error) {
	if entry == nil || entry.postprocessor == nil {
		return postprocess.Result{}, errors.New("shell process has no captured postprocessor")
	}
	result, err := entry.postprocessor.Apply(ctx, postprocess.Request{
		ToolName:        toolspec.ToolExecCommand,
		CommandText:     entry.command,
		Workdir:         entry.workdir,
		OwnerSessionID:  entry.ownerSessionID,
		ExitCode:        textutil.Pointer(exitCode),
		Raw:             entry.raw,
		Output:          output,
		MaxDisplayChars: maxOutputChars,
		Backgrounded:    backgrounded,
	})
	if exitCode != nil {
		var warningErr error
		result.Warning, warningErr = entry.mergeLogWarning(result.Warning)
		if warningErr != nil {
			return result, errors.Join(err, warningErr)
		}
	}
	return result, err
}

func (entry *processEntry) mergeLogWarning(existing postprocess.Warning) (postprocess.Warning, error) {
	entry.mu.Lock()
	cause := entry.logErr
	entry.mu.Unlock()
	if cause == nil {
		return existing, nil
	}
	return mergeOperationalWarning(existing, fmt.Sprintf("shell output log may be incomplete: %v", logWarningCause(cause)))
}

// Paths are published separately, according to the output policy.
func logWarningCause(cause error) error {
	if fileError, ok := errors.AsType[*os.PathError](cause); ok {
		return fileError.Err
	}
	return cause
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
	oversized := func() error { return fmt.Errorf("%w %d", ErrOutputLogExceedsFullReadLimit, maxBytes) }
	var output strings.Builder
	var source io.Reader = reader
	bufferSize := 32 * 1024
	if maxBytes > 0 {
		// Captures and completion artifacts open at the beginning of a
		// finalized log. Skip the full read when only a preview will fit.
		if file, ok := reader.(*os.File); ok {
			if info, err := file.Stat(); err == nil && info.Mode().IsRegular() {
				if info.Size() > maxBytes {
					return "", oversized()
				}
				output.Grow(int(info.Size()))
				bufferSize = min(bufferSize, max(512, int(info.Size())))
			}
		}
		// Enforce the limit on the bytes read even if the file grows.
		source = io.LimitReader(reader, maxBytes+1)
	}
	n, err := io.CopyBuffer(&output, source, make([]byte, bufferSize))
	if err != nil {
		return "", err
	}
	if maxBytes > 0 && n > maxBytes {
		return "", oversized()
	}
	return output.String(), nil
}
