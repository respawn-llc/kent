package shell

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"core/server/tools/shell/postprocess"
)

const noOutputText = "No output"

type execPresentationKind uint8

const (
	execPresentationRunning execPresentationKind = iota
	execPresentationForegroundCompleted
	execPresentationBackgroundCompleted
)

type visibleShellOutput struct {
	command string
	warning postprocess.Warning
}

func newVisibleShellOutput(command string, warning postprocess.Warning) visibleShellOutput {
	return visibleShellOutput{command: command, warning: warning}
}

func (o visibleShellOutput) Content() string {
	sections := make([]string, 0, 2)
	if o.warning != nil {
		sections = append(sections, o.warning.Text())
	}
	if text := strings.TrimSpace(o.command); text != "" {
		sections = append(sections, text)
	}
	return strings.Join(sections, "\n")
}

func (o visibleShellOutput) HasVisibleContent() bool {
	return o.warning != nil || o.HasCommandContent()
}

func (o visibleShellOutput) HasCommandContent() bool {
	return strings.TrimSpace(o.command) != ""
}

func (o visibleShellOutput) Warning() postprocess.Warning {
	return o.warning
}

type execPresentation struct {
	kind              execPresentationKind
	sessionID         string
	wallTime          time.Duration
	outputPath        string
	output            visibleShellOutput
	exitCode          int
	truncated         bool
	backgrounded      bool
	movedToBackground bool
}

func projectExecResult(result ExecResult) execPresentation {
	presentation := execPresentation{
		sessionID:         strings.TrimSpace(result.SessionID),
		wallTime:          result.WallTime,
		outputPath:        strings.TrimSpace(result.OutputPath),
		output:            newVisibleShellOutput(result.Output, result.Warning),
		backgrounded:      result.Backgrounded,
		movedToBackground: result.MovedToBackground,
		truncated:         result.Truncated,
	}
	if result.ExitCode == nil {
		presentation.kind = execPresentationRunning
		return presentation
	}
	presentation.exitCode = *result.ExitCode
	if result.Backgrounded {
		presentation.kind = execPresentationBackgroundCompleted
		return presentation
	}
	presentation.kind = execPresentationForegroundCompleted
	return presentation
}

func NormalizeBackgroundOutputMode(raw string) BackgroundOutputMode {
	switch BackgroundOutputMode(strings.ToLower(strings.TrimSpace(raw))) {
	case BackgroundOutputVerbose:
		return BackgroundOutputVerbose
	case BackgroundOutputConcise:
		return BackgroundOutputConcise
	default:
		return BackgroundOutputDefault
	}
}

type InvalidBackgroundEventError struct {
	EventType EventType
	ProcessID string
	State     string
}

func (e *InvalidBackgroundEventError) Error() string {
	return fmt.Sprintf("terminal background event %q for process %q in state %q is missing completion output", e.EventType, e.ProcessID, e.State)
}

type backgroundInlinePreview struct {
	text string
}

type backgroundNoticeOutput struct {
	visible        visibleShellOutput
	inlinePreview  *backgroundInlinePreview
	truncated      bool
	previewRemoved int
}

func (s BackgroundNoticeSummary) RuntimePreview() (string, int) {
	if s.output.inlinePreview == nil {
		return "", s.output.previewRemoved
	}
	return s.output.inlinePreview.text, s.output.previewRemoved
}

