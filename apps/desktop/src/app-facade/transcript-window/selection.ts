import type { ChatTranscriptCommittedRow } from "@/api";
import type { TranscriptRenderItem } from "./renderSlots";

export const transcriptDetails = ["comments", "reasoning", "tools", "questions", "errors", "events"] as const;
export type TranscriptDetail = (typeof transcriptDetails)[number];
export type TranscriptSelection = Readonly<{
  conversationOnly: boolean;
  details: ReadonlySet<TranscriptDetail>;
}>;
export const detailedTranscript: TranscriptSelection = { conversationOnly: false, details: new Set() };

type Tool = NonNullable<ChatTranscriptCommittedRow["Tool"]>;
type QuestionPresentation = Omit<NonNullable<Tool["Presentation"]>, "Presentation"> &
  Readonly<{ Presentation: "ask_question" }>;
export type TranscriptAskQuestionToolRow = Omit<ChatTranscriptCommittedRow, "Kind" | "Tool"> &
  Readonly<{ Kind: "tool"; Tool: Omit<Tool, "Presentation"> & { Presentation: QuestionPresentation } }>;

export function isAskQuestionToolRow(row: ChatTranscriptCommittedRow): row is TranscriptAskQuestionToolRow {
  return row.Kind === "tool" && row.Tool?.Presentation?.Presentation === "ask_question";
}

function noticeDetail(notice: NonNullable<ChatTranscriptCommittedRow["Notice"]>): TranscriptDetail {
  return notice.Severity === "error" ||
    notice.MessageType === "error_feedback" ||
    notice.Diagnostic?.Code === "reviewer_error"
    ? "errors"
    : "events";
}

function detail(item: TranscriptRenderItem): TranscriptDetail | null {
  switch (item.kind) {
    case "user":
      return null;
    case "assistant":
      return item.value.Phase === "final_answer" ? null : "comments";
    case "reasoning_trace":
      return "reasoning";
    case "tool_call":
      return "tools";
    case "tool":
      return item.state === "committed" && isAskQuestionToolRow(item.row) ? "questions" : "tools";
    case "reviewer_error":
      return "errors";
    case "reviewer_feedback":
      return "events";
    case "notice":
      return noticeDetail(item.value);
  }
}

export function includesTranscriptItem(selection: TranscriptSelection, item: TranscriptRenderItem): boolean {
  if (item.state === "committed" && item.row.Visibility === "hidden") return false;
  if (
    (item.kind === "tool_call" || (item.kind === "tool" && item.state === "live")) &&
    (item.kind === "tool_call" ? item.value.Call : item.value).Presentation?.Presentation === "ask_question"
  )
    return false;
  if (!selection.conversationOnly) return true;
  const category = detail(item);
  return category === null || selection.details.has(category);
}
