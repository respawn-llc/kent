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
import { gapStart, rebuildGaps, retainGaps, visibleGaps, type Gap } from "./historyGaps";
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
type ReadingOrigin = Readonly<{ locator: TranscriptLocator; page: Frontier }>;
type ReadingPosition = Readonly<{ origin: ReadingOrigin; seek: "message" | "origin" | "paused" }>;
export const exterior = { kind: "exterior" } as const;
const closed: Frontier = { older: null, newer: null };

export type State = Readonly<{
  selection: TranscriptSelection;
  segments: ResidentSegments;
  frontier: Frontier;
  deferredDetails: Frontier;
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
    followedLiveTail: boolean;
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
  const live = visibleLiveRows(state);
  const page = state.segments.find((segment) =>
    segmentRows(segment, live).some((row) => compareRows(row, origin) === 0),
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
    if (!viewport.rows.some((row) => compareRows(row, left) <= 0)) continue;
    // A provisional row can intersect the viewport at the start of the live tail.
    const liveTailVisible =
      viewport.liveRowsVisible === true && state.segments[index + 1]?.hasMoreBelow === false && showsLive(state);
    const reachesRight =
      liveTailVisible ||
      (right === undefined
        ? viewport.edges.newer && viewport.rows.some((row) => compareRows(row, left) === 0)
        : viewport.rows.some((row) => compareRows(row, right) >= 0));
    if (reachesRight) return gapRead(state, gap, viewport, right);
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
    // Keep useful pages available while seeking a message. Beyond the window's
    // capacity, the scan can pass details and leave their cursors for ordinary paging.
    return hasContent &&
      (residentCount(segments, selection, visibleLiveRows(state)) < residentPageLimit ||
        page.entries.some((row) => messageInDirection(row, selection, reading.origin, direction)))
      ? page
      : null;
  }
  if (hasContent) return page;
  // In Detailed, an empty transcript retains its page boundaries for ordinary navigation.
  return !selection.conversationOnly && !segments.some((segment) => useful(segment, selection))
    ? { ...page, entries: [] }
    : null;
}

export function exteriorReadTopology(
  state: State,
  {
    page,
    request: { direction, cursor: readCursor },
    retained,
    resident,
    hasContent,
  }: Readonly<{
    page: Segment;
    request: TranscriptPageRequest;
    retained: ResidentSegments;
    resident: Segment | null;
    hasContent: boolean;
  }>,
) {
  const segments =
    resident === null ? retained : direction === "older" ? [resident, ...retained] : [...retained, resident];
  const frontier = rebasedFrontier(state.frontier, state.segments, retained);
  const cursor = direction === "older" ? page.olderCursor : page.newerCursor;
  const hasDeferredDetails = state.deferredDetails[direction] === readCursor;
  const keepDeferredCursor = resident === null && (hasContent || hasDeferredDetails);
  const continuation =
    keepDeferredCursor && cursor === null
      ? reopenScannedEdge(state, direction)
      : { cursor, reading: state.reading };
  return {
    segments,
    frontier: { ...frontier, [direction]: continuation.cursor },
    reading: continuation.reading,
    // The scan's next cursor may bridge selected details even after the reader
    // moves. Keep that obligation at the edge until there are two resident neighbors.
    deferredDetails: {
      ...state.deferredDetails,
      [direction]: keepDeferredCursor ? cursor : null,
    },
    gaps:
      resident === null || !hasDeferredDetails
        ? state.gaps
        : [...state.gaps, ...visibleGaps(direction === "older" ? segments.slice(0, 2) : segments.slice(-2))],
  };
}

function reopenScannedEdge(state: State, direction: TranscriptDirection) {
  // The resident edge still addresses the details passed by the finished scan.
  const { reading } = state;
  return {
    cursor: originalFrontier(state.segments)[direction],
    reading: reading?.seek === "message" ? { ...reading, seek: "paused" as const } : reading,
  };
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

type Installation = Readonly<{
  segments: ResidentSegments;
  frontier?: Frontier;
  operation: "replace" | "insert";
  admitted: readonly CommittedRow[];
  stagingPresentation: "preserve-live" | "page-only";
  hydration?: Extract<TranscriptWindowInput, { hydration: Hydration }>["kind"];
}>;

function installedHistory(
  state: State,
  frontier: Frontier,
  { operation, hydration, segments }: Installation,
) {
  const compactionAppend = operation === "insert" && hydration === "scratch-hydration";
  const previousTail = compactionAppend ? state.segments.at(-1) : undefined;
  const gaps =
    operation === "insert"
      ? retainGaps(
          state.gaps,
          segments,
          previousTail?.hasMoreBelow === false ? previousTail.olderCursor : null,
        )
      : [];
  const preserve = compactionAppend ? "gap" : hydration === "initial-hydration" ? "exterior" : null;
  const pending =
    state.pending?.placement.kind === preserve ? matchingAdmission(state.pending, frontier, gaps) : null;
  return { gaps, pending };
}

export function install(state: State, installation: Installation): State {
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
  const { gaps, pending } = installedHistory(state, frontier, installation);
  const boundary = (direction: TranscriptDirection) =>
    rebaseBoundary(
      state.snapshot[direction],
      frontier[direction],
      pending?.placement.kind === "exterior" && pending.request.direction === direction,
      operation === "insert",
    );
  return project(
    {
      ...state,
      segments,
      frontier,
      deferredDetails: operation === "replace" ? closed : state.deferredDetails,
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

export function emptyState(opening: "loading" | "disposed", selection?: TranscriptSelection): State {
  return {
    selection: selection ?? detailedTranscript,
    segments: [],
    frontier: closed,
    deferredDetails: closed,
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

type HistoryViewport = Pick<State, "viewport" | "selection"> &
  Readonly<{
    live?: readonly CommittedRow[];
    protectThinkingStatus?: boolean;
  }>;

function outsideViewport(
  candidate: Segment | undefined,
  edge: TranscriptDirection,
  { viewport, selection, live, protectThinkingStatus }: HistoryViewport,
): boolean {
  if (
    candidate?.hasMoreBelow === false &&
    (viewport?.liveRowsVisible === true ||
      (protectThinkingStatus && viewport?.thinkingStatusVisible === true))
  ) {
    return false;
  }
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
