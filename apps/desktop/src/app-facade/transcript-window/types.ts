import type { ChatTranscriptPage, ChatTranscriptPayloadByKind, ContractError } from "@/api";

import type { TranscriptProvisionalItem, TranscriptRenderItem } from "./renderSlots";
import type { TranscriptSelection } from "./selection";

export type CommittedRow = ChatTranscriptPayloadByKind["committed_row"];
export type TranscriptLocator = CommittedRow["locator"];
export type Hydration = ChatTranscriptPayloadByKind["hydration"];
export type RuntimeActivity = ChatTranscriptPayloadByKind["runtime_read_model_update"]["Activity"];
export type CompactionStatus = ChatTranscriptPayloadByKind["compaction_status"];
type LiveFactKind =
  | "assistant_delta"
  | "assistant_source_complete"
  | "assistant_stream_abort"
  | "tool_start"
  | "tool_abort"
  | "reasoning_trace_update"
  | "reasoning_trace_reset"
  | "thinking_status_update"
  | "step_state";
export type TranscriptLiveFact = {
  [Kind in LiveFactKind]: Readonly<{ kind: Kind; payload: ChatTranscriptPayloadByKind[Kind] }>;
}[LiveFactKind];
export type Segment = Pick<
  ChatTranscriptPage,
  "entries" | "olderCursor" | "hasMoreAbove" | "newerCursor" | "hasMoreBelow"
>;
export type ResidentSegments = readonly Segment[];
export type TranscriptDirection = "older" | "newer";
/** Reducer-owned edge admission, independent of the physical request and resident membership. */
export type TranscriptPageRequest = Readonly<{
  admission: symbol;
  direction: TranscriptDirection;
  cursor: number;
}>;
export type TranscriptWindowInput =
  | Readonly<{ kind: "selection"; selection: TranscriptSelection }>
  | Readonly<{ kind: "committed-row"; row: CommittedRow }>
  | Readonly<{ kind: "live-fact"; fact: TranscriptLiveFact }>
  | Readonly<{ kind: "runtime-activity"; activity: RuntimeActivity }>
  | Readonly<{ kind: "compaction-status"; status: CompactionStatus }>
  | Readonly<{ kind: "tail-following"; following: boolean }>
  | Readonly<{ kind: "history-scroll" }>
  | Readonly<{
      kind: "history-viewport";
      rows: readonly Readonly<{ locator: TranscriptLocator }>[];
      liveRowsVisible?: true;
      thinkingStatusVisible?: true;
      edges: Readonly<Record<TranscriptDirection, boolean>>;
    }>
  | Readonly<{ kind: "opening-success"; permit: symbol; page: ChatTranscriptPage }>
  | Readonly<{ kind: "opening-failure"; permit: symbol; error: Error }>
  | Readonly<{
      kind: "initial-hydration" | "scratch-hydration" | "reattachment-hydration";
      hydration: Hydration;
    }>
  // The viewport can visit a new cursor at the same edge after a page settles.
  | Readonly<{ kind: "edge-visit"; direction: TranscriptDirection; older: boolean; newer: boolean }>
  | Readonly<{ kind: "page-success"; request: TranscriptPageRequest; page: ChatTranscriptPage }>
  | Readonly<{ kind: "page-failure"; request: TranscriptPageRequest; error: Error }>
  // The external request owner has already admitted this bounded tail.
  | Readonly<{ kind: "replace-window"; page: ChatTranscriptPage }>
  | Readonly<{ kind: "observation-loss" }>
  | Readonly<{ kind: "opening-retry" }>
  | Readonly<{ kind: "retry"; direction: TranscriptDirection }>
  | Readonly<{ kind: "retry-gap"; leftCursor: number }>
  | Readonly<{ kind: "dispose" }>;
export type TranscriptBoundary =
  | Readonly<{ kind: "idle"; cursor: number | null }>
  | Readonly<{ kind: "loading"; cursor: number }>
  | Readonly<{ kind: "error"; cursor: number; error: Error }>;
export type TranscriptWindowSnapshot = Readonly<{
  selection?: TranscriptSelection;
  canTrimHistory?: boolean;
  awaitingReadingGap?: boolean;
  historyGaps?: readonly Readonly<{
    leftCursor: number;
    anchor: TranscriptLocator;
    side: "before" | "after";
    boundary: Exclude<TranscriptBoundary, { kind: "idle" }>;
  }>[];
  showsLive: boolean;
  thinkingStatus: ThinkingStatusPresentation | null;
  items: readonly TranscriptRenderItem[];
  activeAssistants: readonly Extract<TranscriptProvisionalItem, { kind: "assistant" }>[];
  older: TranscriptBoundary;
  newer: TranscriptBoundary;
  opening: Readonly<{ kind: "loading" | "ready" | "disposed" }> | Readonly<{ kind: "error"; error: Error }>;
}>;
export type ThinkingStatusPresentation =
  | Readonly<{ kind: "working" | "compacting" | "running" | "reviewing" }>
  | Readonly<{ kind: "text"; text: string }>;
export type TranscriptWindowEffect =
  | Readonly<{ kind: "hydration-replaced" }>
  | Readonly<{ kind: "compaction-appended" }>
  | Readonly<{ kind: "scratch-rehydration" }>
  | Readonly<{ kind: "page-request"; request: TranscriptPageRequest }>
  | Readonly<{ kind: "opening-page-request"; permit: symbol }>
  | Readonly<{ kind: "opening-failed"; error: Error }>;
export type TranscriptWindowResult =
  | Readonly<{ kind: "accepted"; effects: readonly TranscriptWindowEffect[] }>
  | Readonly<{ kind: "obsolete" | "disposed"; effects: readonly [] }>
  // The host routes this to its development fail-fast / controlled release-error boundary.
  | Readonly<{ kind: "contract-failure"; error: ContractError; effects: readonly [] }>;
