import type { ChatCommittedValue, ChatTranscriptPayloadByKind } from "@/api";

import type { CommittedRow, ThinkingStatusPresentation } from "./types";

interface CommittedValues {
  user: ChatCommittedValue<"user">;
  assistant: ChatCommittedValue<"assistant">;
  tool: ChatCommittedValue<"tool">;
  tool_call: Readonly<{
    Call: ChatTranscriptPayloadByKind["tool_start"];
    Activity: ChatTranscriptPayloadByKind["tool_start"] | null;
  }>;
  reasoning_trace: ChatCommittedValue<"reasoningTrace">;
  notice: ChatCommittedValue<"notice">;
  reviewer_feedback: ChatCommittedValue<"reviewerFeedback">;
  reviewer_error: ChatCommittedValue<"reviewerError">;
}

export type TranscriptCommittedItem = {
  [Kind in keyof CommittedValues]: Readonly<{
    kind: Kind;
    state: "committed";
    key: string;
    row: CommittedRow;
    value: CommittedValues[Kind];
  }>;
}[keyof CommittedValues];

interface LiveValues {
  assistant: ChatTranscriptPayloadByKind["hydration"]["ActiveAssistants"][number];
  tool: ChatTranscriptPayloadByKind["tool_start"];
  reasoning_trace: ChatTranscriptPayloadByKind["reasoning_trace_update"];
}

type LiveItem = {
  [Kind in keyof LiveValues]: Readonly<{
    kind: Kind;
    state: "live";
    key: string;
    value: LiveValues[Kind];
  }>;
}[keyof LiveValues];

export type TranscriptProvisionalItem = LiveItem;
export type TranscriptRenderItem = TranscriptCommittedItem | TranscriptProvisionalItem;
export type TranscriptReasoningTraceItem = Extract<TranscriptRenderItem, { kind: "reasoning_trace" }>;
export type TranscriptReasoningDisplayGroup = Readonly<{
  kind: "reasoning_group";
  key: string;
  members: readonly [TranscriptReasoningTraceItem, ...TranscriptReasoningTraceItem[]];
}>;

/** The host supplies every family, including live-or-committed variants, without a fallback renderer. */
export type TranscriptRenderSlots<Output> = Readonly<{
  user(item: Extract<TranscriptRenderItem, { kind: "user" }>): Output;
  assistant(item: Extract<TranscriptRenderItem, { kind: "assistant" }>, enter: boolean): Output;
  tool(item: Extract<TranscriptRenderItem, { kind: "tool" | "tool_call" }>): Output;
  reasoning(group: TranscriptReasoningDisplayGroup): Output;
  notice(
    item: Extract<TranscriptRenderItem, { kind: "notice" | "reviewer_feedback" | "reviewer_error" }>,
  ): Output;
  thinkingStatus(presentation: ThinkingStatusPresentation | null): Output;
}>;

export function locatorKey(row: CommittedRow): string {
  return `${String(row.locator.eventSequence)}:${String(row.locator.rowOrdinal)}`;
}

export function committedItem(
  row: CommittedRow,
  key = locatorKey(row),
  activity: ChatTranscriptPayloadByKind["tool_start"] | null = null,
): TranscriptCommittedItem {
  const base = { state: "committed", key, row } as const;
  const branch = row.row;
  switch (branch.case) {
    case "user":
      return { ...base, kind: "user", value: branch.value };
    case "assistant":
      return { ...base, kind: "assistant", value: branch.value };
    case "notice":
      return { ...base, kind: "notice", value: branch.value };
    case "tool":
      return { ...base, kind: "tool", value: branch.value };
    case "toolCall":
      return {
        ...base,
        kind: "tool_call",
        value: { Call: branch.value, Activity: activity },
      };
    case "reasoningTrace":
      return { ...base, kind: "reasoning_trace", value: branch.value };
    case "reviewerFeedback":
      return { ...base, kind: "reviewer_feedback", value: branch.value };
    case "reviewerError":
      return { ...base, kind: "reviewer_error", value: branch.value };
  }
}
