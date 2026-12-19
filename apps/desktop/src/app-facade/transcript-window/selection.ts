import type { ChatTranscriptCommittedRow } from "@/api";
import type { TranscriptItem, TranscriptRenderItem } from "./renderSlots";

export const transcriptDetails = ["comments", "reasoning", "tools", "questions", "errors", "events"] as const;
export type TranscriptDetail = (typeof transcriptDetails)[number];
export type TranscriptSelection = Readonly<{
  conversationOnly: boolean;
  details: ReadonlySet<TranscriptDetail>;
}>;
export const detailedTranscript: TranscriptSelection = { conversationOnly: false, details: new Set() };

function noticeDetail(notice: NonNullable<ChatTranscriptCommittedRow["Notice"]>): TranscriptDetail {
  return notice.Severity === "error" ||
    notice.MessageType === "error_feedback" ||
    notice.Diagnostic?.Code === "reviewer_error"
    ? "errors"
    : "events";
}

function detail(item: TranscriptItem): TranscriptDetail | null {
  switch (item.kind) {
    case "user":
      return null;
    case "assistant":
      return item.value.Phase === "final_answer" ? null : "comments";
    case "reasoning_trace":
      return "reasoning";
    case "tool_call":
    case "tool":
      return item.display.kind === "question" ? "questions" : "tools";
    case "reviewer_error":
      return "errors";
    case "reviewer_feedback":
      return "events";
    case "notice":
      return noticeDetail(item.value);
  }
}

export function includesTranscriptItem(
  selection: TranscriptSelection,
  item: TranscriptItem,
): item is TranscriptRenderItem {
  if (item.state === "committed" && item.row.Visibility === "hidden") return false;
  if ((item.kind === "tool_call" || item.kind === "tool") && item.display.kind === "prompt") return false;
  if (!selection.conversationOnly) return true;
  const category = detail(item);
  return category === null || selection.details.has(category);
}
