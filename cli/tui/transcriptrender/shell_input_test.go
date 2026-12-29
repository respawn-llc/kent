package transcriptrender

import (
	"strings"
	"testing"

	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/toolspec"
	"github.com/charmbracelet/lipgloss"
	"google.golang.org/protobuf/proto"
)

func TestShellInputPreviewUsesModelInputAcrossRunningAndFailedRows(t *testing.T) {
	input := "alpha\nbeta"
	name := string(toolspec.ToolWriteStdin)
	meta := &transcriptpb.ToolPresentation{
		Presentation:   transcriptpb.ToolPresentationKind_TOOL_PRESENTATION_KIND_SHELL,
		RenderBehavior: transcriptpb.ToolPresentationKind_TOOL_PRESENTATION_KIND_SHELL,
		IsShell:        true, ShellSessionId: proto.Int64(123), ShellInput: &input,
	}
	pending := RenderPendingTool(&transcriptpb.ToolStart{ToolName: name, Presentation: meta}, 80, "dark", "")
	row := &transcriptpb.CommittedRow{
		Integrity:  transcriptpb.RowIntegrity_ROW_INTEGRITY_VALID,
		Visibility: transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING_COLLAPSED,
		Row: &transcriptpb.CommittedRow_Tool{Tool: &transcriptpb.ToolRow{
			ToolName: &name, Presentation: meta, IsError: true, Text: "failure",
		}},
	}
	for _, token := range []string{"123", "alpha", "beta"} {
		if !strings.Contains(pending.Plain(), token) {
			t.Fatalf("pending preview lost %q: %q", token, pending.Plain())
		}
	}
	for _, mode := range []Mode{ModeOngoing, ModeOngoingCollapsed, ModeOngoingFull, ModeOngoingStable, ModeDetailCollapsed} {
		lines := PlainLines(RenderCommittedRow(row, 80, "dark", mode).Lines)
		if len(lines) != 1 || !strings.Contains(lines[0], "alpha beta") || !strings.Contains(lines[0], "123") {
			t.Fatalf("mode %v: failed preview %q", mode, lines)
		}
		narrow := PlainLines(RenderCommittedRow(row, 23, "dark", mode).Lines)
		if len(narrow) != 1 || lipgloss.Width(narrow[0]) > 23 {
			t.Fatalf("mode %v: narrow preview %q", mode, narrow)
		}
	}
}
