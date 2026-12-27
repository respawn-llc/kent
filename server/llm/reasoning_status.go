package llm

import (
	"slices"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

// Goldmark initializes the parser once and creates a fresh parse context
// for each document. Keep input, AST and status local to each update.
var reasoningStatusParser = goldmark.New(goldmark.WithExtensions(extension.GFM)).Parser()

// A stream belongs to one append-only summary part. A replacement starts
// a new stream, even if the replacement has the same length.
type reasoningStatusStream struct {
	scanned           int
	emphasisTriggered bool
	leading           *leadingReasoningStatus
}

type leadingReasoningStatus struct {
	end  int
	text string
}

func triggersInlineParser(p parser.InlineParser, source string) bool {
	triggers := p.Trigger()
	for i := 0; i < len(source); i++ {
		if slices.Contains(triggers, source[i]) {
			return true
		}
	}
	return false
}

func (s *reasoningStatusStream) partition(source string) (string, *ReasoningStatus) {
	if leading := s.leading; leading != nil {
		return source[leading.end:], &ReasoningStatus{Text: leading.text}
	}
	// Goldmark cannot produce an emphasis node until its inline parser
	// has been triggered. Only the parser can decide whether one is valid.
	if !s.emphasisTriggered {
		s.emphasisTriggered = triggersInlineParser(parser.NewEmphasisParser(), source[s.scanned:])
		s.scanned = len(source)
		if !s.emphasisTriggered {
			return source, nil
		}
	}
	trace, status, stable := parseReasoningStatus(source)
	if stable {
		s.leading = &leadingReasoningStatus{end: len(source) - len(trace), text: status.Text}
	}
	return trace, status
}

// partitionReasoningStatus keeps Thinking Status transient: its Markdown span
// must never reach either the Go TUI or Desktop transcript as a Reasoning Trace.
// Unmatched streaming markup remains trace text until the parser recognizes it;
// consumers replace the trace snapshot at the same coordinate, including empty text.
func partitionReasoningStatus(markdownText string) (string, *ReasoningStatus) {
	trace, status, _ := parseReasoningStatus(markdownText)
	return trace, status
}

func parseReasoningStatus(markdownText string) (string, *ReasoningStatus, bool) {
	source := []byte(markdownText)
	document := reasoningStatusParser.Parse(text.NewReader(source))

	var status *ReasoningStatus
	var stable bool
	trace := markdownText
	_ = ast.Walk(document, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		emphasis, ok := node.(*ast.Emphasis)
		if !ok || emphasis.Level != 2 || emphasis.Parent() == nil || emphasis.Parent().Type() != ast.TypeBlock {
			return ast.WalkContinue, nil
		}
		content, ok := emphasis.FirstChild().(*ast.Text)
		if !ok || content.NextSibling() != nil {
			return ast.WalkContinue, nil
		}
		value := strings.TrimSpace(string(content.Value(source)))
		if value == "" {
			return ast.WalkContinue, nil
		}
		status = &ReasoningStatus{Text: value}
		// This eligible emphasis has exactly one text child. Its source segment
		// excludes the paired delimiters consumed by Goldmark.
		start := content.Segment.Start - emphasis.Level
		stop := content.Segment.Stop + emphasis.Level
		trace = markdownText[:start] + markdownText[stop:]
		// A separate following block after a blank line closes a leading
		// paragraph. Later reference definitions can still reinterpret links
		// inside it, so never reuse a paragraph with link syntax.
		paragraph, ok := emphasis.Parent().(*ast.Paragraph)
		stable = start == 0 && ok && document.FirstChild() == paragraph &&
			paragraph.FirstChild() == emphasis && emphasis.NextSibling() == nil &&
			paragraph.NextSibling() != nil && paragraph.NextSibling().HasBlankPreviousLines() &&
			!triggersInlineParser(parser.NewLinkParser(), markdownText[:stop])
		return ast.WalkStop, nil
	})
	return trace, status, stable
}
