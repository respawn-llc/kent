import { ContractError } from "@/api";

import { compareRows, mergeRows, rowBatch, shareSegment, validateAdjacent, validateTail } from "./segments";
import type { TranscriptProvisionalItem } from "./renderSlots";
import { detailedTranscript, includesTranscriptItem, type TranscriptSelection } from "./selection";
import { committedCorrelation, hydratedLive, present, reduceLive } from "./live";
import { thinkingStatus } from "./thinkingStatus";
import {
  beginStage,
  bindStatus,
  classifyHydration,
  compactionStep,
  sameCompaction,
  activityContinues,
  type CompactionLifecycle,
} from "./compaction";
import type {
  Segment,
  CommittedRow,
  Hydration,
  RuntimeActivity,
  CompactionStatus,
  ResidentSegments,
  TranscriptBoundary,
  TranscriptDirection,
  TranscriptPageRequest,
  TranscriptWindowInput,
  TranscriptWindowResult,
  TranscriptWindowSnapshot,
} from "./types";

const residentPageLimit = 3;
type State = Readonly<{
  selection: TranscriptSelection;
  segments: ResidentSegments;
  trimEdge: TranscriptDirection;
  viewport: Extract<TranscriptWindowInput, { kind: "history-viewport" }> | null;
  pool: readonly CommittedRow[];
  checkpoint: number | null;
  activity: RuntimeActivity | null;
  latestStatus: Hydration["ActiveThinkingStatus"];
  lifecycle: CompactionLifecycle;
  provisional: readonly TranscriptProvisionalItem[];
  pending: Readonly<{ request: TranscriptPageRequest; previous: TranscriptBoundary }> | null;
  snapshot: TranscriptWindowSnapshot;
}>;

function showsLive(state: State): boolean {
  const tail = state.segments.at(-1);
  return (
    tail !== undefined &&
    !tail.hasMoreBelow &&
    (state.lifecycle?.kind !== "stage" || state.lifecycle.presentation === "continuous-live")
  );
}