func SummarizeBackgroundEvent(evt Event, opts BackgroundNoticeOptions) (BackgroundNoticeSummary, error) {
	if (evt.Type == EventCompleted || evt.Type == EventKilled) && evt.completion == nil {
		return BackgroundNoticeSummary{}, &InvalidBackgroundEventError{
			EventType: evt.Type,
			ProcessID: evt.Snapshot.ID,
			State:     evt.Snapshot.State,
		}
	}
	maxChars := opts.MaxChars
	if maxChars <= 0 {
		maxChars = defaultOutputTokenCap * 4
	}
	mode := effectiveBackgroundOutputMode(evt.Snapshot.ExitCode, opts.SuccessOutputMode)
	output, err := projectBackgroundNoticeOutput(evt, maxChars, mode)
	if err != nil {
		return BackgroundNoticeSummary{}, err
	}
	state := strings.TrimSpace(evt.Snapshot.State)
	if state == "" {
		state = strings.TrimSpace(string(evt.Type))
	}
	if state == "" {
		state = "completed"
	}
	var detail string
	if evt.Snapshot.ExitCode != nil {
		commandOutput := output.visible.command
		if output.inlinePreview != nil {
			commandOutput = output.inlinePreview.text
		}
		presentation := execPresentation{
			kind:       execPresentationBackgroundCompleted,
			sessionID:  strings.TrimSpace(evt.Snapshot.ID),
			outputPath: strings.TrimSpace(evt.Snapshot.LogPath),
			output:     newVisibleShellOutput(commandOutput, output.visible.Warning()),
			exitCode:   *evt.Snapshot.ExitCode,
			truncated:  output.truncated,
		}
		detail = renderCompletedShellResult(presentation, completedShellRenderOptions{
			hideCommandOutput: mode == BackgroundOutputConcise,
		})
	} else {
		sections := []string{fmt.Sprintf("Background shell %s %s.", evt.Snapshot.ID, state)}
		if warning := output.visible.Warning(); warning != nil {
			sections = append(sections, warning.Text())
		}
		if output.inlinePreview != nil {
			sections = append(sections, output.inlinePreview.text)
		}
		detail = strings.Join(sections, "\n")
	}
	summary := fmt.Sprintf("Background shell %s %s", evt.Snapshot.ID, state)
	if evt.Snapshot.ExitCode != nil {
		summary = fmt.Sprintf("%s (exit %d)", summary, *evt.Snapshot.ExitCode)
	}
	return BackgroundNoticeSummary{
		DetailText:    detail,
		CondensedText: summary,
		Truncated:     output.truncated,
		LogPath:       evt.Snapshot.LogPath,
		output:        output,
	}, nil
}

func effectiveBackgroundOutputMode(exitCode *int, successMode BackgroundOutputMode) BackgroundOutputMode {
	mode := NormalizeBackgroundOutputMode(string(successMode))
	if exitCode == nil {
		return BackgroundOutputDefault
	}
	if *exitCode == 0 {
		return mode
	}
	if mode == BackgroundOutputVerbose {
		return BackgroundOutputVerbose
	}
	return BackgroundOutputDefault
}

func projectBackgroundNoticeOutput(evt Event, maxChars int, mode BackgroundOutputMode) (backgroundNoticeOutput, error) {
	if evt.completion == nil {
		return backgroundNoticeOutput{}, nil
	}
	completion := evt.completion
	output := backgroundNoticeOutput{
		visible:        completion.output,
		truncated:      completion.removed > 0,
		previewRemoved: completion.removed,
	}
	path := strings.TrimSpace(evt.Snapshot.LogPath)
	requested := logPreviewOptions{maxChars: maxChars, mode: mode, raw: evt.Snapshot.RawOutput}
	fromLog := completion.preview.matches(requested, path)
	if !fromLog && completion.source == completionOutputFallback && path != "" && mode != BackgroundOutputConcise {
		preview, truncated, err := requested.read(fileOutputReader(path))
		if err != nil {
			warning, warningErr := mergePreviewReadWarning(output.visible.warning, err)
			if warningErr != nil {
				return backgroundNoticeOutput{}, warningErr
			}
			output.visible.warning = warning
		} else {
			// This read applied the requested limit to the complete log. A
			// different initial limit must not affect its banner or metadata.
			fromLog = true
			output.visible.command = preview
			output.truncated = truncated
			output.previewRemoved = 0
		}
	}
	command := strings.TrimSpace(output.visible.command)
	if command == "" {
		output.truncated = false
		output.previewRemoved = 0
		return output, nil
	}
	if mode == BackgroundOutputConcise {
		output.truncated = true
	} else {
		if !fromLog && mode != BackgroundOutputVerbose {
			preview, truncated, _ := truncateWithTemplate(command, maxChars, truncationBannerTemplate)
			command = preview
			output.truncated = output.truncated || truncated
		}
		output.inlinePreview = &backgroundInlinePreview{text: command}
	}
	if output.truncated && output.previewRemoved == 0 {
		output.previewRemoved = 1
	}
	return output, nil
}

