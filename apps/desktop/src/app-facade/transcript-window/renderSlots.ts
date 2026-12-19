import { ContractError, type ChatTranscriptPayloadByKind } from "@/api";

import type { CommittedRow, ThinkingStatusPresentation } from "./types";
import { toolDisplay, type CommittedToolDisplay, type UnfinishedToolDisplay } from "./toolDisplay";

interface CommittedValues {
  user: NonNullable<CommittedRow["User"]>;
  assistant: NonNullable<CommittedRow["Assistant"]>;
  tool: NonNullable<CommittedRow["Tool"]>;
  tool_call: Readonly<{
    Call: NonNullable<CommittedRow["ToolCall"]>;
    Activity: ChatTranscriptPayloadByKind["tool_start"] | null;
  }>;
  reasoning_trace: NonNullable<CommittedRow["ReasoningTrace"]>;
  notice: NonNullable<CommittedRow["Notice"]>;
  reviewer_feedback: NonNullable<CommittedRow["ReviewerFeedback"]>;
  reviewer_error: NonNullable<CommittedRow["ReviewerError"]>;
}

export type TranscriptCommittedItem = {
  [Kind in CommittedRow["Kind"]]: Readonly<{
    kind: Kind;
    state: "committed";
    key: string;
    row: CommittedRow;
    value: CommittedValues[Kind];
  }> &
    (Kind extends "tool"
      ? Readonly<{ display: CommittedToolDisplay }>
      : Kind extends "tool_call"
        ? Readonly<{ display: UnfinishedToolDisplay }>
        : object);
}[CommittedRow["Kind"]];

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
  }> &
    (Kind extends "tool" ? Readonly<{ display: UnfinishedToolDisplay }> : object);
}[keyof LiveValues];

export type TranscriptProvisionalItem = LiveItem;
export type TranscriptItem = TranscriptCommittedItem | TranscriptProvisionalItem;
type Renderable<Item> = Item extends { display: infer Display }
  ? Item & Readonly<{ display: Exclude<Display, { kind: "prompt" }> }>
  : Item;
export type TranscriptRenderItem = Renderable<TranscriptItem>;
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
  return `${String(row.Locator.event_sequence)}:${String(row.Locator.row_ordinal)}`;
}

function required<Value>(value: Value | null): Value {
  if (value === null) throw new ContractError("Transcript row kind must match its payload.");
  return value;
}

export function committedItem(
  row: CommittedRow,
  key = locatorKey(row),
  activity: ChatTranscriptPayloadByKind["tool_start"] | null = null,
): TranscriptCommittedItem {
  const base = { state: "committed", key, row } as const;
  switch (row.Kind) {
    case "user":
      return { ...base, kind: row.Kind, value: required(row.User) };
    case "assistant":
      return { ...base, kind: row.Kind, value: required(row.Assistant) };
    case "tool": {
      const value = required(row.Tool);
      return { ...base, kind: row.Kind, value, display: toolDisplay(value.Presentation, row) };
    }
    case "tool_call": {
      const call = required(row.ToolCall);
      return {
        ...base,
        kind: row.Kind,
        value: { Call: call, Activity: activity },
        display: toolDisplay(call.Presentation),
      };
    }
    case "reasoning_trace":
      return { ...base, kind: row.Kind, value: required(row.ReasoningTrace) };
    case "notice":
      return { ...base, kind: row.Kind, value: required(row.Notice) };
    case "reviewer_feedback":
      return { ...base, kind: row.Kind, value: required(row.ReviewerFeedback) };
    case "reviewer_error":
      return { ...base, kind: row.Kind, value: required(row.ReviewerError) };
  }
}
