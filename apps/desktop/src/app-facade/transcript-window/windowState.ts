import {
  compareRows,
  compareTranscriptLocators,
  mergeRows,
  rowBatch,
  shareSegment,
  validateTail,
} from "./segments";
import { committedItem, type TranscriptProvisionalItem } from "./renderSlots";
import { detailedTranscript, includesTranscriptItem, type TranscriptSelection } from "./selection";
import { committedCorrelation, present, reduceLive } from "./live";
import { thinkingStatus } from "./thinkingStatus";
import type { CompactionLifecycle } from "./compaction";
import type {
  Segment,
  CommittedRow,
  Hydration,
  RuntimeActivity,
  ResidentSegments,
  TranscriptBoundary,
  TranscriptDirection,
  TranscriptLocator,
  TranscriptLiveFact,
  TranscriptPageRequest,
  TranscriptWindowInput,
  TranscriptWindowSnapshot,
} from "./types";

export const residentPageLimit = 3;
// Scanning may pass empty pages. The resident segments keep their original cursors for rereads.
type Frontier = Readonly<Record<TranscriptDirection, number | null>>;
export type Placement =
  Readonly<{ kind: "exterior" | "origin" }> | Readonly<{ kind: "gap"; leftCursor: number }>;
type Gap = Readonly<{
  leftCursor: number;
  rightCursor: number;
  read: Readonly<{
    direction: TranscriptDirection;
    boundary: TranscriptBoundary;
    restartAfterRead?: true;
  }> | null;
}>;
type ReadingOrigin = Readonly<{ locator: TranscriptLocator; page: Frontier }>;
type ReadingPosition = Readonly<{ origin: ReadingOrigin; seek: "message" | "origin" | "paused" }>;
export const exterior = { kind: "exterior" } as const;
const closed: Frontier = { older: null, newer: null };

export type State = Readonly<{
  selection: TranscriptSelection;
  segments: ResidentSegments;
  frontier: Frontier;
  gaps: readonly Gap[];
  reading: ReadingPosition | null;
  trimEdge: TranscriptDirection;
  viewport: Extract<TranscriptWindowInput, { kind: "history-viewport" }> | null;
  pool: readonly CommittedRow[];
  checkpoint: number | null;
  activity: RuntimeActivity | null;
  latestStatus: Hydration["ActiveThinkingStatus"];
  lifecycle: CompactionLifecycle;
  provisional: readonly TranscriptProvisionalItem[];
  pending: Readonly<{
    request: TranscriptPageRequest;
    placement: Placement;
    previous: TranscriptBoundary;
  }> | null;
  snapshot: TranscriptWindowSnapshot;
}>;

export function showsLive(state: State): boolean {
  return (
    state.snapshot.opening.kind === "ready" &&
    state.frontier.newer === null &&
    (state.lifecycle?.kind !== "stage" || state.lifecycle.presentation === "continuous-live")
  );
}

export function useful(
  segment: Segment,
  selection: TranscriptSelection,
  live: readonly CommittedRow[] = [],
): boolean {
  return segmentRows(segment, live).some((row) => includesRow(selection, row));
}

function includesRow(selection: TranscriptSelection, row: CommittedRow): boolean {
  return includesTranscriptItem(selection, committedItem(row));
}

function segmentEdge(
  segment: Segment | undefined,
  selection: TranscriptSelection,
  edge: TranscriptDirection,
  live: readonly CommittedRow[] = [],
) {
  if (segment === undefined) return undefined;
  const rows = segmentRows(segment, live);
  if (edge === "older") return rows.find((row) => includesRow(selection, row));
  for (let index = rows.length - 1; index >= 0; index--) {
    const row = rows[index];
    if (row !== undefined && includesRow(selection, row)) return row;
  }
  return undefined;
}

function segmentRows(segment: Segment, live: readonly CommittedRow[]): readonly CommittedRow[] {
  return segment.hasMoreBelow || live.length === 0 ? segment.entries : mergeRows(segment.entries, live);
}

function countsPage(
  segment: Segment,
  selection: TranscriptSelection,
  live: readonly CommittedRow[],
): boolean {
  return !selection.conversationOnly || useful(segment, selection, live);
}

export function residentCount(
  segments: ResidentSegments,
  selection: TranscriptSelection,
  live: readonly CommittedRow[] = [],
): number {
  return segments.filter((segment) => countsPage(segment, selection, live)).length;
}

export function visibleLiveRows(state: State): readonly CommittedRow[] {
  return showsLive(state) ? state.pool : [];
}

