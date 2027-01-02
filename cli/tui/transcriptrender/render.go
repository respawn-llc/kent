package transcriptrender

import (
	"fmt"
	"path/filepath"
	"strings"

	"core/cli/internal/pathdisplay"
	"core/shared/clientui"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/textutil"
	"core/shared/transcriptmodel"

	"github.com/charmbracelet/lipgloss"
	"github.com/rivo/uniseg"
)

const (
	backgroundedShellStatus = "backgrounded"
	BackgroundedShellSuffix = "· " + backgroundedShellStatus
	reviewerFeedbackGlyph   = "§"
	reviewerErrorGlyph      = "!"
	reasoningOmissionText   = "Conversation was switched to another provider/model - reasoning was lost, degrading output quality"
)

func RenderCommittedRow(row *transcriptpb.CommittedRow, width int, themeName string, mode Mode) Row {
	return RenderCommittedRowWithLinkPresentation(
		row,
		width,
		themeName,
		mode,
		MarkdownLinkLabelOnly,
	)
}

func RenderCommittedRowWithLinkPresentation(
	row *transcriptpb.CommittedRow,
	width int,
	themeName string,
	mode Mode,
	linkPresentation MarkdownLinkPresentation,
) Row {
	if !linkPresentation.Valid() {
		panic(fmt.Sprintf("render committed row with invalid Markdown link presentation %d", linkPresentation))
	}
	var syntax *syntaxProjector
	if row.GetTool() != nil || row.GetToolCall() != nil {
		configured := newSyntaxProjector(themeName)
		syntax = &configured
	}
	return renderCommittedRow(row, width, mode, syntax, linkPresentation)
}

func renderCommittedRow(
	row *transcriptpb.CommittedRow,
	width int,
	mode Mode,
	syntax *syntaxProjector,
	linkPresentation MarkdownLinkPresentation,
) Row {
	switch row.GetRow().(type) {
	case *transcriptpb.CommittedRow_User:
		return Row{
			Group: GroupUser,
			Lines: renderUserAssistantTextBlock(
				StyleRoleUser,
				row.GetUser().Text,
				width,
				mode,
				linkPresentation,
			),
		}
	case *transcriptpb.CommittedRow_Assistant:
		return Row{
			Group: GroupAssistant,
			Lines: renderUserAssistantTextBlock(
				StyleRoleAssistant,
				row.GetAssistant().Text,
				width,
				mode,
				linkPresentation,
			),
		}
	case *transcriptpb.CommittedRow_Tool:
		return Row{
			Group: GroupTool,
			Lines: renderToolRowWithLinkPresentation(
				row.GetTool(),
				width,
				mode,
				syntax,
				linkPresentation,
			),
		}
	case *transcriptpb.CommittedRow_ToolCall:
		return Row{Group: GroupTool, Lines: pendingToolLines(row.GetToolCall(), width, syntax, nil)}
	case *transcriptpb.CommittedRow_ReasoningTrace:
		if mode != ModeDetailCollapsed && mode != ModeDetailExpanded {
			return Row{Group: GroupReasoningTrace}
		}
		text := row.GetReasoningTrace().CompactText
		if mode == ModeDetailExpanded {
			text = row.GetReasoningTrace().Text
		}
		return Row{
			Group: GroupReasoningTrace,
			Lines: renderTextBlock(StyleRoleNoticeForegroundFaint, text, width, mode),
		}
	case *transcriptpb.CommittedRow_Notice:
		notice := row.GetNotice()
		thinkingUpdate := notice.Reason == transcriptpb.NoticeReason_NOTICE_REASON_THINKING_UPDATE
		if thinkingUpdate {
			if mode != ModeDetailCollapsed && mode != ModeDetailExpanded {
				return Row{Group: GroupNotice}
			}
			mode = ModeDetailCollapsed
		}
		role, text := noticeRoleAndText(row.GetNotice(), row.Visibility, mode)
		meta := toolMeta{}
		if role == StyleRoleToolShell {
			meta.RenderHint = &transcript.ToolRenderHint{Kind: transcript.ToolRenderKindPlain}
		}
		if noticeUsesConfigurationSymbol(row.GetNotice()) {
			symbol := ConfigurationSymbol
			meta.SymbolText = &symbol
		}
		if row.GetNotice().GetMessageType() == transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_IDLE_RESUME_REMINDER {
			symbol := "↻"
			meta.SymbolText = &symbol
		}
		group := GroupNotice
		if row.GetNotice().MessageType != nil && *row.GetNotice().MessageType == transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_BACKGROUND_NOTICE {
			symbolRole := StyleRoleNoticePrimary
			meta.SymbolStyleRole = &symbolRole
			group = GroupTool
		}
		options := textBlockOptions{}
		if thinkingUpdate {
			options.forceFull = true
		}
		if notice := row.GetNotice(); notice.Severity == transcriptpb.NoticeSeverity_NOTICE_SEVERITY_ERROR ||
			notice.Severity == transcriptpb.NoticeSeverity_NOTICE_SEVERITY_WARNING {
			options.forceFull = true
		}
		if row.GetNotice().Reason == transcriptpb.NoticeReason_NOTICE_REASON_PROVIDER_MODEL_MISMATCH ||
			row.GetNotice().Reason == transcriptpb.NoticeReason_NOTICE_REASON_CONNECTION_FALLBACK {
			options.forceFull = true
		}
		if isReviewerNotice(row.GetNotice()) {
			options.compactEllipsis = compactEllipsisNever
		}
		format := textBlockPlain
		if noticeUsesMarkdown(notice) {
			format = textBlockMarkdown
		} else if notice.Reason == transcriptpb.NoticeReason_NOTICE_REASON_PRESERVED_INSTRUCTIONS {
			format = textBlockVerbatim
		}
		return Row{
			Group: group,
			Lines: renderFormattedTextBlock(role, text, "", width, mode, meta, options, linkPresentation, format),
		}
	case *transcriptpb.CommittedRow_ReviewerFeedback:
		text := fmt.Sprintf("%d suggestions", row.GetReviewerFeedback().SuggestionCount)
		if mode == ModeOngoing || mode == ModeOngoingFull || mode == ModeDetailExpanded {
			text = reviewerFeedbackText(row.GetReviewerFeedback().Suggestions)
		}
		return Row{Group: GroupReviewerFeedback, Lines: renderMarkdownTextBlock(StyleRoleNoticeReviewer, text, width, mode, toolMeta{}, textBlockOptions{}, linkPresentation)}
	case *transcriptpb.CommittedRow_ReviewerError:
		errorRow := row.GetReviewerError()
		detail := errorRow.Detail
		switch failure := errorRow.ProviderFailure.(type) {
		case *transcriptpb.ReviewerErrorRow_ProviderRefusal:
			detail = providerRefusalDiagnosticText(failure.ProviderRefusal, detail)
		case *transcriptpb.ReviewerErrorRow_ConnectionsUnavailable:
			detail = connectionsUnavailableText(failure.ConnectionsUnavailable)
		}
		detail = strings.ReplaceAll(safeTranscriptText(detail), "\r\n", "\n")
		firstLine, _, _ := strings.Cut(detail, "\n")
		summary := "Supervisor failed: " + firstLine
		lines := textLines(StyleRoleWarning, []string{summary}, toolMeta{}, mode)
		if mode == ModeDetailExpanded {
			lines = append(
				lines,
				textLines(
					StyleRoleWarning,
					wrapLines(detail, contentWidth(StyleRoleWarning, width)),
					toolMeta{},
					mode,
				)...,
			)
		}
		return Row{
			Group: GroupReviewerError,
			Lines: attachPrefixWithTree(StyleRoleWarning, lines, width, mode, toolMeta{}),
		}
	default:
		return Row{Group: GroupNotice, Lines: renderTextBlock(StyleRoleNotice, "unknown transcript row", width, mode)}
	}
}

