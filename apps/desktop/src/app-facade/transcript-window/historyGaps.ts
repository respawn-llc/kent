import { compareRows } from "./segments";
import type {
  CommittedRow,
  ResidentSegments,
  TranscriptBoundary,
  TranscriptDirection,
  TranscriptWindowInput,
} from "./types";

export type Gap = Readonly<{
  leftCursor: number;
  rightCursor: number;
  read: Readonly<{
    direction: TranscriptDirection;
    boundary: TranscriptBoundary;
    restartAfterRead?: true;
  }> | null;
}>;

export function visibleGaps(segments: ResidentSegments): readonly Gap[] {
  return segments.flatMap((left, index) => {
    const right = segments[index + 1];
    if (left.newerCursor === null || right?.olderCursor == null || left.newerCursor === right.olderCursor)
      return [];
    return [{ leftCursor: left.newerCursor, rightCursor: right.olderCursor, read: null }];
  });
}

function sameGap(left: Gap, right: Gap): boolean {
  return left.leftCursor === right.leftCursor && left.rightCursor === right.rightCursor;
}

export function retainGaps(
  gaps: readonly Gap[],
  segments: ResidentSegments,
  previousTailStart: number | null = null,
): readonly Gap[] {
  const boundaries = visibleGaps(segments);
  return gaps.flatMap((gap) => {
    const boundary = boundaries.find(({ leftCursor }) => leftCursor === gap.leftCursor);
    if (boundary === undefined) return [];
    if (sameGap(boundary, gap)) return [gap];
    if (gap.rightCursor !== previousTailStart) return [];
    // Dropping the hidden former tail extends this gap. A newer read still
    // starts from the same resident page; an older read loses its starting page.
    return [{ ...boundary, read: gap.read?.direction === "newer" ? gap.read : null }];
  });
}

export function rebuildGaps(
  segments: ResidentSegments,
  retained: readonly Gap[],
  selectionExpanded = false,
): readonly Gap[] {
  return visibleGaps(segments).map((gap) => {
    const previous = retained.find((candidate) => candidate.leftCursor === gap.leftCursor)?.read;
    if (previous?.boundary.kind !== "error" && previous?.boundary.kind !== "loading") return gap;
    return {
      ...gap,
      read:
        selectionExpanded && previous.boundary.cursor !== gapStart(gap, previous.direction)
          ? { ...previous, restartAfterRead: true }
          : previous,
    };
  });
}

export function gapStart(gap: Gap, direction: TranscriptDirection): number {
  return direction === "newer" ? gap.leftCursor : gap.rightCursor;
}

export function viewportSpansGap(
  { rows, edges, liveRowsVisible }: Extract<TranscriptWindowInput, { kind: "history-viewport" }>,
  left: CommittedRow,
  right: CommittedRow | undefined,
  liveTail: boolean,
): boolean {
  if (!rows.some((row) => compareRows(row, left) <= 0)) return false;
  // The start of a provisional row can be visible before the viewport reaches the end.
  if (liveTail && liveRowsVisible === true) return true;
  return right === undefined
    ? edges.newer && rows.some((row) => compareRows(row, left) === 0)
    : rows.some((row) => compareRows(row, right) >= 0);
}

export function advanceGap(
  gap: Gap,
  {
    direction,
    cursor,
    inserted,
    hasContent,
  }: Readonly<{
    direction: TranscriptDirection;
    cursor: number;
    inserted: ResidentSegments;
    hasContent: boolean;
  }>,
): readonly Gap[] {
  const remaining =
    cursor === gapStart(gap, direction === "newer" ? "older" : "newer")
      ? []
      : [
          {
            leftCursor: hasContent && direction === "newer" ? cursor : gap.leftCursor,
            rightCursor: hasContent && direction === "older" ? cursor : gap.rightCursor,
            read: { direction, boundary: { kind: "idle" as const, cursor } },
          },
        ];
  if (!gap.read?.restartAfterRead) return remaining;
  if (!hasContent) return [{ ...gap, read: null }];
  // The admitted page still belongs to this gap. Its insertion splits off any
  // earlier pages skipped under the previous selection, with their original cursors.
  return visibleGaps(inserted).flatMap((part) => {
    const next = remaining.find((candidate) => sameGap(candidate, part));
    if (next !== undefined) return [next];
    return gapStart(part, direction) === gapStart(gap, direction)
      ? [{ ...part, read: { direction, boundary: { kind: "idle", cursor: gapStart(part, direction) } } }]
      : [];
  });
}