export function originalFrontier(segments: ResidentSegments): Frontier {
  return { older: segments[0]?.olderCursor ?? null, newer: segments.at(-1)?.newerCursor ?? null };
}

export function rebasedFrontier(
  frontier: Frontier,
  before: ResidentSegments,
  after: ResidentSegments,
): Frontier {
  const original = originalFrontier(after);
  return {
    older: before[0] === after[0] ? frontier.older : original.older,
    newer: before.at(-1) === after.at(-1) ? frontier.newer : original.newer,
  };
}

function visibleGaps(segments: ResidentSegments): readonly Gap[] {
  return segments.flatMap((left, index) => {
    const right = segments[index + 1];
    if (left.newerCursor === null || right?.olderCursor == null || left.newerCursor === right.olderCursor)
      return [];
    return [{ leftCursor: left.newerCursor, rightCursor: right.olderCursor, read: null }];
  });
}

function retainGaps(gaps: readonly Gap[], segments: ResidentSegments): readonly Gap[] {
  const boundaries = visibleGaps(segments);
  return gaps.filter((gap) =>
    boundaries.some(
      (boundary) => boundary.leftCursor === gap.leftCursor && boundary.rightCursor === gap.rightCursor,
    ),
  );
}

export function gapBoundaries(state: State): NonNullable<TranscriptWindowSnapshot["historyGaps"]> {
  return state.gaps.flatMap(({ leftCursor, read }) => {
    if (read === null || read.boundary.kind === "idle") return [];
    const index = state.segments.findIndex((segment) => segment.newerCursor === leftCursor);
    if (index < 0) return [];
    const right = readableSegmentEdge(state, index + 1, "older");
    const left = right === undefined ? readableSegmentEdge(state, index, "newer") : undefined;
    const anchor = right ?? left;
    return anchor === undefined
      ? []
      : [
          {
            leftCursor,
            anchor: anchor.Locator,
            side: right === undefined ? "after" : "before",
            boundary: read.boundary,
          },
        ];
  });
}

function readableSegmentEdge(state: State, index: number, direction: TranscriptDirection) {
  return segmentEdge(state.segments[index], state.selection, direction, visibleLiveRows(state));
}

function rebaseBoundary(
  previous: TranscriptBoundary,
  cursor: number | null,
  loading: boolean,
  preserveFailure: boolean,
): TranscriptBoundary {
  if (previous.kind === "loading" && loading) return previous;
  if (previous.kind === "error" && preserveFailure && previous.cursor === cursor) return previous;
  return { kind: "idle", cursor };
}

export function updateBoundary(
  state: State,
  direction: TranscriptDirection,
  placement: Placement,
  boundary: TranscriptBoundary,
): State {
  if (placement.kind !== "gap") {
    return { ...state, snapshot: { ...state.snapshot, [direction]: boundary } };
  }
  return {
    ...state,
    gaps: state.gaps.map((gap) =>
      gap.leftCursor !== placement.leftCursor
        ? gap
        : {
            ...gap,
            read:
              gap.read?.restartAfterRead && boundary.kind === "idle"
                ? null
                : { ...gap.read, direction, boundary },
          },
    ),
  };
}

function selectedReadingPosition(state: State, selection: TranscriptSelection): ReadingPosition | null {
  const rows = state.viewport?.rows ?? [];
  if (rows.length === 0) return state.reading;
  const itRemainsVisible = state.snapshot.items.some(
    (item) =>
      item.state === "committed" &&
      includesTranscriptItem(selection, item) &&
      rows.some((row) => compareRows(row, item.row) === 0),
  );
  if (itRemainsVisible) return null;
  const origin = rows[0];
  if (origin === undefined) return null;
  const page = state.segments.find((segment) =>
    segment.entries.some((row) => compareRows(row, origin) === 0),
  );
  return page === undefined
    ? null
    : {
        origin: { locator: origin.Locator, page: { older: page.olderCursor, newer: page.newerCursor } },
        seek: "message",
      };
}

export function selectWindow(state: State, selection: TranscriptSelection, followingTail: boolean): State {
  const segments = state.segments.filter((segment) => !segment.hasMoreBelow || useful(segment, selection));
  const expanding =
    !selection.conversationOnly ||
    (state.selection.conversationOnly &&
      [...selection.details].some((detail) => !state.selection.details.has(detail)));
  const { frontier, gaps } = selectionBoundaries(state, segments, expanding);
  const pending = matchingAdmission(state.pending, frontier, gaps);
  const boundary = (direction: TranscriptDirection) =>
    rebaseBoundary(
      state.snapshot[direction],
      frontier[direction],
      pending?.request.direction === direction,
      true,
    );
  const reading =
    followingTail && state.frontier.newer === null && state.reading === null
      ? null
      : selectedReadingPosition(state, selection);
  return project({
    ...state,
    selection,
    segments,
    frontier,
    gaps,
    pending,
    reading: readingAfterSelection(reading, expanding, segments),
    snapshot: { ...state.snapshot, selection, older: boundary("older"), newer: boundary("newer") },
  });
}