func reviewerFeedbackText(suggestions []string) string {
	var text strings.Builder
	text.WriteString("Supervisor suggested:")
	for index, suggestion := range suggestions {
		fmt.Fprintf(&text, "\n%d. %s", index+1, strings.TrimSpace(suggestion))
	}
	return text.String()
}

func optionalString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func renderTextBlock(role StyleRole, text string, width int, mode Mode) []Line {
	return renderTextBlockWithInlineMeta(role, text, "", width, mode, toolMeta{})
}

func renderUserAssistantTextBlock(
	role StyleRole,
	text string,
	width int,
	mode Mode,
	linkPresentation MarkdownLinkPresentation,
) []Line {
	text = safeTranscriptText(text)
	text = strings.TrimRight(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if text == "" {
		text = labelForRole(role)
	}
	if mode == ModeOngoingStable {
		return attachPrefixWithMeta(
			role,
			RenderMarkdownStableLinesWithLinkPresentation(
				role,
				text,
				contentWidth(role, width),
				linkPresentation,
			),
			width,
			false,
			mode,
			toolMeta{},
		)
	}
	return attachPrefixWithMeta(
		role,
		RenderMarkdownLinesWithLinkPresentation(
			role,
			text,
			contentWidth(role, width),
			linkPresentation,
		),
		width,
		false,
		mode,
		toolMeta{},
	)
}

func renderTextBlockWithInlineMeta(role StyleRole, text string, inlineMeta string, width int, mode Mode, meta toolMeta) []Line {
	return renderTextBlockWithOptions(role, text, inlineMeta, width, mode, meta, textBlockOptions{})
}

type textBlockOptions struct {
	compactEllipsis compactEllipsisPolicy
	forceFull       bool
}

type compactEllipsisPolicy uint8

const (
	compactEllipsisWhenMultiline compactEllipsisPolicy = iota
	compactEllipsisNever
)

type textBlockFormat uint8

const (
	textBlockPlain textBlockFormat = iota
	textBlockVerbatim
	textBlockMarkdown
)

type textBlockLayout uint8

const (
	textBlockLayoutCompact textBlockLayout = iota
	textBlockLayoutFull
)

func renderTextBlockWithOptions(
	role StyleRole,
	text string,
	inlineMeta string,
	width int,
	mode Mode,
	meta toolMeta,
	options textBlockOptions,
) []Line {
	return renderFormattedTextBlock(
		role,
		text,
		inlineMeta,
		width,
		mode,
		meta,
		options,
		MarkdownLinkLabelOnly,
		textBlockPlain,
	)
}

func renderMarkdownTextBlock(
	role StyleRole,
	text string,
	width int,
	mode Mode,
	meta toolMeta,
	options textBlockOptions,
	linkPresentation MarkdownLinkPresentation,
) []Line {
	return renderFormattedTextBlock(role, text, "", width, mode, meta, options, linkPresentation, textBlockMarkdown)
}

func renderFormattedTextBlock(
	role StyleRole,
	text string,
	inlineMeta string,
	width int,
	mode Mode,
	meta toolMeta,
	options textBlockOptions,
	linkPresentation MarkdownLinkPresentation,
	format textBlockFormat,
) []Line {
	text = safeTranscriptText(text)
	inlineMeta = strings.TrimSpace(safeTranscriptText(inlineMeta))
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if format != textBlockVerbatim {
		text = strings.TrimRight(text, "\n")
	}
	if text == "" {
		text = labelForRole(role)
	}
	if !options.forceFull && modeUsesCompactTextBlock(mode) {
		first := firstDisplayLine(text)
		return attachPrefixWithFirstLineMeta(
			role,
			formattedTextLines(role, first, width, mode, meta, format, textBlockLayoutCompact, linkPresentation),
			width,
			options.compactEllipsis == compactEllipsisWhenMultiline && len(strings.Split(text, "\n")) > 1,
			inlineMeta,
			mode,
			meta,
		)
	}
	return attachPrefixWithMeta(
		role,
		formattedTextLines(role, text, width, mode, meta, format, textBlockLayoutFull, linkPresentation),
		width,
		false,
		mode,
		meta,
	)
}

func formattedTextLines(
	role StyleRole,
	text string,
	width int,
	mode Mode,
	meta toolMeta,
	format textBlockFormat,
	layout textBlockLayout,
	linkPresentation MarkdownLinkPresentation,
) []Line {
	switch format {
	case textBlockMarkdown:
		return RenderMarkdownLinesWithLinkPresentation(
			role,
			text,
			contentWidth(role, width),
			linkPresentation,
		)
	case textBlockPlain, textBlockVerbatim:
		switch layout {
		case textBlockLayoutCompact:
			return textLines(role, []string{text}, meta, mode)
		case textBlockLayoutFull:
			return textLines(role, wrapLines(text, contentWidth(role, width)), meta, mode)
		default:
			panic(fmt.Sprintf("render plain text block with invalid layout %d", layout))
		}
	default:
		panic(fmt.Sprintf("render text block with invalid format %d", format))
	}
}

func renderBackgroundedShell(command string, width int, mode Mode) Line {
	if width <= 0 {
		return Line{}
	}
	command = safeTranscriptText(command)
	inlineMeta := backgroundedShellStatus
	if modeShowsShellContinuationMetadata(mode) {
		if continuation, ok := shellCommandContinuationMetadata(command); ok {
			inlineMeta = joinToolInlineMetadata(continuation, inlineMeta)
		}
	}
	command = strings.TrimSpace(firstDisplayLine(command))
	symbol := SemanticSpan("$", StyleRoleToolShellSecondary)
	fixed := []Span{
		SemanticSpan("  ", StyleRoleToolShell, SpanAttributeFaint),
		SemanticSpan("· "+inlineMeta, StyleRoleNoticeForegroundFaint, SpanAttributeFaint),
	}
	fixedWidth := lipgloss.Width(symbol.Text) + spansWidth(fixed)
	if command == "" || width <= fixedWidth {
		return TruncateLine(Line{LeadingSymbol: &symbol, Spans: fixed}, width, false)
	}

	commandWidth := width - fixedWidth - 1
	commandLine := TruncateLine(Line{Spans: []Span{
		SemanticSpan(command, StyleRoleToolShell, SpanAttributeFaint),
	}}, commandWidth, false)
	spans := []Span{SemanticSpan(" ", StyleRoleToolShell, SpanAttributeFaint)}
	spans = append(spans, commandLine.Spans...)
	spans = append(spans, fixed...)
	return Line{LeadingSymbol: &symbol, Spans: spans}
}

func spansWidth(spans []Span) int {
	width := 0
	for _, span := range spans {
		width += lipgloss.Width(span.Text)
	}
	return width
}

func textLines(role StyleRole, lines []string, meta toolMeta, mode Mode) []Line {
	if len(lines) == 0 {
		return []Line{{Spans: []Span{contentRoleSpan("", role, mode)}}}
	}
	out := make([]Line, 0, len(lines))
	for _, line := range lines {
		if role == StyleRoleToolShell {
			out = append(out, Line{Spans: shellInputSpans(line, meta, mode)})
			continue
		}
		out = append(out, Line{Spans: []Span{contentRoleSpan(line, role, mode)}})
	}
	return out
}

func attachPrefixWithMeta(role StyleRole, lines []Line, width int, forceEllipsis bool, mode Mode, meta toolMeta) []Line {
	return attachPrefixWithFirstLineMeta(role, lines, width, forceEllipsis, "", mode, meta)
}

func attachPrefixWithFirstLineMeta(role StyleRole, lines []Line, width int, forceEllipsis bool, firstLineMeta string, mode Mode, meta toolMeta) []Line {
	return attachPrefixWithFirstLineMetaAndContinuation(
		role,
		lines,
		width,
		forceEllipsis,
		firstLineMeta,
		mode,
		meta,
		continuationForMode,
	)
}

type continuationLayout uint8

const (
	continuationForMode continuationLayout = iota
	continuationTree
)

func attachPrefixWithTree(role StyleRole, lines []Line, width int, mode Mode, meta toolMeta) []Line {
	return attachPrefixWithFirstLineMetaAndContinuation(
		role,
		lines,
		width,
		false,
		"",
		mode,
		meta,
		continuationTree,
	)
}

func attachPrefixWithFirstLineMetaAndContinuation(
	role StyleRole,
	lines []Line,
	width int,
	forceEllipsis bool,
	firstLineMeta string,
	mode Mode,
	meta toolMeta,
	continuation continuationLayout,
) []Line {
	if len(lines) == 0 {
		lines = []Line{{Spans: []Span{SemanticSpan("", role)}}}
	}
	firstLineMeta = strings.TrimSpace(safeTranscriptText(firstLineMeta))
	symbolText := roleSymbolText(role, meta)
	prefixWidth := lipgloss.Width(symbolText + " ")
	bodyWidth := max(1, width-prefixWidth)
	out := make([]Line, 0, len(lines))
	lastIndex := len(lines) - 1
	for idx, line := range lines {
		command := strings.TrimSpace(line.Plain())
		inlineMeta := ""
		spans := line.Spans
		if idx == 0 && firstLineMeta != "" {
			inlineMeta = firstLineMeta
			spans = inlineMetaCommandSpans(spans, role)
		}
		if inlineMeta != "" {
			if modeUsesOngoingContinuationPrefix(mode) {
				spans = ongoingInlineMetaSpans(spans, inlineMeta, bodyWidth, role)
			} else {
				gap := bodyWidth - lipgloss.Width(command) - lipgloss.Width(inlineMeta)
				if gap < 1 {
					gap = 1
				}
				spans = append(spans, contentRoleSpan(strings.Repeat(" ", gap), role, mode))
				spans = append(spans, SemanticSpan(inlineMeta, StyleRoleNotice, SpanAttributeFaint))
			}
		}
		if idx == 0 {
			symbolRole := roleSymbolStyleRole(role, meta)
			symbol := SemanticSpan(symbolText, symbolRole)
			if (mode != ModeDetailExpanded || roleAlwaysFaint(symbolRole)) && roleSymbolFaint(role, symbolRole) {
				symbol.Style = symbol.Style.With(SpanAttributeFaint)
			}
			spans = append([]Span{contentRoleSpan(" ", role, mode)}, spans...)
			line = Line{LeadingSymbol: &symbol, Spans: spans, Background: line.Background}
		} else {
			spans = append(continuationPrefix(mode, prefixWidth, idx == lastIndex, continuation), spans...)
			line = Line{Spans: spans, Background: line.Background}
		}
		if forceEllipsis || (mode != ModeOngoingStable && lipgloss.Width(line.Plain()) > max(1, width)) {
			line = TruncateLine(line, max(1, width), forceEllipsis)
		}
		out = append(out, line)
	}
	return out
}

func ongoingInlineMetaSpans(command []Span, inlineMeta string, bodyWidth int, role StyleRole) []Span {
	separator := SemanticSpan("  · ", StyleRoleNotice, SpanAttributeFaint)
	meta := SemanticSpan(inlineMeta, StyleRoleNotice, SpanAttributeFaint)
	suffix := []Span{separator, meta}
	if role == StyleRoleToolPatch {
		remaining := bodyWidth - spansWidth(command)
		if remaining <= spansWidth([]Span{separator}) {
			return TruncateLine(Line{Spans: command}, max(1, bodyWidth), false).Spans
		}
		return append(command, TruncateLine(Line{Spans: suffix}, remaining, false).Spans...)
	}
	suffixWidth := spansWidth(suffix)
	if suffixWidth >= bodyWidth {
		return TruncateLine(Line{Spans: suffix}, max(1, bodyWidth), false).Spans
	}
	commandWidth := bodyWidth - suffixWidth
	command = TruncateLine(Line{Spans: command}, commandWidth, false).Spans
	return append(command, suffix...)
}

func continuationPrefix(mode Mode, prefixWidth int, isLast bool, layout continuationLayout) []Span {
	switch layout {
	case continuationForMode:
		if mode == ModeOngoingStable {
			return nil
		}
		if modeUsesOngoingContinuationPrefix(mode) {
			return []Span{SemanticSpan(strings.Repeat(" ", max(0, prefixWidth)), StyleRoleNotice, SpanAttributeFaint)}
		}
	case continuationTree:
	default:
		panic(fmt.Sprintf("render transcript continuation with invalid layout %d", layout))
	}
	// Detail continuations form a real tree: middle lines use the vertical "│"
	// guide, the last continuation line of the entry closes the tree with "└".
	guide := DetailContinuationGuide
	if isLast {
		guide = DetailContinuationClosingGuide
	}
	return []Span{
		SemanticSpan(guide, StyleRoleNotice, SpanAttributeFaint),
		SemanticSpan(strings.Repeat(" ", max(0, prefixWidth-1)), StyleRoleNotice, SpanAttributeFaint),
	}
}

func inlineMetaCommandSpans(spans []Span, role StyleRole) []Span {
	if role != StyleRoleToolShell {
		return spans
	}
	out := append([]Span(nil), spans...)
	for idx := range out {
		if spanRole, ok := out[idx].Style.Role(); ok && spanRole == role {
			out[idx].Style = out[idx].Style.With(SpanAttributeFaint)
		}
	}
	return out
}

func roleSymbolStyleRole(role StyleRole, meta toolMeta) StyleRole {
	if meta.IsError {
		return StyleRoleToolError
	}
	if meta.SymbolStyleRole != nil {
		return *meta.SymbolStyleRole
	}
	switch role {
	case StyleRoleToolError:
		return StyleRoleToolError
	case StyleRoleToolShell:
		if meta.RawOutputRequested {
			return StyleRoleWarning
		}
		return StyleRoleToolSuccess
	case StyleRoleTool,
		StyleRoleToolPatch,
		StyleRoleToolQuestion,
		StyleRoleToolWebSearch:
		return StyleRoleToolSuccess
	default:
		return role
	}
}

func roleSymbolFaint(role StyleRole, symbolRole StyleRole) bool {
	switch role {
	case StyleRoleTool,
		StyleRoleToolShell,
		StyleRoleToolPatch,
		StyleRoleToolQuestion,
		StyleRoleToolWebSearch,
		StyleRoleToolError:
		return false
	default:
		return roleDefaultFaint(symbolRole)
	}
}

func roleDefaultFaint(role StyleRole) bool {
	switch role {
	case StyleRoleTool,
		StyleRoleToolShell,
		StyleRoleToolShellSecondary,
		StyleRoleToolQuestion,
		StyleRoleToolQuestionAnswer,
		StyleRoleToolWebSearch,
		StyleRoleNotice,
		StyleRoleNoticeForegroundFaint:
		return true
	default:
		return false
	}
}

func roleSpan(text string, role StyleRole) Span {
	return contentRoleSpan(text, role, ModeOngoing)
}

func contentRoleSpan(text string, role StyleRole, mode Mode) Span {
	span := SemanticSpan(text, role)
	if roleDefaultFaint(role) && (mode != ModeDetailExpanded || roleAlwaysFaint(role)) {
		span.Style = span.Style.With(SpanAttributeFaint)
	}
	return span
}

func roleAlwaysFaint(role StyleRole) bool {
	return role == StyleRoleNoticeForegroundFaint
}

func roleSymbol(role StyleRole) string {
	return roleSymbolText(role, toolMeta{})
}

func roleSymbolText(role StyleRole, meta toolMeta) string {
	if role == StyleRoleToolPatch && meta.SymbolText == nil {
		return "⇄"
	}
	if meta.IsError && role != StyleRoleToolShell {
		return reviewerErrorGlyph
	}
	if meta.SymbolText != nil {
		return *meta.SymbolText
	}
	symbol := "•"
	switch role {
	case StyleRoleUser:
		symbol = "❯"
	case StyleRoleAssistant:
		symbol = AssistantSymbol
	case StyleRoleToolShell,
		StyleRoleToolShellSecondary:
		symbol = "$"
	case StyleRoleToolQuestion:
		symbol = "?"
	case StyleRoleToolWebSearch:
		symbol = "@"
	case StyleRoleNotice, StyleRoleNoticeForeground, StyleRoleNoticeForegroundFaint, StyleRoleNoticePrimary, StyleRoleNoticeSecondary:
		symbol = "ℹ"
	case StyleRoleNoticeReviewer:
		symbol = reviewerFeedbackGlyph
	case StyleRoleWarning:
		symbol = WarningSymbol
	case StyleRoleError, StyleRoleToolError:
		symbol = reviewerErrorGlyph
	}
	return symbol
}

func noticeUsesConfigurationSymbol(row *transcriptpb.NoticeRow) bool {
	if row.Severity != transcriptpb.NoticeSeverity_NOTICE_SEVERITY_INFO {
		return false
	}
	if row.Reason == transcriptpb.NoticeReason_NOTICE_REASON_THINKING_UPDATE {
		return true
	}
	if row.MessageType != nil {
		switch *row.MessageType {
		case transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_HEADLESS_MODE, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_HEADLESS_MODE_EXIT,
			transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_WORKFLOW_MODE, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_WORKFLOW_MODE_EXIT,
			transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_WORKTREE_MODE, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_WORKTREE_MODE_EXIT,
			transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_SESSION_REBIND:
			return true
		}
	}
	return false
}

func noticeRoleAndText(row *transcriptpb.NoticeRow, visibility transcriptpb.EntryVisibility, mode Mode) (StyleRole, string) {
	isError := row.Severity == transcriptpb.NoticeSeverity_NOTICE_SEVERITY_ERROR
	role := noticeStyleRoleForMode(row, mode)
	if row.Reason == transcriptpb.NoticeReason_NOTICE_REASON_THINKING_UPDATE {
		return role, fmt.Sprintf("Thinking set: %s", *row.ThinkingEffort)
	}
	if isError {
		role = StyleRoleError
	}
	if row.GetMessageType() == transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_IDLE_RESUME_REMINDER && mode != ModeDetailExpanded {
		return role, "Resumed session reminder"
	}
	if row.GetMessageType() == transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_COMPACTION_PRESERVED_USER_MESSAGE && mode != ModeDetailExpanded {
		return role, "Last user message preserved for compaction"
	}
	if !isError && row.MessageType != nil && *row.MessageType == transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_AGENT_STEER {
		if mode != ModeDetailCollapsed && mode != ModeDetailExpanded && row.Diagnostic != nil {
			return StyleRoleUser, row.Diagnostic.Detail
		}
		if mode == ModeDetailExpanded && row.Diagnostic != nil {
			return StyleRoleUser, row.Diagnostic.Detail
		}
		return StyleRoleUser, "Message from another agent"
	}
	if row.Reason == transcriptpb.NoticeReason_NOTICE_REASON_COMPACTION {
		text := compactionNoticeText(row.Compaction.Count)
		if row.Compaction.Detail != nil && (isError || mode == ModeDetailExpanded) {
			text = *row.Compaction.Detail
		}
		return role, text
	}
	if row.Reason == transcriptpb.NoticeReason_NOTICE_REASON_PRESERVED_INSTRUCTIONS {
		if mode == ModeDetailExpanded {
			return StyleRoleNotice, row.PreservedInstructions.Body
		}
		noun := "instructions"
		if row.PreservedInstructions.Count == 1 {
			noun = "instruction"
		}
		return StyleRoleNoticeSecondary, fmt.Sprintf("Preserved %d user %s", row.PreservedInstructions.Count, noun)
	}
	if row.Reason == transcriptpb.NoticeReason_NOTICE_REASON_TOOL_OUTPUT_REPAIR {
		if !isError {
			role = StyleRoleWarning
		}
		return role, toolOutputRepairNoticeText(row.ToolOutputRepair)
	}
	if row.Reason == transcriptpb.NoticeReason_NOTICE_REASON_PROVIDER_MODEL_MISMATCH {
		if !isError {
			role = StyleRoleWarning
		}
		return role, providerModelMismatchNoticeText(row.ProviderModelMismatch)
	}
	if row.Reason == transcriptpb.NoticeReason_NOTICE_REASON_REASONING_OMISSION {
		if !isError {
			role = StyleRoleWarning
		}
		return role, reasoningOmissionText
	}
	switch row.Reason {
	case transcriptpb.NoticeReason_NOTICE_REASON_DECISION_AUTHENTICATION:
		return StyleRoleWarning, fmt.Sprintf("Check the definition and credentials for connection %s.", row.GetDecisionConnectionId())
	case transcriptpb.NoticeReason_NOTICE_REASON_DECISION_FALLBACK:
		return StyleRoleWarning, fmt.Sprintf("Decision connection %s failed. Trying Nano.", row.GetDecisionConnectionId())
	case transcriptpb.NoticeReason_NOTICE_REASON_DECISION_SELECTION_FAILURE:
		return StyleRoleWarning, "Decision selection failed. Compaction will try to carry forward any previously selected user messages."
	}
	if row.Reason == transcriptpb.NoticeReason_NOTICE_REASON_CONNECTION_FALLBACK {
		if !isError {
			role = StyleRoleWarning
		}
		replacement := row.ConnectionFallback
		text := fmt.Sprintf("Switched connection from %s to %s", replacement.PreviousId, replacement.CurrentId)
		if replacement.ProviderRefusal == nil || replacement.ProviderRefusal.ConnectionId == replacement.PreviousId {
			text += " because usage was exhausted"
		}
		if refusal := ProviderRefusalText(replacement.ProviderRefusal); refusal != "" {
			text += "\n" + refusal
		}
		return role, text
	}
	if row.Reason == transcriptpb.NoticeReason_NOTICE_REASON_CONNECTIONS_UNAVAILABLE {
		return role, connectionsUnavailableText(row.ConnectionsUnavailable)
	}
	if row.Reason == transcriptpb.NoticeReason_NOTICE_REASON_PROVIDER_REFUSAL {
		return role, providerRefusalDiagnosticText(row.ProviderRefusal, row.GetDiagnostic().GetDetail())
	}
	if isError && row.Reason == transcriptpb.NoticeReason_NOTICE_REASON_LEGACY_UNTYPED_NOTICE && row.LegacyText != nil {
		return role, *row.LegacyText
	}
	worktreeMode := mode
	if isError {
		worktreeMode = ModeDetailExpanded
	}
	if text, ok := worktreeNoticeText(row, worktreeMode); ok {
		return role, text
	}
	if row.MessageType != nil && *row.MessageType == transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_SESSION_REBIND {
		if mode == ModeDetailExpanded && row.Diagnostic != nil {
			return role, row.Diagnostic.Detail
		}
		return role, clientui.SessionRebindCompactLabel
	}
	if row.MessageType != nil && *row.MessageType == transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_WORKSPACES {
		if mode == ModeDetailCollapsed {
			return role, clientui.ProjectWorkspacesCompactLabel
		}
		if mode == ModeDetailExpanded && row.Diagnostic != nil {
			return role, row.Diagnostic.Detail
		}
	}
	cacheWarningText := cacheWarningNoticeText(row.CacheWarning)
	if isError {
		switch row.Reason {
		case transcriptpb.NoticeReason_NOTICE_REASON_CACHE_WARNING:
			return role, cacheWarningText
		case transcriptpb.NoticeReason_NOTICE_REASON_RUNTIME_DIAGNOSTIC:
			return role, row.Diagnostic.Detail
		case transcriptpb.NoticeReason_NOTICE_REASON_LEGACY_UNTYPED_NOTICE:
			messageType := "<nil>"
			if row.MessageType != nil {
				messageType = row.MessageType.String()
			}
			panic(fmt.Sprintf(
				"render legacy error notice with no content source: message_type=%q",
				messageType,
			))
		default:
			panic(fmt.Sprintf("render error notice with unsupported reason %q", row.Reason))
		}
	}
	sourcePath := optionalString(row.SourcePath)
	if sourcePath != "" {
		sourcePath = pathdisplay.Compact(sourcePath, nil)
	}
	typedCompactText := firstNonEmpty(optionalString(row.CompactLabel), optionalString(row.CondensedText), noticeLegacyText(row), cacheWarningText, sourcePath)
	compactText := firstNonEmpty(typedCompactText, noticeReasonLabel(row.Reason))
	text := compactText
	if mode == ModeDetailExpanded {
		text = firstNonBlankPreservingWhitespace(noticeLegacyText(row), optionalString(row.CondensedText), optionalString(row.CompactLabel), cacheWarningText, sourcePath)
		if strings.TrimSpace(text) == "" {
			text = noticeReasonLabel(row.Reason)
		}
	}
	if row.Diagnostic != nil && (mode == ModeDetailExpanded || typedCompactText == "") {
		text = firstNonEmpty(row.Diagnostic.Detail, string(row.Diagnostic.Code), text)
	}
	return role, text
}

func providerModelMismatchNoticeText(mismatch *transcriptpb.ProviderModelMismatch) string {
	return fmt.Sprintf(
		"The provider served the request with %s instead of %s",
		mismatch.ServedModel,
		mismatch.RequestedModel,
	)
}

func toolOutputRepairNoticeText(repair *transcriptpb.ToolOutputRepair) string {
	callNoun := "tool calls"
	if repair.Count == 1 {
		callNoun = "tool call"
	}
	switch transcript.ToolOutputRepairKind(repair.Kind) {
	case transcript.ToolOutputRepairFreshResource:
		return fmt.Sprintf("Closed %d %s with no committed output while restoring the session", repair.Count, callNoun)
	case transcript.ToolOutputRepairLiveProviderRejection:
		return fmt.Sprintf("Closed %d interrupted %s with a synthetic result to repair the transcript after a provider error", repair.Count, callNoun)
	default:
		panic(fmt.Sprintf("unsupported tool-output repair kind %q", repair.Kind))
	}
}

func compactionNoticeText(count *int32) string {
	if count == nil {
		return "Context compacted"
	}
	return fmt.Sprintf("Context compacted for the %s time.", textutil.Ordinal(int(*count)))
}

func worktreeNoticeText(row *transcriptpb.NoticeRow, mode Mode) (string, bool) {
	context := row.Worktree
	if context == nil {
		return "", false
	}
	if mode == ModeDetailExpanded && row.Diagnostic != nil {
		return row.Diagnostic.Detail, true
	}
	effectiveCWD := strings.TrimSpace(context.EffectiveCwd)
	if effectiveCWD == "" {
		effectiveCWD = strings.TrimSpace(context.WorktreePath)
	}
	if effectiveCWD != "" {
		effectiveCWD = pathdisplay.Compact(effectiveCWD, nil)
	}
	if row.MessageType == nil {
		return "", false
	}
	switch *row.MessageType {
	case transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_WORKTREE_MODE:
		name := ""
		if context.Branch != nil {
			name = strings.TrimSpace(*context.Branch)
		}
		if name == "" {
			name = strings.TrimSpace(filepath.Base(strings.TrimSpace(context.WorktreePath)))
		}
		if name == "" || name == "." || name == string(filepath.Separator) {
			name = "worktree"
		}
		if effectiveCWD == "" {
			return "Switched worktree to " + name, true
		}
		return "Switched worktree to " + name + ": " + effectiveCWD, true
	case transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_WORKTREE_MODE_EXIT:
		if effectiveCWD == "" {
			return "Switched worktree to main workspace", true
		}
		return "Switched worktree to main workspace: " + effectiveCWD, true
	default:
		return "", false
	}
}

func noticeStyleRole(row *transcriptpb.NoticeRow) StyleRole {
	if row.Severity == transcriptpb.NoticeSeverity_NOTICE_SEVERITY_ERROR {
		return StyleRoleError
	}
	if row.Severity == transcriptpb.NoticeSeverity_NOTICE_SEVERITY_WARNING || row.Reason == transcriptpb.NoticeReason_NOTICE_REASON_CACHE_WARNING {
		return StyleRoleWarning
	}
	if isReviewerNotice(row) {
		return StyleRoleNoticeReviewer
	}
	if row.MessageType == nil {
		return StyleRoleNotice
	}
	switch *row.MessageType {
	case transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_INTERRUPTION, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_ERROR_FEEDBACK:
		return StyleRoleError
	case transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_COMPACTION_SOON_REMINDER:
		return StyleRoleWarning
	case transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_COMPACTION_SUMMARY, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_COMPACTION_PRESERVED_USER_MESSAGE:
		return StyleRoleNoticeSecondary
	case transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_HANDOFF_FUTURE_MESSAGE, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_WORKTREE_MODE, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_SESSION_REBIND, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_SUBAGENTS, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_WORKSPACES:
		return StyleRoleNotice
	case transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_GOAL, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_WORKFLOW_MODE:
		return StyleRoleNoticePrimary
	case transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_AGENT_STEER:
		return StyleRoleUser
	case transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_USER_SHELL_COMMAND:
		return StyleRoleToolShell
	case transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_BACKGROUND_NOTICE:
		return StyleRoleNoticeForeground
	case transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_WORKTREE_MODE_EXIT:
		return StyleRoleNoticeForeground
	default:
		return StyleRoleNotice
	}
}

func noticeStyleRoleForMode(row *transcriptpb.NoticeRow, mode Mode) StyleRole {
	if mode == ModeDetailExpanded && isExpandedCompactionNotice(row) {
		return StyleRoleNotice
	}
	return noticeStyleRole(row)
}

func isExpandedCompactionNotice(row *transcriptpb.NoticeRow) bool {
	if row.MessageType == nil {
		return false
	}
	switch *row.MessageType {
	case transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_COMPACTION_SUMMARY:
		return row.Compaction != nil && row.Compaction.Detail != nil
	case transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_COMPACTION_SOON_REMINDER:
		return true
	default:
		return false
	}
}

func noticeDiagnosticHasReviewerRole(row *transcriptpb.NoticeRow) bool {
	if row.Diagnostic == nil {
		return false
	}
	return transcript.IsReviewerEntryRole(strings.TrimSpace(string(row.Diagnostic.Code)))
}

func isReviewerNotice(row *transcriptpb.NoticeRow) bool {
	return (row.MessageType != nil && *row.MessageType == transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_REVIEWER_FEEDBACK) ||
		noticeDiagnosticHasReviewerRole(row)
}

func noticeUsesMarkdown(row *transcriptpb.NoticeRow) bool {
	if row.MessageType == nil {
		return false
	}
	switch *row.MessageType {
	case transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_AGENTS_MD, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_SKILLS, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_SUBAGENTS, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_WORKSPACES, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_ENVIRONMENT, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_COMPACTION_SUMMARY, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_HEADLESS_MODE, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_HEADLESS_MODE_EXIT, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_WORKFLOW_MODE, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_ACTIVE_GOAL_CONTINUATION, transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_AGENT_STEER:
		return true
	default:
		return false
	}
}

func noticeLegacyText(row *transcriptpb.NoticeRow) string {
	if row.LegacyText == nil {
		return ""
	}
	return *row.LegacyText
}

func cacheWarningNoticeText(data *transcriptpb.CacheWarning) string {
	if data == nil {
		return ""
	}
	var lostInputTokens *int
	if data.LostInputTokens != nil {
		value := int(*data.LostInputTokens)
		lostInputTokens = &value
	}
	return transcript.CacheWarningText(transcript.CacheWarning{
		Scope:           transcript.CacheWarningScope(strings.TrimSpace(data.Scope)),
		Reason:          transcript.CacheWarningReason(strings.TrimSpace(data.Reason)),
		LostInputTokens: lostInputTokens,
	})
}

func noticeReasonLabel(reason transcriptpb.NoticeReason) string {
	switch reason {
	case transcriptpb.NoticeReason_NOTICE_REASON_CACHE_WARNING:
		return transcript.NoticeReasonCacheWarning
	case transcriptpb.NoticeReason_NOTICE_REASON_COMPACTION:
		return transcript.NoticeReasonCompaction
	case transcriptpb.NoticeReason_NOTICE_REASON_LEGACY_UNTYPED_NOTICE:
		return transcript.NoticeReasonLegacyUntypedNotice
	case transcriptpb.NoticeReason_NOTICE_REASON_RUNTIME_DIAGNOSTIC:
		return transcript.NoticeReasonRuntimeDiagnostic
	case transcriptpb.NoticeReason_NOTICE_REASON_TOOL_OUTPUT_REPAIR:
		return transcript.NoticeReasonToolOutputRepair
	case transcriptpb.NoticeReason_NOTICE_REASON_PROVIDER_MODEL_MISMATCH:
		return transcript.NoticeReasonProviderModelMismatch
	case transcriptpb.NoticeReason_NOTICE_REASON_REASONING_OMISSION:
		return transcript.NoticeReasonReasoningOmission
	case transcriptpb.NoticeReason_NOTICE_REASON_CONNECTION_FALLBACK:
		return transcript.NoticeReasonConnectionFallback
	case transcriptpb.NoticeReason_NOTICE_REASON_CONNECTIONS_UNAVAILABLE:
		return transcript.NoticeReasonConnectionsUnavailable
	default:
		return "notice"
	}
}

func modeUsesCompactTextBlock(mode Mode) bool {
	return mode == ModeOngoing || mode == ModeOngoingCollapsed || mode == ModeDetailCollapsed
}

func modeUsesOngoingContinuationPrefix(mode Mode) bool {
	return mode == ModeOngoing || mode == ModeOngoingCollapsed || mode == ModeOngoingFull || mode == ModeOngoingStable
}

func labelForRole(role StyleRole) string {
	switch role {
	case StyleRoleUser:
		return "user"
	case StyleRoleAssistant:
		return "assistant"
	case StyleRoleNotice, StyleRoleNoticeForeground, StyleRoleNoticeForegroundFaint, StyleRoleNoticePrimary, StyleRoleNoticeSecondary, StyleRoleNoticeReviewer:
		return "notice"
	case StyleRoleToolShell,
		StyleRoleToolShellSecondary:
		return "tool call"
	default:
		return "tool call"
	}
}

func firstDisplayLine(text string) string {
	text = safeTranscriptText(text)
	for _, line := range strings.Split(text, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func firstNWrapped(text string, width int, n int) []string {
	wrapped := wrapLines(text, width)
	if len(wrapped) > n {
		return wrapped[:n]
	}
	return wrapped
}

func wrapLines(text string, width int) []string {
	width = max(1, width)
	text = safeTranscriptText(text)
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			out = append(out, "")
			continue
		}
		var current strings.Builder
		currentWidth := 0
		graphemes := uniseg.NewGraphemes(line)
		for graphemes.Next() {
			cluster := graphemes.Str()
			clusterWidth := uniseg.StringWidth(cluster)
			if current.Len() > 0 && currentWidth+clusterWidth > width {
				out = append(out, current.String())
				current.Reset()
				currentWidth = 0
			}
			current.WriteString(cluster)
			currentWidth += clusterWidth
		}
		if current.Len() > 0 {
			out = append(out, current.String())
		}
	}
	if len(out) == 0 {
		return []string{""}
	}
	return out
}

func contentWidth(role StyleRole, width int) int {
	return max(1, width-RolePrefixWidth(role))
}

// RolePrefixWidth returns the terminal cells reserved for a row's symbol and gap.
func RolePrefixWidth(role StyleRole) int {
	return lipgloss.Width(roleSymbol(role) + " ")
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(safeTranscriptText(value)); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func firstNonBlankPreservingWhitespace(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(safeTranscriptText(value)) != "" {
			return value
		}
	}
	return ""
}

func safeTranscriptText(text string) string {
	return TerminalSafePlainText(text)
}

func TruncateLine(line Line, width int, forceEllipsis bool) Line {
	if width <= 0 {
		return Line{}
	}
	plain := line.Plain()
	if plain == "" {
		if forceEllipsis {
			return Line{Spans: []Span{SemanticSpan("…", StyleRoleNotice)}, Background: line.Background}
		}
		return line
	}
	if !forceEllipsis && lipgloss.Width(plain) <= width {
		return line
	}
	if width == 1 {
		return Line{Spans: []Span{SemanticSpan("…", StyleRoleNotice)}, Background: line.Background}
	}
	visibleLimit := width - 1
	if forceEllipsis && lipgloss.Width(plain) < width {
		visibleLimit = lipgloss.Width(plain)
	}
	consumed := 0
	out := Line{Background: line.Background}
	type positionedSpan struct {
		span    Span
		leading bool
	}
	spans := make([]positionedSpan, 0, len(line.Spans)+1)
	if line.LeadingSymbol != nil {
		spans = append(spans, positionedSpan{span: *line.LeadingSymbol, leading: true})
	}
	for _, span := range line.Spans {
		spans = append(spans, positionedSpan{span: span})
	}
	appendText := func(span Span, text string, leading bool) {
		fragment := span
		fragment.Text = text
		if leading {
			if out.LeadingSymbol == nil {
				out.LeadingSymbol = &fragment
			} else {
				out.LeadingSymbol.Text += text
			}
			return
		}
		out.Spans = append(out.Spans, fragment)
	}
	for _, positioned := range spans {
		span := positioned.span
		graphemes := uniseg.NewGraphemes(span.Text)
		for graphemes.Next() {
			cluster := graphemes.Str()
			w := lipgloss.Width(cluster)
			if consumed+w > visibleLimit {
				span.Hyperlink = nil
				appendText(span, "…", positioned.leading)
				return out
			}
			appendText(span, cluster, positioned.leading)
			consumed += w
		}
	}
	if forceEllipsis || lipgloss.Width(plain) > width {
		out.Spans = append(out.Spans, SemanticSpan("…", StyleRoleNotice))
	}
	return out
}

func max(left, right int) int {
	if left > right {
		return left
	}
	return right
}