func InvariantFailureBackgroundNotice(evt Event, cause error) BackgroundNoticeSummary {
	state := strings.TrimSpace(evt.Snapshot.State)
	if state == "" {
		state = strings.TrimSpace(string(evt.Type))
	}
	message := fmt.Sprintf("Background shell completion internal error: %v", cause)
	detail := []string{fmt.Sprintf("Background shell %s %s.", evt.Snapshot.ID, state)}
	if evt.Snapshot.ExitCode != nil {
		detail = append(detail, fmt.Sprintf("Exit code: %d", *evt.Snapshot.ExitCode))
	}
	detail = append(detail, message)
	summary := fmt.Sprintf("Background shell %s %s", evt.Snapshot.ID, state)
	if evt.Snapshot.ExitCode != nil {
		summary = fmt.Sprintf("%s (exit %d)", summary, *evt.Snapshot.ExitCode)
	}
	return BackgroundNoticeSummary{
		DetailText:    strings.Join(detail, "\n"),
		CondensedText: summary,
		LogPath:       evt.Snapshot.LogPath,
		output:        backgroundNoticeOutput{},
	}
}

type logPreviewOptions struct {
	maxChars int
	mode     BackgroundOutputMode
	raw      bool
	file     os.FileInfo
}

func defaultLogPreview(raw bool) logPreviewOptions {
	return logPreviewOptions{maxChars: defaultLimit, mode: BackgroundOutputDefault, raw: raw}
}

func (s processSnapshot) logPreview() logPreviewOptions {
	opts := defaultLogPreview(s.RawOutput)
	if s.filePath != nil {
		opts.file, _ = os.Stat(*s.filePath)
	}
	return opts
}

func (opts *logPreviewOptions) matches(requested logPreviewOptions, path string) bool {
	if opts == nil || opts.file == nil || path == "" || opts.maxChars != requested.maxChars ||
		opts.mode != requested.mode || opts.raw != requested.raw {
		return false
	}
	// A pending completion can be delivered later. Reopen the log on
	// change or failure so the notice reflects its content or read error.
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && os.SameFile(opts.file, info) &&
		opts.file.Size() == info.Size() && opts.file.ModTime().Equal(info.ModTime()) && opts.file.Mode() == info.Mode()
}

func (opts logPreviewOptions) read(open outputReader) (string, bool, error) {
	preview, truncated, err := readCapturedBackgroundSummary(open, opts.maxChars, opts.mode, !opts.raw)
	return limitModelVisibleFallbackOutput(preview, opts.raw), truncated, err
}

func mergePreviewReadWarning(existing postprocess.Warning, cause error) (postprocess.Warning, error) {
	return mergeOperationalWarning(existing, fmt.Sprintf("failed to read output preview: %v", logWarningCause(cause)))
}

func readCapturedBackgroundSummary(open outputReader, maxChars int, mode BackgroundOutputMode, sanitize bool) (string, bool, error) {
	reader, err := open()
	if err != nil {
		return "", false, err
	}
	defer reader.Close()
	builder := newBackgroundPreviewBuilder(maxChars, mode, sanitize)
	buf := make([]byte, 32*1024)
	for {
		n, readErr := reader.Read(buf)
		if n > 0 {
			builder.WriteRaw(buf[:n])
		}
		if readErr == nil {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			builder.Finish()
			return builder.Preview(), builder.Truncated(), nil
		}
		return "", false, readErr
	}
}

type outputPreviewBuilder struct {
	maxChars          int
	mode              BackgroundOutputMode
	sanitize          bool
	sanitizer         postprocess.OutputStreamSanitizer
	totalBytes        int
	hasVisibleContent bool
	partialSpace      []byte
	full              []byte
	tail              []byte
}