function selectionBoundaries(state: State, segments: ResidentSegments, expanding: boolean) {
  const retained = retainGaps(state.gaps, segments);
  const first = segments[0];
  const last = segments.at(-1);
  if (first === undefined || last === undefined) return { frontier: state.frontier, gaps: retained };
  if (expanding) {
    return { frontier: originalFrontier(segments), gaps: rebuildGaps(segments, retained, true) };
  }
  if (segments.length === state.segments.length || state.gaps.length === 0) {
    return { frontier: state.frontier, gaps: retained };
  }
  // Hidden pages can disappear from between two visible pages. Carry any unresolved
  // gap into the resulting span, whose original cursors now define the admitted edge.
  const oldGaps = new Set(state.gaps.map(({ leftCursor }) => leftCursor));
  const crossesGap = (from: number, to: number) =>
    state.segments
      .slice(from, to)
      .some(({ newerCursor }) => newerCursor !== null && oldGaps.has(newerCursor));
  return {
    frontier: {
      older: crossesGap(0, state.segments.indexOf(first)) ? first.olderCursor : state.frontier.older,
      newer: crossesGap(state.segments.indexOf(last), state.segments.length - 1)
        ? last.newerCursor
        : state.frontier.newer,
    },
    gaps: visibleGaps(segments).flatMap((gap) => {
      const previous = retained.find(({ leftCursor }) => leftCursor === gap.leftCursor);
      if (previous !== undefined) return [previous];
      const from = state.segments.findIndex(({ newerCursor }) => newerCursor === gap.leftCursor);
      const to = state.segments.findIndex(({ olderCursor }) => olderCursor === gap.rightCursor);
      return crossesGap(from, to) ? [gap] : [];
    }),
  };
}

function rebuildGaps(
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

function gapStart(gap: Gap, direction: TranscriptDirection): number {
  return direction === "newer" ? gap.leftCursor : gap.rightCursor;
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
    const next = remaining.find(
      (candidate) => candidate.leftCursor === part.leftCursor && candidate.rightCursor === part.rightCursor,
    );
    if (next !== undefined) return [next];
    return gapStart(part, direction) === gapStart(gap, direction)
      ? [{ ...part, read: { direction, boundary: { kind: "idle", cursor: gapStart(part, direction) } } }]
      : [];
  });
}

function matchingAdmission(
  pending: State["pending"],
  frontier: Frontier,
  gaps: readonly Gap[],
): State["pending"] {
  if (pending === null) return null;
  const { placement, request } = pending;
  switch (placement.kind) {
    case "gap":
      return gaps.some(
        ({ leftCursor, read }) =>
          leftCursor === placement.leftCursor &&
          read?.direction === request.direction &&
          read.boundary.kind === "loading" &&
          read.boundary.cursor === request.cursor,
      )
        ? pending
        : null;
    case "origin":
      return pending;
    case "exterior":
      return frontier[request.direction] === request.cursor ? pending : null;
  }
}

function readingAfterSelection(
  reading: State["reading"],
  expanding: boolean,
  segments: ResidentSegments,
): State["reading"] {
  if (reading === null || !expanding) return reading;
  const { page } = reading.origin;
  return segments.some((segment) => segment.olderCursor === page.older && segment.newerCursor === page.newer)
    ? reading
    : { ...reading, seek: "origin" };
}

export function gapReadAtViewport(state: State, viewport: NonNullable<State["viewport"]>) {
  for (const gap of state.gaps) {
    if (gap.read !== null && gap.read.boundary.kind !== "idle") continue;
    const index = state.segments.findIndex((segment) => segment.newerCursor === gap.leftCursor);
    if (index < 0) continue;
    const left = readableSegmentEdge(state, index, "newer");
    const right = readableSegmentEdge(state, index + 1, "older");
    if (left === undefined) continue;
    const visible =
      viewport.rows.some((row) => compareRows(row, left) <= 0) &&
      (right === undefined
        ? viewport.edges.newer && viewport.rows.some((row) => compareRows(row, left) === 0)
        : viewport.rows.some((row) => compareRows(row, right) >= 0));
    if (visible) return gapRead(state, gap, viewport, right);
  }
  return null;
}

