package ongoing

import (
	"strings"

	"core/cli/tui/transcriptrender"
	"core/shared/markdown"

	"github.com/yuin/goldmark/ast"
	extensionast "github.com/yuin/goldmark/extension/ast"
)

type markdownProjectionInput struct {
	Source           string
	Width            int
	PromotedBoundary int
}

type markdownProjectionResult struct {
	PromotedRows      []string
	VolatileRows      []string
	PromotedBoundary  int
	ProjectionFailure *markdownProjectionFailure
}

type markdownProjectionFailure struct {
	SourceBoundary    int
	Width             int
	CandidateBoundary int
	RowIndex          int
}

type markdownRenderer interface {
	Render(source string, width int) []string
	RenderStable(source string, width int) []string
}

type markdownProjector struct {
	renderer markdownRenderer
}

func newMarkdownProjector(
	renderer markdownRenderer,
	themeName string,
	linkPresentation transcriptrender.MarkdownLinkPresentation,
) markdownProjector {
	if !linkPresentation.Valid() {
		panicOngoingDeveloperError("markdown_projection", "invalid Markdown link presentation", map[string]any{
			"link_presentation": linkPresentation,
		})
	}
	if renderer == nil {
		renderer = terminalMarkdownRenderer{
			themeName:        themeName,
			linkPresentation: linkPresentation,
		}
	}
	return markdownProjector{renderer: renderer}
}

func (p markdownProjector) Project(input markdownProjectionInput) markdownProjectionResult {
	source := input.Source
	if input.PromotedBoundary < 0 || input.PromotedBoundary > len(source) {
		panicOngoingDeveloperError("markdown_projection", "promoted boundary outside source", map[string]any{
			"source_len":        len(source),
			"promoted_boundary": input.PromotedBoundary,
			"width":             input.Width,
		})
	}
	width := input.Width
	if width <= 0 {
		width = 80
	}
	suffix := source[input.PromotedBoundary:]
	fullRows := p.renderer.Render(suffix, width)
	candidateBoundary := longestSafeCandidateBoundary(suffix)
	if candidateBoundary == 0 {
		return markdownProjectionResult{VolatileRows: fullRows, PromotedBoundary: input.PromotedBoundary}
	}
	candidateRows := p.renderer.Render(suffix[:candidateBoundary], width)
	if !rowsPrefixEqual(fullRows, candidateRows) {
		return markdownProjectionResult{
			VolatileRows:     fullRows,
			PromotedBoundary: input.PromotedBoundary,
			ProjectionFailure: &markdownProjectionFailure{
				SourceBoundary:    input.PromotedBoundary,
				Width:             width,
				CandidateBoundary: input.PromotedBoundary + candidateBoundary,
				RowIndex:          firstDifferentRow(fullRows, candidateRows),
			},
		}
	}
	return markdownProjectionResult{
		PromotedRows:     p.renderer.RenderStable(suffix[:candidateBoundary], width),
		VolatileRows:     append([]string(nil), fullRows[len(candidateRows):]...),
		PromotedBoundary: input.PromotedBoundary + candidateBoundary,
	}
}

type terminalMarkdownRenderer struct {
	themeName        string
	linkPresentation transcriptrender.MarkdownLinkPresentation
}

func (r terminalMarkdownRenderer) Render(source string, width int) []string {
	source = terminalSafeMarkdownSource(source)
	if strings.TrimSpace(source) == "" {
		return nil
	}
	lines := transcriptrender.RenderMarkdownLinesWithLinkPresentation(
		transcriptrender.StyleRoleAssistant,
		source,
		width,
		r.linkPresentation,
	)
	return encodeTranscriptLines(lines, r.themeName)
}

func (r terminalMarkdownRenderer) RenderStable(source string, width int) []string {
	source = terminalSafeMarkdownSource(source)
	if strings.TrimSpace(source) == "" {
		return nil
	}
	lines := transcriptrender.RenderMarkdownStableLinesWithLinkPresentation(
		transcriptrender.StyleRoleAssistant,
		source,
		max(1, width-transcriptrender.RolePrefixWidth(transcriptrender.StyleRoleAssistant)),
		r.linkPresentation,
	)
	return encodeTranscriptLines(lines, r.themeName)
}

func longestSafeCandidateBoundary(suffix string) int {
	if suffix == "" {
		return 0
	}
	root := markdown.Parse([]byte(suffix))
	boundary := 0
	for node := root.FirstChild(); node != nil; node = node.NextSibling() {
		end := blockSourceEnd(node, suffix)
		if end <= boundary || end > len(suffix) {
			continue
		}
		if hasClosedBlockBoundary(suffix, end) {
			boundary = end
		}
	}
	return boundary
}

func rowsPrefixEqual(fullRows, candidateRows []string) bool {
	if len(candidateRows) > len(fullRows) {
		return false
	}
	for index, candidate := range candidateRows {
		if fullRows[index] != candidate {
			return false
		}
	}
	return true
}

func firstDifferentRow(fullRows, candidateRows []string) int {
	limit := min(len(fullRows), len(candidateRows))
	for index := 0; index < limit; index++ {
		if fullRows[index] != candidateRows[index] {
			return index
		}
	}
	return limit
}

func blockSourceEnd(node ast.Node, source string) int {
	if table, ok := node.(*extensionast.Table); ok {
		// Goldmark stores row starts but omits the delimiter row from the tree.
		last := table.LastChild()
		start := last.Pos()
		if _, headerOnly := last.(*extensionast.TableHeader); headerOnly {
			_, afterHeader, _ := strings.Cut(source[start:], "\n")
			start = len(source) - len(afterHeader)
		}
		line, _, _ := strings.Cut(source[start:], "\n")
		return start + len(line)
	}
	lines := node.Lines()
	if lines == nil || lines.Len() == 0 {
		return node.Pos()
	}
	end := 0
	for index := 0; index < lines.Len(); index++ {
		segment := lines.At(index)
		if segment.Stop > end {
			end = segment.Stop
		}
	}
	return end
}

func hasClosedBlockBoundary(source string, boundary int) bool {
	if boundary <= 0 || boundary > len(source) {
		return false
	}
	if boundary == len(source) {
		return hasTrailingClosedBlockBoundary(source)
	}
	index := boundary
	sawNewline := false
	for index < len(source) {
		switch source[index] {
		case '\r':
			index++
		case '\n':
			if sawNewline {
				return true
			}
			sawNewline = true
			index++
		case ' ', '\t':
			index++
		default:
			return false
		}
	}
	return false
}

func hasTrailingClosedBlockBoundary(source string) bool {
	newlines := 0
	for index := len(source) - 1; index >= 0; index-- {
		switch source[index] {
		case ' ', '\t':
			continue
		case '\n':
			newlines++
			if newlines >= 2 {
				return true
			}
			if index > 0 && source[index-1] == '\r' {
				index--
			}
		case '\r':
			continue
		default:
			return false
		}
	}
	return false
}
