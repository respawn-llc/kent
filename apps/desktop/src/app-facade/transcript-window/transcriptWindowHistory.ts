import { compareRows } from "./segments";
import type { ResidentSegments, Segment, TranscriptDirection } from "./types";
import type { State } from "./transcriptWindowState";

export const residentPageLimit = 3;

function outsideViewport(
  candidate: Segment | undefined,
  edge: TranscriptDirection,
  viewport: State["viewport"],
): boolean {
  const boundary = candidate?.entries.at(edge === "older" ? -1 : 0);
  if (boundary === undefined) return true;
  if (viewport === null) return false;
  return (
    viewport.rows.length > 0 &&
    viewport.rows.every((row) =>
      edge === "older" ? compareRows(row, boundary) > 0 : compareRows(row, boundary) < 0,
    )
  );
}

export function trimOutsideViewport(
  segments: ResidentSegments,
  edge: TranscriptDirection,
  viewport: State["viewport"],
): ResidentSegments {
  let count = 0;
  while (
    segments.length - count >= residentPageLimit &&
    outsideViewport(segments.at(edge === "older" ? count : -1 - count), edge, viewport)
  )
    count++;
  if (count === 0) return segments;
  return edge === "older" ? segments.slice(count) : segments.slice(0, -count);
}

export function extendHistory(segments: ResidentSegments, page: Segment, older: boolean): ResidentSegments {
  const edge = segments.at(older ? 0 : -1);
  // A page without visible rows can advance the boundary without taking up a viewport slot.
  if (
    segments.length >= residentPageLimit &&
    edge !== undefined &&
    page.entries.every((row) => row.Visibility === "hidden")
  ) {
    return older
      ? [{ ...edge, olderCursor: page.olderCursor, hasMoreAbove: page.hasMoreAbove }, ...segments.slice(1)]
      : [
          ...segments.slice(0, -1),
          { ...edge, newerCursor: page.newerCursor, hasMoreBelow: page.hasMoreBelow },
        ];
  }
  return older ? [page, ...segments] : [...segments, page];
}

export function withCompactionTrim(state: State, pages: ResidentSegments | null, tail: Segment): State {
  return pages?.at(-1) === tail ? { ...state, trimEdge: "older" } : state;
}
