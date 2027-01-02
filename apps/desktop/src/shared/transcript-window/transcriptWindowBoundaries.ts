import type { TranscriptDirection, TranscriptWindowSnapshot } from "@/app-facade";
import type { VirtualizedInfiniteListBoundaryState } from "@/ui";

export type BoundaryCopy = Readonly<{
  retryLabel: string;
  errorMessage: (error: Error) => string;
}>;

export function windowEdges(snapshot: TranscriptWindowSnapshot | null) {
  return {
    olderAvailable: snapshot !== null && snapshot.older.cursor !== null,
    newerAvailable: snapshot !== null && snapshot.newer.cursor !== null,
    older: snapshot?.older ?? null,
    newer: snapshot?.newer ?? null,
    opening: snapshot?.opening.kind ?? "local",
    readingPage: isReadingPage(snapshot),
    thinkingStatus: snapshot?.thinkingStatus ?? null,
  } as const;
}

function isReadingPage(snapshot: TranscriptWindowSnapshot | null): boolean {
  // Both exterior edges share admission with any read between resident pages.
  return (
    snapshot !== null &&
    (snapshot.older.kind === "loading" ||
      snapshot.newer.kind === "loading" ||
      snapshot.historyGaps?.some(({ boundary }) => boundary.kind === "loading") === true)
  );
}

export function transcriptPagination(boundary: TranscriptWindowSnapshot["older"] | null) {
  return {
    available: boundary !== null && boundary.cursor !== null && boundary.kind !== "error",
    key: boundary?.cursor?.toString(),
  };
}

export function transcriptBoundary(
  boundary: TranscriptWindowSnapshot[TranscriptDirection] | null,
  copy: BoundaryCopy,
  onRetry: () => void,
): VirtualizedInfiniteListBoundaryState | undefined {
  if (boundary?.kind === "loading") return { state: "loading" };
  if (boundary?.kind !== "error") return undefined;
  return { state: "error", message: copy.errorMessage(boundary.error), retryLabel: copy.retryLabel, onRetry };
}
