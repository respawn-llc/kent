package shell

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"core/server/tools"
	"core/shared/textutil"
)

const (
	defaultLimit                       = 16_000
	headTailSize                       = 1000
	previewEdgeBytes                   = headTailSize + utf8.UTFMax - 1
	truncationBannerTemplate           = "\n\n...[Omitted %d bytes]...\n\n"
	existingWorkingDirectoryHint       = "Please select an existing working directory"
	missingWorkingDirectoryReason      = "does not exist, so the shell command was not executed."
	nonDirectoryWorkingDirectoryReason = "is not a directory, so the shell command was not executed."
	canceledByUserMessage              = "Canceled by user"
)

func marshalNoHTMLEscape(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// ErrorResult returns a shell failure with plaintext model-facing output.
func ErrorResult(c tools.Call, message string) tools.Result {
	// Encoding a string into the in-memory buffer cannot fail.
	body, _ := marshalNoHTMLEscape(message)
	return tools.Result{
		CallID: c.ID, Name: c.Name, Output: body, IsError: true,
		Summary: textutil.OptionalExactString(message),
	}
}

func formatToolCallError(toolName string, err error) string {
	if err == nil {
		return fmt.Sprintf("%s failed", toolName)
	}
	return formatToolCallErrorDecoration(toolName, formatToolCallErrorBase(err))
}

func formatToolCallErrorBase(err error) string {
	if errors.Is(err, context.Canceled) {
		return cancellationMessage(err)
	}
	return err.Error()
}

func formatToolCallErrorDecoration(toolName string, message string) string {
	return fmt.Sprintf("%s failed: %s", toolName, message)
}

func formatMissingWorkingDirectoryError(path string) string {
	return strings.Join([]string{path, missingWorkingDirectoryReason, existingWorkingDirectoryHint}, " ")
}

func formatNonDirectoryWorkingDirectoryError(path string) string {
	return strings.Join([]string{path, nonDirectoryWorkingDirectoryReason, existingWorkingDirectoryHint}, " ")
}

func cancellationMessage(err error) string {
	var pollErr *PollingCanceledError
	if errors.As(err, &pollErr) {
		return pollErr.Error()
	}
	return canceledByUserMessage
}

func truncateWithTemplate(s string, maxLen int, bannerTemplate string) (string, bool, int) {
	if strings.TrimSpace(s) == "" {
		return "", false, 0
	}
	if len(s) <= maxLen {
		return s, false, 0
	}
	preview, removed := truncatedOutput(s, s, len(s), maxLen, bannerTemplate)
	return preview, true, removed
}

// Use the same byte budget for in-memory and streamed previews. Both
// windows include enough neighboring bytes to recognize a split rune.
func truncatedOutput(prefix, suffix string, total, maxLen int, bannerTemplate string) (string, int) {
	head, tail := truncationSegmentLengths(total, maxLen)
	end, _ := outputRuneBounds(prefix, head)
	_, start := outputRuneBounds(suffix, len(suffix)-tail)
	removed := total - end - (len(suffix) - start)
	return prefix[:end] + fmt.Sprintf(bannerTemplate, removed) + suffix[start:], removed
}

// Only move a cut inside a complete UTF-8 sequence. Leave invalid raw
// bytes alone, including isolated continuation bytes.
func outputRuneBounds(s string, cut int) (int, int) {
	if cut == len(s) || utf8.RuneStart(s[cut]) {
		return cut, cut
	}
	for i := cut - 1; i >= max(0, cut-utf8.UTFMax+1); i-- {
		if !utf8.RuneStart(s[i]) {
			continue
		}
		_, width := utf8.DecodeRuneInString(s[i:])
		if i+width > cut {
			return i, i + width
		}
		break
	}
	return cut, cut
}

func truncateOutputTail(s string, maxLen int) (string, bool) {
	if len(s) <= maxLen {
		return s, false
	}
	_, start := outputRuneBounds(s, len(s)-maxLen)
	return s[start:], true
}

func truncationSegmentLengths(total int, maxLen int) (int, int) {
	if total <= 1 {
		return total, 0
	}
	preserve := min(total-1, headTailSize*2)
	if maxLen > 0 {
		preserve = min(preserve, maxLen)
	}
	return preserve / 2, preserve - preserve/2
}