function project(state: State, admitted: readonly CommittedRow[] = []): State {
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

function admitRows(state: State, rows: readonly CommittedRow[]): State {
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

function install(
  state: State,
  installation: Readonly<{
    segments: ResidentSegments;
    operation: "replace" | "insert";
    admitted: readonly CommittedRow[];
    stagingPresentation: "preserve-live" | "page-only";
    preserveOpeningRead?: boolean;
  }>,
): State {
  const { segments, operation, admitted, stagingPresentation } = installation;
  const lifecycle =
    stagingPresentation === "page-only" && state.lifecycle?.kind === "stage"
      ? { ...state.lifecycle, presentation: "page-only" as const }
      : state.lifecycle;
  const pending = openingPageAdmission(state, segments, installation.preserveOpeningRead === true);
  function boundary(direction: TranscriptDirection, cursor: number | null): TranscriptBoundary {
    const previous = state.snapshot[direction];
    if (pending?.request.direction === direction) return previous;
    return operation === "insert" && previous.kind === "error" && previous.cursor === cursor
      ? previous
      : { kind: "idle", cursor };
  }
  return project(
    {
      ...state,
      segments,
      viewport: operation === "replace" ? null : state.viewport,
      lifecycle,
      pending,
      snapshot: {
        ...state.snapshot,
        canTrimHistory: segments.length >= residentPageLimit,
        older: boundary("older", segments[0]?.olderCursor ?? null),
        newer: boundary("newer", segments.at(-1)?.newerCursor ?? null),
        opening: { kind: "ready" },
      },
    },
    admitted,
  );
}

function openingPageAdmission(state: State, segments: ResidentSegments, preserve: boolean): State["pending"] {
  const pending = state.pending;
  if (!preserve || pending === null) return null;
  const { direction, cursor } = pending.request;
  const current = direction === "older" ? segments[0]?.olderCursor : segments.at(-1)?.newerCursor;
  return current === cursor ? pending : null;
}

function emptyState(opening: "loading" | "disposed", selection = detailedTranscript): State {
  return {
    selection,
    segments: [],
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
      selection,
      canTrimHistory: false,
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

function trimOutsideViewport(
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

function extendHistory(segments: ResidentSegments, page: Segment, older: boolean): ResidentSegments {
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

function withCompactionTrim(state: State, pages: ResidentSegments | null, tail: Segment): State {
  return pages?.at(-1) === tail ? { ...state, trimEdge: "older" } : state;
}

/** One mounted host owns this controller and executes its effects; no transport work happens here. */
export class TranscriptWindow {
  private openingAttempt = Symbol("transcript opening");
  private state: State;

  constructor(selection = detailedTranscript) {
    this.state = emptyState("loading", selection);
  }

  get openingPermit(): symbol {
    return this.openingAttempt;
  }

  get snapshot(): TranscriptWindowSnapshot {
    return this.state.snapshot;
  }

  dispatch(input: TranscriptWindowInput): TranscriptWindowResult {
    if (this.snapshot.opening.kind === "disposed") return { kind: "disposed", effects: [] };
    try {
      if (input.kind === "dispose") {
        this.state = emptyState("disposed");
        return { kind: "disposed", effects: [] };
      }
      if ("hydration" in input) {
        return this.hydrate(input.hydration, input.kind);
      }
      if (input.kind === "selection") {
        this.state = project({
          ...this.state,
          selection: input.selection,
          snapshot: { ...this.snapshot, selection: input.selection },
        });
        return { kind: "accepted", effects: [] };
      }
      return this.reduce(input);
    } catch (error) {
      if (!(error instanceof ContractError)) throw error;
      return { kind: "contract-failure", error, effects: [] };
    }
  }

  private reduce(
    input: Exclude<TranscriptWindowInput, { kind: "dispose" | "selection" } | { hydration: Hydration }>,
  ): TranscriptWindowResult {
    if (input.kind === "tail-following") {
      this.followingTail = input.following;
      return { kind: "obsolete", effects: [] };
    }
    if (input.kind === "observation-loss") return this.discardProvisional();
    if (input.kind === "opening-retry") return this.retryOpening();
    if ("permit" in input) return this.opening(input);
    if (input.kind === "committed-row") {
      this.state = admitRows(this.state, [input.row]);
      return { kind: "accepted", effects: [] };
    }
    if (input.kind === "live-fact") {
      const fact = input.fact;
      if (fact.kind === "thinking_status_update") {
        this.state = project({ ...this.state, latestStatus: fact.payload });
      } else {
        this.state = project({
          ...this.state,
          latestStatus:
            fact.kind === "step_state" &&
            fact.payload.Lifecycle === "finished" &&
            fact.payload.StepID === this.state.latestStatus?.StepID
              ? null
              : this.state.latestStatus,
          provisional: reduceLive(this.state.provisional, fact),
        });
      }
      return { kind: "accepted", effects: [] };
    }
    return this.reduceWindowOperation(input);
  }

  private reduceWindowOperation(
    input: Extract<
      TranscriptWindowInput,
      | { kind: "replace-window" }
      | { kind: "edge-visit" }
      | { kind: "retry" }
      | { kind: "page-failure" | "page-success" }
      | { kind: "runtime-activity" }
      | { kind: "compaction-status" }
      | { kind: "history-viewport" }
    >,
  ): TranscriptWindowResult {
    switch (input.kind) {
      case "replace-window":
        return this.replace(input.page);
      case "edge-visit":
        return this.visit(input);
      case "retry":
        return this.retry(input.direction);
      case "page-failure":
      case "page-success":
        return this.completePage(input);
      case "runtime-activity":
        return this.activity(input.activity);
      case "compaction-status":
        return this.compaction(input.status);
      case "history-viewport":
        return this.trimHistory(input);
    }
  }

  private opening(
    input: Extract<TranscriptWindowInput, { kind: "opening-success" | "opening-failure" }>,
  ): TranscriptWindowResult {
    if (this.snapshot.opening.kind !== "loading" || input.permit !== this.openingPermit) {
      return { kind: "obsolete", effects: [] };
    }
    if (input.kind === "opening-success") return this.replace(input.page);
    this.state = {
      ...this.state,
      snapshot: { ...this.snapshot, opening: { kind: "error", error: input.error } },
    };
    return { kind: "accepted", effects: [{ kind: "opening-failed", error: input.error }] };
  }

  private retryOpening(): TranscriptWindowResult {
    if (this.snapshot.opening.kind !== "error") return { kind: "accepted", effects: [] };
    this.openingAttempt = Symbol("transcript opening");
    this.state = {
      ...this.state,
      snapshot: { ...this.snapshot, opening: { kind: "loading" } },
    };
    return {
      kind: "accepted",
      effects: [{ kind: "opening-page-request", permit: this.openingAttempt }],
    };
  }

  private replace(segment: Segment): TranscriptWindowResult {
    validateTail(segment);
    this.state = install(this.state, {
      segments: [shareSegment(segment, this.state.segments, this.state.pool)],
      operation: "replace",
      admitted: segment.entries,
      stagingPresentation: "page-only",
    });
    return { kind: "accepted", effects: [] };
  }

  private discardProvisional(): TranscriptWindowResult {
    this.state = project({ ...this.state, provisional: [], activity: null, latestStatus: null });
    return { kind: "accepted", effects: [] };
  }

  private completePage(
    input: Extract<TranscriptWindowInput, { kind: "page-success" | "page-failure" }>,
  ): TranscriptWindowResult {
    if (!this.currentRequest(input.request)) return { kind: "obsolete", effects: [] };
    if (input.kind === "page-failure") {
      this.state = {
        ...this.state,
        pending: null,
        snapshot: {
          ...this.snapshot,
          [input.request.direction]: { kind: "error", cursor: input.request.cursor, error: input.error },
        },
      };
      return { kind: "accepted", effects: [] };
    }
    validateAdjacent(input.page, input.request);
    const { segments, viewport } = this.state;
    if (segments.length === 0) throw new ContractError("Transcript edge request has no resident neighbor.");
    const older = input.request.direction === "older";
    const trimEdge = older ? "newer" : "older";
    const retained = trimOutsideViewport(segments, trimEdge, viewport);
    if (retained.length >= residentPageLimit && viewport?.edges[input.request.direction] !== true) {
      this.state = {
        ...this.state,
        pending: null,
        snapshot: {
          ...this.snapshot,
          [input.request.direction]: { kind: "idle", cursor: input.request.cursor },
        },
      };
      return { kind: "accepted", effects: [] };
    }
    const page = shareSegment(input.page, segments, this.state.pool);
    this.state = install(
      { ...this.state, trimEdge },
      {
        segments: extendHistory(retained, page, older),
        operation: "insert",
        admitted: input.page.entries,
        stagingPresentation: input.page.hasMoreBelow ? "preserve-live" : "page-only",
      },
    );
    return { kind: "accepted", effects: [] };
  }

  private trimHistory(viewport: NonNullable<State["viewport"]>): TranscriptWindowResult {
    const { segments, trimEdge, pending } = this.state;
    if (segments.length < residentPageLimit) return { kind: "obsolete", effects: [] };
    this.state = { ...this.state, viewport };
    if (pending !== null || viewport.rows.length === 0) return { kind: "obsolete", effects: [] };
    const trimmed = trimOutsideViewport(segments, trimEdge, viewport);
    const retained =
      trimmed.length > residentPageLimit
        ? trimOutsideViewport(trimmed, trimEdge === "older" ? "newer" : "older", viewport)
        : trimmed;
    if (retained === segments) return { kind: "obsolete", effects: [] };
    this.state = install(this.state, {
      segments: retained,
      operation: "insert",
      admitted: [],
      stagingPresentation: "preserve-live",
    });
    return { kind: "accepted", effects: [] };
  }

  private retry(direction: TranscriptDirection): TranscriptWindowResult {
    const boundary = this.snapshot[direction];
    if (this.state.pending !== null || boundary.kind !== "error") return { kind: "accepted", effects: [] };
    return this.begin(direction, boundary.cursor);
  }

  private currentRequest(request: TranscriptPageRequest): boolean {
    const pending = this.state.pending?.request;
    if (pending?.admission !== request.admission) return false;
    if (pending.direction !== request.direction || pending.cursor !== request.cursor) {
      throw new ContractError("Transcript page outcome must match the admitted direction and cursor.");
    }
    return true;
  }

  private visit(input: Extract<TranscriptWindowInput, { kind: "edge-visit" }>): TranscriptWindowResult {
    if (this.state.pending !== null) return { kind: "accepted", effects: [] };
    const preferred = input.direction;
    const directions: readonly TranscriptDirection[] = [preferred, preferred === "older" ? "newer" : "older"];
    for (const direction of directions) {
      const boundary = this.snapshot[direction];
      if (input[direction] && boundary.kind === "idle" && boundary.cursor !== null) {
        return this.begin(direction, boundary.cursor);
      }
    }
    return { kind: "accepted", effects: [] };
  }

  private begin(direction: TranscriptDirection, cursor: number): TranscriptWindowResult {
    const request = { admission: Symbol("transcript edge"), direction, cursor };
    this.state = {
      ...this.state,
      pending: { request, previous: this.snapshot[direction] },
      snapshot: { ...this.snapshot, [direction]: { kind: "loading", cursor } },
    };
    return { kind: "accepted", effects: [{ kind: "page-request", request }] };
  }

  private followingTail = false;

  private hydrate(
    hydration: Hydration,
    kind: "initial-hydration" | "scratch-hydration" | "reattachment-hydration",
  ): TranscriptWindowResult {
    const segment: Segment = {
      entries: hydration.TailSegment.Entries,
      olderCursor: hydration.TailSegment.OlderCursor,
      hasMoreAbove: hydration.TailSegment.HasMoreAbove,
      newerCursor: null,
      hasMoreBelow: false,
    };
    validateTail(segment);
    const checkpoint = hydration.SessionStatus.CompactionCount;
    const reattachment = kind === "reattachment-hydration";
    if (reattachment && this.state.checkpoint !== null && checkpoint < this.state.checkpoint) {
      throw new ContractError("Reattachment completed compaction count regressed.");
    }
    const lifecycle = classifyHydration(hydration);
    const provisional = hydratedLive(hydration);
    if (reattachment && checkpoint === this.state.checkpoint) {
      const state = admitRows(
        {
          ...this.state,
          activity: hydration.RuntimeReadModelUpdate.Activity,
          latestStatus: hydration.ActiveThinkingStatus,
          provisional,
          lifecycle: null,
        },
        segment.entries,
      );
      this.state = project({ ...state, lifecycle });
      return { kind: "accepted", effects: [] };
    }
    const shared = shareSegment(segment, this.state.segments, this.state.pool);
    const next = {
      ...this.state,
      pool: [],
      checkpoint,
      lifecycle,
      provisional,
      activity: hydration.RuntimeReadModelUpdate.Activity,
      latestStatus: hydration.ActiveThinkingStatus,
    };
    const appended =
      kind === "scratch-hydration" && checkpoint === this.state.checkpoint
        ? this.afterCompaction(shared)
        : null;
    this.state = install(withCompactionTrim(next, appended, shared), {
      segments: appended ?? [shared],
      operation: appended === null ? "replace" : "insert",
      admitted: segment.entries,
      stagingPresentation: "preserve-live",
      preserveOpeningRead: kind === "initial-hydration",
    });
    return {
      kind: "accepted",
      effects: [{ kind: appended === null ? "hydration-replaced" : "compaction-appended" }],
    };
  }

  private afterCompaction(compacted: Segment): ResidentSegments | null {
    const segments = this.state.segments;
    const tail = segments.at(-1);
    const cursor = compacted.olderCursor;
    if (tail === undefined || cursor === null) return null;
    if (tail.hasMoreBelow) return segments;
    if (tail.olderCursor === cursor) return [...segments.slice(0, -1), compacted];
    const previous = { ...tail, newerCursor: cursor, hasMoreBelow: true };
    const history = [...segments.slice(0, -1), previous];
    return history.length >= residentPageLimit && !this.followingTail
      ? history
      : [...trimOutsideViewport(history, "older", this.state.viewport), compacted];
  }

  private activity(activity: RuntimeActivity): TranscriptWindowResult {
    const step = compactionStep(activity);
    const previous = this.state.lifecycle;
    if (activityContinues(previous, this.state.activity, activity)) {
      this.state = project({ ...this.state, activity });
      return { kind: "accepted", effects: [] };
    }
    const lifecycle = step === null ? null : beginStage(this.state.checkpoint, step);
    if (previous?.kind === "stage") {
      const state = admitRows({ ...this.state, lifecycle: null }, previous.rows);
      this.state = project({ ...state, activity, lifecycle });
    } else {
      this.state = project({ ...this.state, activity, lifecycle });
    }
    return { kind: "accepted", effects: [] };
  }

  private compaction(status: CompactionStatus): TranscriptWindowResult {
    let lifecycle = this.state.lifecycle;
    if (lifecycle === null) {
      if (status.State === "completed" && status.Count === this.state.checkpoint) {
        return { kind: "obsolete", effects: [] };
      }
      throw new ContractError("Compaction status has no active attempt.");
    }
    if (lifecycle.kind === "reflected") {
      if (status.State === "started") {
        const step = this.state.activity === null ? null : compactionStep(this.state.activity);
        if (step === null) throw new ContractError("Compaction begin requires active Runtime Activity.");
        lifecycle = beginStage(this.state.checkpoint, step);
      } else {
        if (!sameCompaction(lifecycle.facts, status)) {
          throw new ContractError("Compaction status does not match the hydration-reflected completion.");
        }
        if (status.State === "completed") this.state = { ...this.state, lifecycle: null };
        return { kind: "accepted", effects: [] };
      }
    }
    const attempt = bindStatus(lifecycle.attempt, status);
    if (status.State === "completed") return this.completeCompaction(status.Count);
    this.state = { ...this.state, lifecycle: { ...lifecycle, attempt } };
    return { kind: "accepted", effects: [] };
  }

  private completeCompaction(checkpoint: number): TranscriptWindowResult {
    const pending = this.state.pending;
    const liveWasVisible = showsLive(this.state);
    let snapshot = this.snapshot;
    if (pending !== null) snapshot = { ...snapshot, [pending.request.direction]: pending.previous };
    const resident = this.state.segments;
    const tail = resident.at(-1);
    const settledTail =
      tail === undefined ||
      tail.hasMoreBelow ||
      this.state.lifecycle?.kind !== "stage" ||
      this.state.lifecycle.presentation !== "continuous-live"
        ? null
        : { ...tail, entries: mergeRows(tail.entries, this.state.pool) };
    const completed = {
      ...this.state,
      segments: settledTail === null ? resident : [...resident.slice(0, -1), settledTail],
      checkpoint,
      lifecycle: null,
      pool: [],
      provisional: [],
      pending: null,
      snapshot: { ...snapshot, activeAssistants: [] },
    };
    this.state = liveWasVisible ? project(completed) : completed;
    return { kind: "accepted", effects: [{ kind: "scratch-rehydration" }] };
  }
}
