import { compareRows } from "./segments";
import { committedItem, type TranscriptRenderItem } from "./renderSlots";
import { includesTranscriptItem, type TranscriptSelection } from "./selection";
import type { Gap } from "./historyGaps";
import type { CommittedRow, Segment, TranscriptDirection } from "./types";
import type { State } from "./windowState";

type ReadingOrigin = NonNullable<State["reading"]>["origin"];
type Target =
  | { kind: "message" }
  | { kind: "gap"; gap: Gap; direction: TranscriptDirection }
  | { kind: "edge"; direction: TranscriptDirection; cursor: number };

export function isMessage(kind: CommittedRow["row"]["case"]) {
  return kind === "user" || kind === "assistant";
}

function inDirection(row: CommittedRow, origin: ReadingOrigin, direction: TranscriptDirection) {
  return direction === "newer" ? compareRows(row, origin) >= 0 : compareRows(row, origin) < 0;
}

export function messageInDirection(
  row: CommittedRow,
  selection: TranscriptSelection,
  origin: ReadingOrigin,
  direction: TranscriptDirection,
) {
  return (
    isMessage(row.row.case) &&
    inDirection(row, origin, direction) &&
    includesTranscriptItem(selection, committedItem(row))
  );
}

// Check the gap on the way into a page, before accepting any message on its far
// side. Page cursors identify adjacent boundaries but do not encode row order.
function incomingGap(
  gaps: readonly Gap[],
  segment: Segment,
  origin: ReadingOrigin,
  direction: TranscriptDirection,
) {
  if (gaps.length === 0) return undefined;
  const forward = direction === "newer";
  const first = forward ? segment.entries[0] : segment.entries.at(-1);
  if (first !== undefined) {
    const order = compareRows(first, origin);
    if (forward ? order <= 0 : order >= 0) return undefined;
  }
  return gaps.find((gap) =>
    forward ? gap.rightCursor === segment.olderCursor : gap.leftCursor === segment.newerCursor,
  );
}

function targetInDirection(
  state: State,
  origin: ReadingOrigin,
  items: readonly TranscriptRenderItem[],
  direction: TranscriptDirection,
): Target | null {
  const { segments, frontier, selection, pool, gaps } = state;
  const matches = (row: CommittedRow) => messageInDirection(row, selection, origin, direction);
  const forward = direction === "newer";
  // Live content follows the resident pages, so it comes first in a reverse scan.
  const tailMatches = () =>
    frontier.newer === null &&
    (pool.some(matches) ||
      (forward && items.some((item) => item.state === "live" && item.kind === "assistant")));
  if (!forward && tailMatches()) return { kind: "message" };
  for (const segment of forward ? segments : [...segments].reverse()) {
    const gap = incomingGap(gaps, segment, origin, direction);
    if (gap !== undefined) return { kind: "gap", gap, direction: gap.read?.direction ?? direction };
    if (segment.entries.some(matches)) return { kind: "message" };
  }
  const cursor = frontier[direction];
  if (cursor !== null) return { kind: "edge", direction, cursor };
  if (forward && tailMatches()) return { kind: "message" };
  return null;
}

export function readingTarget(state: State, items: readonly TranscriptRenderItem[]): Target | null {
  const { reading } = state;
  if (reading?.seek !== "message") return null;
  return (
    targetInDirection(state, reading.origin, items, "newer") ??
    targetInDirection(state, reading.origin, items, "older")
  );
}
