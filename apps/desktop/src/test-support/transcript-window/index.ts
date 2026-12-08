import type { ChatTranscriptPage, ChatTranscriptPayloadByKind } from "@/api";
export { readWireUser } from "./wireUser";

import type { TranscriptPageRequest, TranscriptWindow, TranscriptWindowInput } from "@/app-facade";

type PagedTranscriptHistoryStep =
  | Readonly<{ kind: "page"; page: ChatTranscriptPage }>
  | Readonly<{ kind: "viewport"; input: Extract<TranscriptWindowInput, { kind: "history-viewport" }> }>;

function rows(start: number, end: number): ChatTranscriptPage["entries"] {
  return Array.from({ length: end - start + 1 }, (_, index) => row(start + index));
}

export function row(sequence: number): ChatTranscriptPayloadByKind["committed_row"] {
  return {
    Kind: "user",
    Locator: { event_sequence: sequence, row_ordinal: 1 },
    Visibility: "ongoing",
    Integrity: 0,
    User: { Text: `Message ${String(sequence)}`, QueueItemIDs: [] },
    Assistant: null,
    Tool: null,
    ToolCall: null,
    ReasoningTrace: null,
    Notice: null,
    ReviewerFeedback: null,
    ReviewerError: null,
  };
}

export function page(
  entries: ChatTranscriptPage["entries"],
  olderCursor: number | null,
  newerCursor: number | null = null,
): ChatTranscriptPage {
  return {
    sessionID: "session",
    latestRollbackCandidate: null,
    entries,
    olderCursor,
    newerCursor,
    hasMoreAbove: olderCursor !== null,
    hasMoreBelow: newerCursor !== null,
  };
}

export function pagedTranscriptHistory(): Readonly<{
  initialPage: ChatTranscriptPage;
  steps: readonly PagedTranscriptHistoryStep[];
}> {
  return {
    initialPage: page(rows(61, 80), 800),
    steps: [
      { kind: "page", page: page(rows(41, 60), 600, 800) },
      { kind: "page", page: page(rows(21, 40), 400, 600) },
      {
        kind: "viewport",
        input: { kind: "history-viewport", edges: { older: false, newer: false }, rows: [row(45), row(46)] },
      },
      { kind: "page", page: page(rows(1, 20), 200, 400) },
      {
        kind: "viewport",
        input: { kind: "history-viewport", edges: { older: true, newer: true }, rows: [row(1), row(45)] },
      },
    ],
  };
}

export function loadPagedTranscriptHistory(
  window: TranscriptWindow,
  openInitial: (initialPage: ChatTranscriptPage) => void,
): void {
  const history = pagedTranscriptHistory();
  openInitial(history.initialPage);
  for (const step of history.steps) {
    if (step.kind === "page") {
      window.dispatch({ kind: "page-success", request: visit(window, "older"), page: step.page });
    } else {
      window.dispatch(step.input);
    }
  }
}

export function visit(
  window: TranscriptWindow,
  direction: "older" | "newer",
): Extract<TranscriptPageRequest, { kind: "edge" }> {
  const effect = window.dispatch({ kind: "edge-visit", direction, older: true, newer: true }).effects[0];
  if (effect?.kind !== "page-request" || effect.request.kind !== "edge")
    throw new Error("Expected an edge page request.");
  return effect.request;
}

export function sequences(window: TranscriptWindow): number[] {
  return window.snapshot.items.flatMap((item) => ("row" in item ? [item.row.Locator.event_sequence] : []));
}

export const idle: ChatTranscriptPayloadByKind["runtime_read_model_update"]["Activity"] = {
  State: "registered_idle",
  ActiveStep: null,
  Reviewer: "inactive",
  QueueAccepting: true,
  DiagnosticRecovery: false,
};

export function hydration(
  entries: ChatTranscriptPage["entries"],
  count = 0,
  activity = idle,
  compaction: ChatTranscriptPayloadByKind["compaction_status"] | null = null,
): ChatTranscriptPayloadByKind["hydration"] {
  return {
    ConnectionReplacement: null,
    SessionIdentity: {
      Category: "main",
      ShortID: null,
      SessionID: "session",
      SessionName: null,
      ExecutionTarget: null,
    },
    SessionStatus: {
      ReviewerFrequency: "off",
      ReviewerEnabled: false,
      AutoCompactionEnabled: true,
      QuestionsEnabled: true,
      FastModeAvailable: false,
      FastModeEnabled: false,
      ThinkingLevel: "medium",
      CompactionMode: "local",
      CompactionCount: count,
      Workflow: null,
    },
    RuntimeReadModelUpdate: {
      Version: { Epoch: "epoch", Generation: 1, Sequence: 1 },
      Activity: activity,
    },
    TailSegment: { Entries: entries, OlderCursor: 300, HasMoreAbove: true },
    ActiveAssistants: [],
    ActiveThinkingStatus: null,
    ActiveReasoningTraces: [],
    InFlightTools: [],
    ActiveStep: null,
    ActiveCompaction: compaction,
    PendingPrompts: [],
    BackgroundActivities: [],
    ContextUsage: null,
    GoalStatus: null,
  };
}