function gapRead(
  state: State,
  gap: Gap,
  viewport: NonNullable<State["viewport"]>,
  right: CommittedRow | undefined,
) {
  const message = viewport.rows.find((row) =>
    state.snapshot.items.some(
      (item) => item.state === "committed" && isMessage(item.kind) && compareRows(item.row, row) === 0,
    ),
  );
  const direction =
    gap.read?.direction ??
    (right !== undefined && message !== undefined && compareRows(message, right) >= 0 ? "older" : "newer");
  return {
    direction,
    cursor: gap.read?.boundary.cursor ?? gapStart(gap, direction),
    placement: { kind: "gap", leftCursor: gap.leftCursor } as const,
  };
}

function isMessage(kind: CommittedRow["Kind"]) {
  return kind === "user" || kind === "assistant";
}

export function messageInDirection(
  row: CommittedRow,
  selection: TranscriptSelection,
  origin: ReadingOrigin,
  direction: TranscriptDirection,
) {
  return (
    isMessage(row.Kind) &&
    includesRow(selection, row) &&
    (direction === "newer"
      ? compareTranscriptLocators(row.Locator, origin.locator) >= 0
      : compareTranscriptLocators(row.Locator, origin.locator) < 0)
  );
}

export function residentExteriorPage(
  state: State,
  page: Segment,
  direction: TranscriptDirection,
  hasContent: boolean,
): Segment | null {
  if (!page.hasMoreBelow) return page;
  const { reading, selection, segments } = state;
  if (reading?.seek === "message") {
    return page.entries.some((row) => messageInDirection(row, selection, reading.origin, direction))
      ? page
      : null;
  }
  if (hasContent) return page;
  // In Detailed, an empty transcript retains its page boundaries for ordinary navigation.
  return !selection.conversationOnly && !segments.some((segment) => useful(segment, selection))
    ? { ...page, entries: [] }
    : null;
}

export function gapsAfterExteriorRead(state: State, segments: ResidentSegments): State["gaps"] {
  // A position search can pass pages of included details while locating a message.
  // The resulting window can reread those details using the original neighboring cursors.
  return state.reading?.seek === "message" ? rebuildGaps(segments, state.gaps) : state.gaps;
}

export function exteriorCanGrow(state: State, retained: ResidentSegments, direction: TranscriptDirection) {
  return (
    residentCount(retained, state.selection, visibleLiveRows(state)) < residentPageLimit ||
    state.viewport?.edges[direction] === true ||
    state.reading?.seek === "message"
  );
}

export function admitLiveFact(state: State, fact: TranscriptLiveFact): State {
  if (fact.kind === "thinking_status_update") return project({ ...state, latestStatus: fact.payload });
  const finished =
    fact.kind === "step_state" &&
    fact.payload.Lifecycle === "finished" &&
    fact.payload.StepID === state.latestStatus?.StepID;
  return project({
    ...state,
    latestStatus: finished ? null : state.latestStatus,
    provisional: reduceLive(state.provisional, fact),
  });
}

export function project(state: State, admitted: readonly CommittedRow[] = []): State {
  const latestStatus =
    state.activity?.State === "awaiting_prompt" ||
    state.activity?.ActiveStep?.StepID !== state.latestStatus?.StepID
      ? null
      : state.latestStatus;
  const presentation = present({ ...state, showLive: showsLive(state) }, state.snapshot.items, admitted);
  return {
    ...state,
    latestStatus,
    provisional: presentation.provisional,
    snapshot: {
      ...state.snapshot,
      canTrimHistory:
        residentCount(state.segments, state.selection, visibleLiveRows(state)) >= residentPageLimit ||
        state.gaps.length > 0,
      historyGaps: gapBoundaries(state),
      showsLive: showsLive(state),
      items: presentation.items,
      activeAssistants: presentation.provisional.filter(
        (item): item is Extract<TranscriptProvisionalItem, { kind: "assistant" }> =>
          item.kind === "assistant" && includesTranscriptItem(state.selection, item),
      ),
      thinkingStatus: showsLive(state) ? thinkingStatus(state.activity, latestStatus) : null,
    },
  };
}

export function admitRows(state: State, rows: readonly CommittedRow[]): State {
  const batch = rowBatch(rows);
  validateTail(batch);
  rows.forEach(committedCorrelation);
  const lifecycle = state.lifecycle;
  if (lifecycle?.kind === "stage") {
    const shared = shareSegment(batch, [], lifecycle.rows);
    return { ...state, lifecycle: { ...lifecycle, rows: mergeRows(lifecycle.rows, shared.entries) } };
  }
  const shared = shareSegment(batch, state.segments, state.pool);
  const pool = mergeRows(state.pool, shared.entries);
  return project({ ...state, pool }, rows);
}

