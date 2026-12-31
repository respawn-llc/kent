package shell

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"time"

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
	return strings.TrimSpace(o.Content()) != ""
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
	if completion.source == completionOutputFallback && path != "" && mode != BackgroundOutputConcise {
		preview, truncated, err := readCapturedBackgroundSummary(fileOutputReader(path), maxChars, mode, !evt.Snapshot.RawOutput)
		if err != nil {
			warning, warningErr := postprocess.NewWarning(fmt.Sprintf("failed to read output preview: %v", err))
			if warningErr != nil {
				return backgroundNoticeOutput{}, warningErr
			}
			output.visible.warning = postprocess.MergeWarnings(output.visible.warning, warning)
		} else {
			output.visible.command = limitModelVisibleFallbackOutput(preview, evt.Snapshot.RawOutput)
			output.truncated = output.truncated || truncated
			if truncated && output.previewRemoved == 0 {
				output.previewRemoved = 1
			}
		}
	}
	if mode == BackgroundOutputConcise {
		return output, nil
	}
	command := output.visible.command
	if strings.TrimSpace(command) == "" {
		return output, nil
	}
	if mode == BackgroundOutputVerbose {
		output.inlinePreview = &backgroundInlinePreview{text: strings.TrimSpace(command)}
		return output, nil
	}
	preview, truncated, _ := truncateWithTemplate(strings.TrimSpace(command), maxChars, truncationBannerTemplate)
	output.inlinePreview = &backgroundInlinePreview{text: preview}
	output.truncated = output.truncated || truncated
	if truncated && output.previewRemoved == 0 {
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

func readCapturedBackgroundSummary(open outputReader, maxChars int, mode BackgroundOutputMode, sanitize bool) (string, bool, error) {
	reader, err := open()
	if err != nil {
		return "", false, err
	}
	defer reader.Close()
	if maxChars <= 0 {
		maxChars = defaultOutputTokenCap * 4
	}
	builder := backgroundPreviewBuilder{maxChars: maxChars, mode: mode}
	if sanitize {
		err = postprocess.CopySanitizedOutput(&builder, reader)
	} else {
		_, err = io.Copy(&builder, reader)
	}
	if err != nil {
		return "", false, err
	}
	return builder.Preview(), builder.Truncated(), nil
}

type backgroundPreviewBuilder struct {
	maxChars          int
	mode              BackgroundOutputMode
	totalBytes        int
	hasVisibleContent bool
	full              []byte
	tail              []byte
}

func (b *backgroundPreviewBuilder) Write(data []byte) (int, error) {
	if !b.hasVisibleContent && len(bytes.TrimSpace(data)) > 0 {
		b.hasVisibleContent = true
	}
	b.totalBytes += len(data)
	if b.mode == BackgroundOutputVerbose {
		b.full = append(b.full, data...)
		return len(data), nil
	}
	b.full = append(b.full, data[:min(len(data), b.maxChars-len(b.full))]...)
	if len(data) >= headTailSize {
		b.tail = append(b.tail[:0], data[len(data)-headTailSize:]...)
	} else {
		if extra := len(b.tail) + len(data) - headTailSize; extra > 0 {
			b.tail = b.tail[:copy(b.tail, b.tail[extra:])]
		}
		b.tail = append(b.tail, data...)
	}
	return len(data), nil
}

func (b *backgroundPreviewBuilder) Preview() string {
	if b.mode == BackgroundOutputConcise {
		return ""
	}
	if !b.hasVisibleContent {
		return ""
	}
	if !b.Truncated() {
		return string(b.full)
	}
	headLen, tailLen := truncationSegmentLengths(b.totalBytes, b.maxChars)
	removed := b.totalBytes - headLen - tailLen
	head := string(b.full[:headLen])
	tail := string(b.tail[len(b.tail)-tailLen:])
	return fmt.Sprintf("%s%s%s", head, fmt.Sprintf(truncationBannerTemplate, removed), tail)
}

func (b *backgroundPreviewBuilder) Truncated() bool {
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
	output := presentation.output.Content()
	if opts.hideCommandOutput {
		output = ""
		if warning := presentation.output.Warning(); warning != nil {
			output = warning.Text()
		}
	}
	hasOutput := presentation.output.HasVisibleContent()
	if opts.hideCommandOutput && presentation.output.HasCommandContent() {
		hasOutput = true
	}
	showOutputPath := presentation.truncated && hasOutput
	if opts.hideCommandOutput && presentation.output.HasCommandContent() {
		showOutputPath = true
	}

	sections := make([]string, 0, 3)
	if opts.includePollMetadata {
		sections = appendPollMetadata(sections, presentation)
	}
	if !hasOutput {
		sections = append(sections, fmt.Sprintf("Shell %s exited with code %d and no output", presentation.sessionID, presentation.exitCode))
		return strings.Join(sections, "\n")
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
	output := presentation.output.Content()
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
		if output == "" {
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
