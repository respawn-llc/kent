import {
  AssistantPhase,
  EntryVisibility,
  NoticeMessageType,
  NoticeSeverity,
  ToolPresentationKind,
  type ChatCommittedValue,
} from "@/api";
import type { TranscriptRenderItem } from "./renderSlots";

export function isQuestionTool(item: Extract<TranscriptRenderItem, { kind: "tool_call" | "tool" }>): boolean {
  const tool = item.kind === "tool_call" ? item.value.Call : item.value;
  return tool.presentation?.presentation === ToolPresentationKind.ASK_QUESTION;
}

export const transcriptDetails = ["comments", "reasoning", "tools", "questions", "errors", "events"] as const;
export type TranscriptDetail = (typeof transcriptDetails)[number];
export type TranscriptSelection = Readonly<{
  conversationOnly: boolean;
  details: ReadonlySet<TranscriptDetail>;
}>;
export const detailedTranscript: TranscriptSelection = { conversationOnly: false, details: new Set() };

function noticeDetail(notice: ChatCommittedValue<"notice">): TranscriptDetail {
  return notice.severity === NoticeSeverity.ERROR ||
    notice.messageType === NoticeMessageType.ERROR_FEEDBACK ||
    notice.diagnostic?.code === "reviewer_error"
    ? "errors"
    : "events";
}

function detail(item: TranscriptRenderItem): TranscriptDetail | null {
  switch (item.kind) {
    case "user":
      return null;
    case "assistant":
      return (
        item.state === "live"
          ? item.value.Phase === "final_answer"
          : item.value.phase === AssistantPhase.FINAL
      )
        ? null
        : "comments";
    case "reasoning_trace":
      return "reasoning";
    case "tool_call":
    case "tool":
      return isQuestionTool(item) ? "questions" : "tools";
    case "reviewer_error":
      return "errors";
    case "reviewer_feedback":
      return "events";
    case "notice":
      return noticeDetail(item.value);
  }
}

export function includesTranscriptItem(selection: TranscriptSelection, item: TranscriptRenderItem): boolean {
  if (item.state === "committed" && item.row.visibility === EntryVisibility.HIDDEN) return false;
  if ((item.kind === "tool_call" || (item.kind === "tool" && item.state === "live")) && isQuestionTool(item))
    return false;
  if (!selection.conversationOnly) return true;
  const category = detail(item);
  return category === null || selection.details.has(category);
}
