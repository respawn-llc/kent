import type { TranscriptProvisionalItem } from "./renderSlots";
import type { CompactionLifecycle } from "./compaction";
import type { PendingPageRead } from "./transcriptWindowReads";
import type {
  CommittedRow,
  Hydration,
  LatestPageRequest,
  ResidentSegments,
  RuntimeActivity,
  TranscriptDirection,
  TranscriptWindowInput,
  TranscriptWindowSnapshot,
} from "./types";

export type State = Readonly<{
  segments: ResidentSegments;
  trimEdge: TranscriptDirection;
  viewport: Extract<TranscriptWindowInput, { kind: "history-viewport" }> | null;
  // Rows received before the first page or during one read that returns to the live end.
  deferredRows: readonly CommittedRow[];
  checkpoint: number | null;
  activity: RuntimeActivity | null;
  latestStatus: Hydration["ActiveThinkingStatus"];
  lifecycle: CompactionLifecycle;
  provisional: readonly TranscriptProvisionalItem[];
  pendingPage: PendingPageRead | null;
  pendingLatest: LatestPageRequest | null;
  snapshot: TranscriptWindowSnapshot;
}>;