func newBackgroundPreviewBuilder(maxChars int, mode BackgroundOutputMode, sanitize bool) *outputPreviewBuilder {
	if maxChars <= 0 {
		maxChars = defaultOutputTokenCap * 4
	}
	mode = NormalizeBackgroundOutputMode(string(mode))
	return &outputPreviewBuilder{
		maxChars: maxChars,
		mode:     mode,
		sanitize: sanitize,
		full:     make([]byte, 0, min(maxChars, 4096)),
	}
}

func (b *outputPreviewBuilder) WriteRaw(chunk []byte) {
	if len(chunk) == 0 || b.mode == BackgroundOutputConcise {
		return
	}
	if b.sanitize {
		chunk = b.sanitizer.Chunk(chunk)
	}
	b.emitBytes(chunk)
}

func (b *outputPreviewBuilder) Finish() {
	if b.sanitize {
		b.emitBytes(b.sanitizer.Finish())
	}
}

// A raw read can split a Unicode space. Decide visibility on complete
// runes only, leaving the original bytes intact for both preview windows.
func (b *outputPreviewBuilder) checkVisible(data []byte) {
	if len(b.partialSpace) != 0 {
		for len(data) > 0 && !utf8.FullRune(b.partialSpace) {
			b.partialSpace = append(b.partialSpace, data[0])
			data = data[1:]
		}
		if !utf8.FullRune(b.partialSpace) {
			return
		}
		r, _ := utf8.DecodeRune(b.partialSpace)
		b.partialSpace = b.partialSpace[:0]
		if !unicode.IsSpace(r) {
			b.hasVisibleContent = true
			return
		}
	}
	if rest := bytes.TrimLeftFunc(data, unicode.IsSpace); len(rest) > 0 {
		if utf8.FullRune(rest) {
			b.hasVisibleContent = true
		} else {
			b.partialSpace = append(b.partialSpace[:0], rest...)
		}
	}
}

func (b *outputPreviewBuilder) emitBytes(data []byte) {
	if len(data) == 0 {
		return
	}
	if !b.hasVisibleContent {
		b.checkVisible(data)
	}
	b.totalBytes += len(data)
	if b.mode == BackgroundOutputVerbose {
		b.full = append(b.full, data...)
		return
	}
	// Even a tiny limit needs enough lookahead at the midpoint to
	// distinguish an incomplete character from invalid raw output.
	remaining := min(max(b.maxChars, 2*utf8.UTFMax)-len(b.full), len(data))
	b.full = append(b.full, data[:remaining]...)
	b.tail, _ = appendOutputTail(b.tail, data, previewEdgeBytes)
}

func (b *outputPreviewBuilder) Preview() string {
	if b.mode == BackgroundOutputConcise {
		return ""
	}
	if !b.hasVisibleContent && len(b.partialSpace) == 0 {
		return ""
	}
	if !b.Truncated() {
		return string(b.full)
	}
	prefix := string(b.full[:min(len(b.full), previewEdgeBytes)])
	preview, _ := truncatedOutput(prefix, string(b.tail), b.totalBytes, b.maxChars, truncationBannerTemplate)
	return preview
}

func (b *outputPreviewBuilder) Truncated() bool {
	return b.mode == BackgroundOutputDefault && b.totalBytes > b.maxChars
}

func formatExecResponse(result ExecResult) string {
	return renderExecPresentation(projectExecResult(result))
}

type completedShellRenderOptions struct {
	includePollMetadata bool
	hideCommandOutput   bool
}