export function install(
  state: State,
  installation: Readonly<{
    segments: ResidentSegments;
    frontier?: Frontier;
    operation: "replace" | "insert";
    admitted: readonly CommittedRow[];
    stagingPresentation: "preserve-live" | "page-only";
    preserveOpeningRead?: boolean;
  }>,
): State {
  const {
    segments,
    frontier = originalFrontier(segments),
    operation,
    admitted,
    stagingPresentation,
  } = installation;
  const lifecycle =
    stagingPresentation === "page-only" && state.lifecycle?.kind === "stage"
      ? { ...state.lifecycle, presentation: "page-only" as const }
      : state.lifecycle;
  const gaps = operation === "insert" ? retainGaps(state.gaps, segments) : [];
  const pending = openingPageAdmission(state, frontier, installation.preserveOpeningRead === true);
  const boundary = (direction: TranscriptDirection) =>
    rebaseBoundary(
      state.snapshot[direction],
      frontier[direction],
      pending?.request.direction === direction,
      operation === "insert",
    );
  return project(
    {
      ...state,
      segments,
      frontier,
      gaps,
      reading: operation === "replace" ? null : state.reading,
      viewport: operation === "replace" ? null : state.viewport,
      lifecycle,
      pending,
      snapshot: {
        ...state.snapshot,
        older: boundary("older"),
        newer: boundary("newer"),
        opening: { kind: "ready" },
      },
    },
    admitted,
  );
}

function openingPageAdmission(state: State, frontier: Frontier, preserve: boolean): State["pending"] {
  const pending = state.pending;
  if (!preserve || pending?.placement.kind !== "exterior") return null;
  const { direction, cursor } = pending.request;
  return frontier[direction] === cursor ? pending : null;
}

export function emptyState(opening: "loading" | "disposed", selection?: TranscriptSelection): State {
  return {
    selection: selection ?? detailedTranscript,
    segments: [],
    frontier: closed,
    gaps: [],
    reading: null,
    trimEdge: "older",
    viewport: null,
    pool: [],
    checkpoint: null,
    activity: null,
    latestStatus: null,
    lifecycle: null,
    provisional: [],
    pending: null,
    snapshot: {
      ...(selection === undefined ? {} : { selection }),
      showsLive: false,
      thinkingStatus: null,
      items: [],
      activeAssistants: [],
      older: { kind: "idle", cursor: null },
      newer: { kind: "idle", cursor: null },
      opening: { kind: opening },
    },
  };
}

type HistoryViewport = Pick<State, "viewport" | "selection"> & Readonly<{ live?: readonly CommittedRow[] }>;

function outsideViewport(
  candidate: Segment | undefined,
  edge: TranscriptDirection,
  { viewport, selection, live }: HistoryViewport,
): boolean {
  const boundary = segmentEdge(candidate, selection, edge === "older" ? "newer" : "older", live);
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
  history: HistoryViewport,
): ResidentSegments {
  const { selection, live = [] } = history;
  let count = 0;
  let usefulCount = residentCount(segments, selection, live);
  while (
    count < segments.length &&
    usefulCount >= residentPageLimit &&
    outsideViewport(segments.at(edge === "older" ? count : -1 - count), edge, history)
  ) {
    const segment = segments[edge === "older" ? count : segments.length - 1 - count];
    if (segment !== undefined && countsPage(segment, selection, live)) usefulCount--;
    count++;
  }
  if (count === 0) return segments;
  return edge === "older" ? segments.slice(count) : segments.slice(0, -count);
}

export function extendHistory(
  segments: ResidentSegments,
  page: Segment,
  direction: TranscriptDirection,
): ResidentSegments {
  return direction === "older" ? [page, ...segments] : [...segments, page];
}

export function withCompactionTrim(state: State, pages: ResidentSegments | null, tail: Segment): State {
  if (pages?.at(-1) !== tail) return state;
  const { reading } = state;
  const previous = state.segments.at(-1);
  if (
    reading === null ||
    previous === undefined ||
    previous.hasMoreBelow ||
    reading.origin.page.newer !== null ||
    previous.olderCursor !== reading.origin.page.older ||
    previous.olderCursor === tail.olderCursor
  ) {
    return { ...state, trimEdge: "older" };
  }
  return {
    ...state,
    trimEdge: "older",
    reading: {
      ...reading,
      origin: { ...reading.origin, page: { ...reading.origin.page, newer: tail.olderCursor } },
    },
  };
}
