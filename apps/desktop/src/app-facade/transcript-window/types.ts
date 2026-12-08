import type { ChatTranscriptPage, ChatTranscriptPayloadByKind, ContractError } from "@/api";

import type { TranscriptProvisionalItem, TranscriptRenderItem } from "./renderSlots";

export type CommittedRow = ChatTranscriptPayloadByKind["committed_row"];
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
/** Reducer-owned bounded read admission, independent of physical request and resident membership. */
export type TranscriptPageRequest =
  | Readonly<{ admission: symbol; kind: "edge"; direction: TranscriptDirection; cursor: number }>
  | Readonly<{ admission: symbol; kind: "latest" }>;
export type EdgePageRequest = Extract<TranscriptPageRequest, { kind: "edge" }>;
export type LatestPageRequest = Extract<TranscriptPageRequest, { kind: "latest" }>;
export type EdgePageOutcome =
  | Readonly<{ kind: "page-success"; request: EdgePageRequest; page: ChatTranscriptPage }>
  | Readonly<{ kind: "page-failure"; request: EdgePageRequest; error: Error }>;
export type LatestPageOutcome =
  | Readonly<{ kind: "page-success"; request: LatestPageRequest; page: ChatTranscriptPage }>
  | Readonly<{ kind: "page-failure"; request: LatestPageRequest; error: Error }>;
export type TranscriptPageOutcome =
  | Readonly<{ kind: "page-success"; request: TranscriptPageRequest; page: ChatTranscriptPage }>
  | Readonly<{ kind: "page-failure"; request: TranscriptPageRequest; error: Error }>;
export type TranscriptWindowInput =
  | Readonly<{ kind: "committed-row"; row: CommittedRow }>
  | Readonly<{ kind: "live-fact"; fact: TranscriptLiveFact }>
  | Readonly<{ kind: "runtime-activity"; activity: RuntimeActivity }>
  | Readonly<{ kind: "compaction-status"; status: CompactionStatus }>
  | Readonly<{ kind: "tail-following"; following: boolean }>
  | Readonly<{
      kind: "history-viewport";
      rows: readonly CommittedRow[];
      edges: Readonly<Record<TranscriptDirection, boolean>>;
    }>
  | Readonly<{ kind: "opening-success"; permit: symbol; page: ChatTranscriptPage }>
  | Readonly<{ kind: "opening-failure"; permit: symbol; error: Error }>
  | Readonly<{
      kind: "initial-hydration" | "scratch-hydration" | "reattachment-hydration";
      hydration: Hydration;
    }>
  // Direction is the latest deliberate travel direction. Only a new deliberate edge visit emits this
  // input, never layout or a settled request. Visits during a pending read are consumed, not queued.
  | Readonly<{ kind: "edge-visit"; direction: TranscriptDirection; older: boolean; newer: boolean }>
  | TranscriptPageOutcome
  | Readonly<{ kind: "latest-reload-start" }>
  | Readonly<{ kind: "observation-loss" }>
  | Readonly<{ kind: "opening-retry" }>
  | Readonly<{ kind: "retry"; direction: TranscriptDirection }>
  | Readonly<{ kind: "dispose" }>;
export type TranscriptBoundary =
  | Readonly<{ kind: "idle"; cursor: number | null }>
  | Readonly<{ kind: "loading"; cursor: number }>
  | Readonly<{ kind: "error"; cursor: number; error: Error }>;
export type TranscriptWindowSnapshot = Readonly<{
  canTrimHistory?: boolean;
  showsLive: boolean;
  thinkingStatus: ThinkingStatusPresentation | null;
  latestReloadPending: boolean;
  latestReloadFailure: Error | null;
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
  | Readonly<{ kind: "tail-installed" }>
  | Readonly<{ kind: "scratch-rehydration" }>
  | Readonly<{ kind: "page-request"; request: EdgePageRequest }>
  | Readonly<{ kind: "page-request"; request: LatestPageRequest }>
  | Readonly<{ kind: "opening-page-request"; permit: symbol }>
  | Readonly<{ kind: "opening-failed"; error: Error }>;
export type TranscriptWindowResult =
  | Readonly<{ kind: "accepted"; effects: readonly TranscriptWindowEffect[] }>
  | Readonly<{ kind: "obsolete" | "disposed"; effects: readonly [] }>
  // The host routes this to its development fail-fast / controlled release-error boundary.
  | Readonly<{ kind: "contract-failure"; error: ContractError; effects: readonly [] }>;
