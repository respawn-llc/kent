package ongoing

import (
	"strings"
	"testing"

	"core/cli/tui/transcriptrender"
)

func TestMarkdownProjectionPromotesClosedTableBeforeMessageEnds(t *testing.T) {
	projector := newMarkdownProjector(nil, "", transcriptrender.MarkdownLinkLabelOnly)
	const header = "| A | B |\n| --- | --- |"
	for _, table := range []string{header, header + "\n| one | two |"} {
		open := projector.Project(markdownProjectionInput{Source: table + "\n", Width: 80})
		if len(open.PromotedRows) != 0 || len(open.VolatileRows) == 0 {
			t.Fatalf("open table must stay mutable: %+v", open)
		}
		const next = "Next paragraph"
		source := table + "\n\n" + next
		closed := projector.Project(markdownProjectionInput{Source: source, Width: 80})
		if len(closed.PromotedRows) == 0 || strings.TrimSpace(source[closed.PromotedBoundary:]) != next {
			t.Fatalf("expected only the closed table in scrollback: %+v", closed)
		}
	}
}