func renderCompletedShellResult(presentation execPresentation, opts completedShellRenderOptions) string {
	sections := make([]string, 0, 3)
	if opts.includePollMetadata {
		sections = appendPollMetadata(sections, presentation)
	}
	if !presentation.output.HasVisibleContent() {
		sections = append(sections, fmt.Sprintf("Shell %s exited with code %d and no output", presentation.sessionID, presentation.exitCode))
		return strings.Join(sections, "\n")
	}

	showOutputPath := presentation.truncated
	var output string
	if opts.hideCommandOutput {
		showOutputPath = showOutputPath || presentation.output.HasCommandContent()
		if warning := presentation.output.Warning(); warning != nil {
			output = warning.Text()
		}
	} else {
		output = presentation.output.Content()
	}

	switch presentation.kind {
	case execPresentationForegroundCompleted:
		if presentation.exitCode == 0 {
			if showOutputPath {
				sections = append(sections, fmt.Sprintf("Shell %s output written to %s:\n%s", presentation.sessionID, presentation.outputPath, output))
			} else {
				sections = append(sections, output)
			}
		} else {
			sections = append(sections, formatCompletedOutputHeader(presentation, showOutputPath, opts.includePollMetadata))
			if output != "" {
				sections = append(sections, output)
			}
		}
	case execPresentationBackgroundCompleted:
		sections = append(sections, formatCompletedOutputHeader(presentation, showOutputPath, opts.includePollMetadata))
		if output != "" {
			sections = append(sections, output)
		}
	default:
		panic(fmt.Sprintf("unknown completed exec presentation kind %d", presentation.kind))
	}
	return strings.Join(sections, "\n")
}

func formatCompletedOutputHeader(presentation execPresentation, showOutputPath bool, pathAlreadyShown bool) string {
	if showOutputPath && !pathAlreadyShown && presentation.outputPath != "" {
		return fmt.Sprintf("Shell %s exited with code %d, output written to %s:", presentation.sessionID, presentation.exitCode, presentation.outputPath)
	}
	return fmt.Sprintf("Shell %s exited with code %d, output:", presentation.sessionID, presentation.exitCode)
}

func appendPollMetadata(sections []string, presentation execPresentation) []string {
	sections = append(sections, fmt.Sprintf("Wall time: %.4f seconds", presentation.wallTime.Seconds()))
	if presentation.outputPath != "" {
		sections = append(sections, fmt.Sprintf("Output file: %s", presentation.outputPath))
	}
	return sections
}

func renderExecPresentation(presentation execPresentation) string {
	switch presentation.kind {
	case execPresentationRunning:
		sections := make([]string, 0, 2)
		if presentation.movedToBackground {
			sections = append(sections, formatBackgroundTransitionLine(presentation.sessionID, presentation.wallTime))
			if presentation.outputPath != "" {
				sections = append(sections, fmt.Sprintf("Output file: %s", presentation.outputPath))
			}
			if warning := presentation.output.Warning(); warning != nil {
				sections = append(sections, warning.Text())
			}
			return strings.Join(sections, "\n")
		}
		if presentation.backgrounded {
			sections = appendPollMetadata(sections, presentation)
		}
		if presentation.sessionID != "" {
			sections = append(sections, fmt.Sprintf("Process running with session ID %s", presentation.sessionID))
		}
		if output := presentation.output.Content(); output == "" {
			sections = append(sections, noOutputText)
		} else {
			sections = append(sections, output)
		}
		return strings.Join(sections, "\n")
	case execPresentationForegroundCompleted:
		return renderCompletedShellResult(presentation, completedShellRenderOptions{})
	case execPresentationBackgroundCompleted:
		return renderCompletedShellResult(presentation, completedShellRenderOptions{includePollMetadata: true})
	default:
		panic(fmt.Sprintf("unknown exec presentation kind %d", presentation.kind))
	}
}

func formatToolError(warning postprocess.Warning, toolError string) string {
	sections := make([]string, 0, 2)
	if warning != nil {
		sections = append(sections, warning.Text())
	}
	if text := strings.TrimSpace(toolError); text != "" {
		sections = append(sections, text)
	}
	return strings.Join(sections, "\n")
}

func formatBackgroundTransitionLine(sessionID string, wallTime time.Duration) string {
	sessionID = strings.TrimSpace(sessionID)
	return fmt.Sprintf("Shell moved to background with ID %s after %.1fs", sessionID, wallTime.Seconds())
}
