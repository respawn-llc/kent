package llm

import (
	"strings"

	"core/shared/textutil"
)

func normalizeReasoningEntries(entries []ReasoningEntry) []ReasoningEntry {
	out := make([]ReasoningEntry, 0, len(entries))
	for _, entry := range entries {
		role, present := textutil.OptionalTrimmed(entry.Role)
		if !present {
			continue
		}
		delta := reasoningSummaryDeltaFromText(entry.SourceCoordinate, entry.ItemIdentity, role, strings.TrimSpace(entry.Text))
		summary := normalizeReasoningSummaryLines(strings.Split(strings.ReplaceAll(delta.Text, "\r\n", "\n"), "\n"))
		if summary == "" {
			continue
		}
		out = append(out, ReasoningEntry{
			Role:             textutil.Value(delta.Role),
			Text:             summary,
			SourceCoordinate: delta.SourceCoordinate,
			ItemIdentity:     delta.ItemIdentity,
		})
	}
	return out
}

func reasoningSummaryDeltaFromText(coordinate *ReasoningSourceCoordinate, identity *ReasoningItemIdentity, role, text string) ReasoningSummaryDelta {
	trace, status := partitionReasoningStatus(text)
	return newReasoningSummaryDelta(coordinate, identity, role, trace, status)
}

func (entry *streamingReasoningEntry) summaryDelta(trace string, status *ReasoningStatus) ReasoningSummaryDelta {
	return newReasoningSummaryDelta(entry.SourceCoordinate, entry.ItemIdentity, reasoningRoleSummary, trace, status)
}

func newReasoningSummaryDelta(coordinate *ReasoningSourceCoordinate, identity *ReasoningItemIdentity, role, trace string, status *ReasoningStatus) ReasoningSummaryDelta {
	return ReasoningSummaryDelta{
		SourceCoordinate: CloneReasoningSourceCoordinate(coordinate),
		ItemIdentity:     CloneReasoningItemIdentity(identity),
		Role:             role,
		Text:             trace,
		CurrentStatus:    status,
	}
}

func normalizeReasoningSummaryLines(lines []string) string {
	firstContent := -1
	lastContent := -1
	for idx, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if firstContent < 0 {
			firstContent = idx
		}
		lastContent = idx
	}
	if firstContent < 0 || lastContent < firstContent {
		return ""
	}

	trimmed := lines[firstContent : lastContent+1]
	out := make([]string, 0, len(trimmed))
	prevBlank := false
	for _, line := range trimmed {
		blank := strings.TrimSpace(line) == ""
		if blank {
			if prevBlank {
				continue
			}
			out = append(out, "")
			prevBlank = true
			continue
		}
		out = append(out, line)
		prevBlank = false
	}
	return strings.Join(out, "\n")
}
