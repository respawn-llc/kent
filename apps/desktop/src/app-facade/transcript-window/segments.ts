import { ContractError } from "@/api";
import { replaceEqualDeep } from "@tanstack/react-query";

import { committedItem, locatorKey } from "./renderSlots";
import type {
  CommittedRow,
  ResidentSegments,
  Segment,
  TranscriptLocator,
  TranscriptPageRequest,
} from "./types";

export function compareRows(
  left: { Locator: TranscriptLocator },
  right: { Locator: TranscriptLocator },
): number {
  return compareTranscriptLocators(left.Locator, right.Locator);
}

export function compareTranscriptLocators(left: TranscriptLocator, right: TranscriptLocator): number {
  return left.event_sequence - right.event_sequence || left.row_ordinal - right.row_ordinal;
}

export function validateSegment(segment: Segment): void {
  let previous: CommittedRow | null = null;
  for (const row of segment.entries) {
    committedItem(row);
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

function authoritativePayload(row: CommittedRow): CommittedRow {
  // Live stream correlation is absent from persisted pages, like Reasoning correlation.
  if (row.Assistant !== null) {
    const assistant = { ...row.Assistant, StreamID: null };
    delete assistant.SourceState;
    return { ...row, Assistant: assistant };
  }
  if (row.ReasoningTrace === null) return row;
  // Provisional correlation is not part of an authoritative committed Reasoning payload.
  return { ...row, ReasoningTrace: { ...row.ReasoningTrace, ProvisionalIdentity: null } };
}

export function completesNativeCall(pending: CommittedRow, completed: CommittedRow): boolean {
  return (
    pending.Kind === "tool_call" &&
    completed.Kind === "tool" &&
    compareRows(pending, completed) === 0 &&
    pending.ToolCall !== null &&
    completed.Tool !== null &&
    pending.ToolCall.ToolCallID === completed.Tool.ToolCallID &&
    pending.ToolCall.ToolName === completed.Tool.ToolName &&
    pending.ToolCall.StepID === completed.Tool.StepID &&
    pending.Integrity === completed.Integrity
  );
}

function shareRow(source: CommittedRow, incoming: CommittedRow): CommittedRow {
  if (source === incoming) return source;
  if (completesNativeCall(source, incoming)) return incoming;
  if (completesNativeCall(incoming, source)) return source;
  const previous = authoritativePayload(source);
  if (replaceEqualDeep(previous, authoritativePayload(incoming)) === previous) return source;
  const error = new ContractError("Recurrent transcript locator carries an incompatible committed payload.");
  error.cause = { locator: incoming.Locator, resident: source, incoming };
  throw error;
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
