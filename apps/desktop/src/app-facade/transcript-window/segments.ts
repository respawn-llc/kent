import { committedTranscriptConflict, ContractError, sameCommittedTranscriptRow } from "@/api";

import { locatorKey } from "./renderSlots";
import type {
  CommittedRow,
  ResidentSegments,
  Segment,
  TranscriptLocator,
  TranscriptPageRequest,
} from "./types";

export function compareRows(
  left: { locator: TranscriptLocator },
  right: { locator: TranscriptLocator },
): number {
  return compareTranscriptLocators(left.locator, right.locator);
}

export function compareTranscriptLocators(left: TranscriptLocator, right: TranscriptLocator): number {
  return Number(left.eventSequence - right.eventSequence) || left.rowOrdinal - right.rowOrdinal;
}

export function validateSegment(segment: Segment): void {
  let previous: CommittedRow | null = null;
  for (const row of segment.entries) {
    if (previous !== null && compareRows(previous, row) >= 0) {
      throw new ContractError("Transcript segment locators must be unique and in committed order.");
    }
    previous = row;
  }
}

export function validateTail(segment: Segment): void {
  validateSegment(segment);
  if (segment.hasMoreBelow || segment.newerCursor !== null) {
    throw new ContractError("Transcript tail must have a closed newer boundary.");
  }
}

export function validateAdjacent(segment: Segment, request: TranscriptPageRequest): void {
  validateSegment(segment);
  const adjacent =
    request.direction === "older"
      ? segment.hasMoreBelow && segment.newerCursor === request.cursor
      : segment.hasMoreAbove && segment.olderCursor === request.cursor;
  if (!adjacent) throw new ContractError("Transcript page does not adjoin the requested edge cursor.");
}

export function completesNativeCall(pending: CommittedRow, completed: CommittedRow): boolean {
  return (
    pending.row.case === "toolCall" &&
    completed.row.case === "tool" &&
    compareRows(pending, completed) === 0 &&
    pending.row.value.toolCallId === completed.row.value.toolCallId &&
    pending.row.value.toolName === completed.row.value.toolName &&
    pending.row.value.stepId === completed.row.value.stepId &&
    pending.integrity === completed.integrity
  );
}

function shareRow(source: CommittedRow, incoming: CommittedRow): CommittedRow {
  if (source === incoming) return source;
  if (completesNativeCall(source, incoming)) return incoming;
  if (completesNativeCall(incoming, source)) return source;
  if (sameCommittedTranscriptRow(source, incoming)) return source;
  throw committedTranscriptConflict(source, incoming);
}

/** Recurrent rows reference the resident source payload, including rows about to be evicted. */
export function shareSegment(
  segment: Segment,
  resident: ResidentSegments,
  pool: readonly CommittedRow[] = [],
): Segment {
  const sources = new Map(
    mergeRows(residentRows(resident), pool).map((row) => [locatorKey(row), row] as const),
  );
  const entries = segment.entries.map((row) => {
    const source = sources.get(locatorKey(row));
    return source === undefined ? row : shareRow(source, row);
  });
  return { ...segment, entries };
}

/** Merge the bounded sorted pages; overlap has already been validated and shared. */
export function residentRows(segments: ResidentSegments): readonly CommittedRow[] {
  return segments.reduce<readonly CommittedRow[]>((rows, segment) => mergeRows(rows, segment.entries), []);
}

export function mergeRows(
  left: readonly CommittedRow[],
  right: readonly CommittedRow[],
): readonly CommittedRow[] {
  const rows: CommittedRow[] = [];
  let leftIndex = 0;
  let rightIndex = 0;
  while (leftIndex < left.length || rightIndex < right.length) {
    const first = left[leftIndex];
    const second = right[rightIndex];
    if (first === undefined) {
      return rows.concat(right.slice(rightIndex));
    }
    if (second === undefined) {
      return rows.concat(left.slice(leftIndex));
    }
    const order = compareRows(first, second);
    rows.push(order === 0 ? shareRow(first, second) : order < 0 ? first : second);
    if (order <= 0) leftIndex++;
    if (order >= 0) rightIndex++;
  }
  return rows;
}

export function rowBatch(entries: readonly CommittedRow[]): Segment {
  return { entries, olderCursor: null, hasMoreAbove: false, newerCursor: null, hasMoreBelow: false };
}
