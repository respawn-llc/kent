import { ContractError } from "@/api";

import { mergeRows, shareSegment, validateAdjacent, validateTail } from "./segments";
import { advanceGap } from "./historyGaps";
import type { TranscriptSelection } from "./selection";
import { hydratedLive } from "./live";
import {
  beginStage,
  bindStatus,
  classifyHydration,
  compactionStep,
  sameCompaction,
  activityContinues,
} from "./compaction";
import {
  admitRows,
  admitLiveFact,
  emptyState,
  exterior,
  exteriorCanGrow,
  exteriorReadTopology,
  gapBoundaries,
  gapReadAtViewport,
  install,
  messageInDirection,
  originalFrontier,
  project,
  rebasedFrontier,
  residentCount,
  residentExteriorPage,
  residentPageLimit,
  selectWindow,
  showsLive,
  trimOutsideViewport,
  updateBoundary,
  useful,
  visibleLiveRows,
  withCompactionTrim,
  type Placement,
  type State,
} from "./windowState";
import type {
  Segment,
  Hydration,
  RuntimeActivity,
  CompactionStatus,
  ResidentSegments,
  TranscriptDirection,
  TranscriptPageRequest,
  TranscriptWindowInput,
  TranscriptWindowResult,
  TranscriptWindowSnapshot,
} from "./types";

/** One mounted host owns this controller and executes its effects; no transport work happens here. */
export class TranscriptWindow {
  private openingAttempt = Symbol("transcript opening");
  private state: State;

  constructor(selection?: TranscriptSelection) {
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
        this.state = selectWindow(this.state, input.selection, this.followingTail);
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
    if (input.kind === "history-scroll") return this.pauseReading();
    if (input.kind === "observation-loss") return this.discardProvisional();
    if (input.kind === "opening-retry") return this.retryOpening();
    if ("permit" in input) return this.opening(input);
    if (input.kind === "committed-row") {
      this.state = admitRows(this.state, [input.row]);
      return { kind: "accepted", effects: [] };
    }
    if (input.kind === "live-fact") {
      this.state = admitLiveFact(this.state, input.fact);
      return { kind: "accepted", effects: [] };
    }
    return this.reduceWindowOperation(input);
  }

  private pauseReading(): TranscriptWindowResult {
    const { reading, pending } = this.state;
    if (reading === null) return { kind: "obsolete", effects: [] };
    this.state = { ...this.state, reading: { ...reading, seek: "paused" } };
    if (pending?.placement.kind !== "origin") return { kind: "obsolete", effects: [] };
    this.state = updateBoundary(
      { ...this.state, pending: null },
      pending.request.direction,
      pending.placement,
      pending.previous,
    );
    return { kind: "accepted", effects: [] };
  }

  private reduceWindowOperation(
    input: Extract<
      TranscriptWindowInput,
      | { kind: "replace-window" }
      | { kind: "edge-visit" }
      | { kind: "retry" }
      | { kind: "retry-gap" }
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
      case "retry-gap":
        return this.retryGap(input.leftCursor);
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
    const { segments, selection, pending } = this.state;
    if (pending === null) throw new ContractError("Transcript page has no admission.");
    const { direction, cursor } = input.request;
    if (input.kind === "page-failure") {
      this.state = project(
        updateBoundary({ ...this.state, pending: null }, direction, pending.placement, {
          kind: "error",
          cursor,
          error: input.error,
        }),
      );
      return { kind: "accepted", effects: [] };
    }
    validateAdjacent(input.page, input.request);
    const page = shareSegment(input.page, segments, this.state.pool);
    const hasContent = useful(page, selection);
    switch (pending.placement.kind) {
      case "gap":
        this.completeGap(page, pending.placement.leftCursor, direction, hasContent);
        break;
      case "origin":
        this.completeOrigin(page, pending, hasContent);
        break;
      case "exterior":
        this.completeExterior(page, pending, hasContent);
    }
    return { kind: "accepted", effects: [] };
  }

  private completeOrigin(page: Segment, pending: NonNullable<State["pending"]>, hasContent: boolean) {
    const { reading } = this.state;
    const state = updateBoundary(
      { ...this.state, reading: hasContent || reading === null ? null : { ...reading, seek: "message" } },
      pending.request.direction,
      pending.placement,
      pending.previous,
    );
    this.state = install(state, {
      segments: hasContent || !page.hasMoreBelow ? [page] : [],
      frontier: { older: page.olderCursor, newer: page.newerCursor },
      operation: "insert",
      admitted: page.entries,
      stagingPresentation: page.hasMoreBelow ? "preserve-live" : "page-only",
    });
  }

  private completeExterior(page: Segment, pending: NonNullable<State["pending"]>, hasContent: boolean) {
    const { segments, selection, viewport } = this.state;
    const { direction } = pending.request;
    const trimEdge = direction === "older" ? "newer" : "older";
    const history = {
      selection,
      viewport,
      live: visibleLiveRows(this.state),
      protectThinkingStatus: pending.followedLiveTail,
    };
    const resident = residentExteriorPage(this.state, page, direction, hasContent);
    const retained = resident === null ? segments : trimOutsideViewport(segments, trimEdge, history);
    if (resident !== null && !exteriorCanGrow(this.state, retained, direction)) {
      this.state = {
        ...this.state,
        pending: null,
        snapshot: {
          ...this.snapshot,
          [direction]: pending.previous,
        },
      };
      return;
    }
    const { gaps, deferredDetails, reading, ...window } = exteriorReadTopology(this.state, {
      page,
      request: pending.request,
      retained,
      resident,
      hasContent,
    });
    // A resize can expose progress while an older read is in flight. Settle the
    // reading window before the incidental visibility can keep an empty tail.
    const trimNewlyExposedTail =
      direction === "older" &&
      resident !== null &&
      viewport?.thinkingStatusVisible === true &&
      !pending.followedLiveTail;
    const trimmed = trimNewlyExposedTail
      ? trimOutsideViewport(window.segments, trimEdge, history)
      : window.segments;
    this.state = install(
      { ...this.state, trimEdge, gaps, deferredDetails, reading },
      {
        segments: trimmed,
        frontier: rebasedFrontier(window.frontier, window.segments, trimmed),
        operation: "insert",
        admitted: page.entries,
        stagingPresentation: page.hasMoreBelow ? "preserve-live" : "page-only",
      },
    );
  }

  private completeGap(
    page: Segment,
    leftCursor: number,
    direction: TranscriptDirection,
    hasContent: boolean,
  ): void {
    const { segments, gaps, frontier, trimEdge } = this.state;
    const gap = gaps.find((candidate) => candidate.leftCursor === leftCursor);
    const leftIndex = segments.findIndex((segment) => segment.newerCursor === leftCursor);
    const cursor = direction === "newer" ? page.newerCursor : page.olderCursor;
    if (gap === undefined || leftIndex < 0 || cursor === null) {
      throw new ContractError("Transcript gap request has no resident neighbors.");
    }
    const inserted = hasContent
      ? [...segments.slice(0, leftIndex + 1), page, ...segments.slice(leftIndex + 1)]
      : segments;
    const remaining = gaps.flatMap((candidate) =>
      candidate === gap ? advanceGap(gap, { direction, cursor, inserted, hasContent }) : [candidate],
    );
    const retained = this.trimResident(inserted, trimEdge);
    this.state = install(
      { ...this.state, gaps: remaining },
      {
        segments: retained,
        frontier: rebasedFrontier(frontier, inserted, retained),
        operation: "insert",
        admitted: page.entries,
        stagingPresentation: "preserve-live",
      },
    );
  }

  private trimHistory(viewport: NonNullable<State["viewport"]>): TranscriptWindowResult {
    const { segments, trimEdge, pending, frontier } = this.state;
    this.state = { ...this.state, viewport };
    if (pending !== null) return { kind: "obsolete", effects: [] };
    const reading = this.continueReading();
    if (reading !== null) return reading;
    if (viewport.rows.length === 0 && viewport.liveRowsVisible !== true)
      return { kind: "obsolete", effects: [] };
    const retained = this.trimResident(segments, trimEdge);
    if (retained !== segments) {
      this.state = install(this.state, {
        segments: retained,
        frontier: rebasedFrontier(frontier, segments, retained),
        operation: "insert",
        admitted: [],
        stagingPresentation: "preserve-live",
      });
    }
    const gap = gapReadAtViewport(this.state, viewport);
    if (gap !== null) return this.begin(gap.direction, gap.cursor, gap.placement);
    return retained === segments ? { kind: "obsolete", effects: [] } : { kind: "accepted", effects: [] };
  }

  private continueReading(): TranscriptWindowResult | null {
    const { reading, segments, frontier, selection, pool } = this.state;
    if (reading === null || reading.seek === "paused") return null;
    if (reading.seek === "origin") {
      const direction = reading.origin.page.newer === null ? "newer" : "older";
      const cursor = reading.origin.page[direction === "older" ? "newer" : "older"];
      const boundary = this.snapshot[direction];
      if (cursor !== null && boundary.kind === "idle") {
        return this.begin(direction, cursor, { kind: "origin" });
      }
      return { kind: "obsolete", effects: [] };
    }
    const message = (direction: TranscriptDirection) =>
      segments.some((segment) =>
        segment.entries.some((row) => messageInDirection(row, selection, reading.origin, direction)),
      ) ||
      (frontier.newer === null &&
        (pool.some((row) => messageInDirection(row, selection, reading.origin, direction)) ||
          (direction === "newer" &&
            this.snapshot.items.some((item) => item.state === "live" && item.kind === "assistant"))));
    for (const direction of ["newer", "older"] as const) {
      if (message(direction)) {
        this.state = { ...this.state, reading: null };
        return null;
      }
      const cursor = frontier[direction];
      if (cursor === null) continue;
      return this.snapshot[direction].kind === "idle"
        ? this.begin(direction, cursor)
        : { kind: "obsolete", effects: [] };
    }
    return null;
  }

  private trimResident(segments: ResidentSegments, edge: TranscriptDirection): ResidentSegments {
    const { selection, viewport } = this.state;
    // The active tail can show only progress while its first answer is still pending.
    const history = { selection, viewport, live: visibleLiveRows(this.state), protectThinkingStatus: true };
    const trimmed = trimOutsideViewport(segments, edge, history);
    return residentCount(trimmed, selection, history.live) <= residentPageLimit
      ? trimmed
      : trimOutsideViewport(trimmed, edge === "older" ? "newer" : "older", history);
  }

  private retry(direction: TranscriptDirection): TranscriptWindowResult {
    const boundary = this.snapshot[direction];
    if (this.state.pending !== null || boundary.kind !== "error") return { kind: "accepted", effects: [] };
    const reading = this.state.reading;
    const placement =
      reading?.seek === "origin" &&
      reading.origin.page[direction === "older" ? "newer" : "older"] === boundary.cursor
        ? ({ kind: "origin" } as const)
        : exterior;
    return this.begin(direction, boundary.cursor, placement);
  }

  private retryGap(leftCursor: number): TranscriptWindowResult {
    const read = this.state.gaps.find((gap) => gap.leftCursor === leftCursor)?.read;
    if (this.state.pending !== null || read?.boundary.kind !== "error")
      return { kind: "accepted", effects: [] };
    return this.begin(read.direction, read.boundary.cursor, { kind: "gap", leftCursor });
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
    if (this.state.reading !== null) {
      const reading = this.continueReading();
      if (reading !== null) return reading;
    }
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

  private begin(
    direction: TranscriptDirection,
    cursor: number,
    placement: Placement = exterior,
  ): TranscriptWindowResult {
    const request = { admission: Symbol("transcript edge"), direction, cursor };
    const previous =
      placement.kind !== "gap"
        ? this.snapshot[direction]
        : (this.state.gaps.find((gap) => gap.leftCursor === placement.leftCursor)?.read?.boundary ??
          ({ kind: "idle", cursor } as const));
    this.state = project(
      updateBoundary(
        {
          ...this.state,
          pending: {
            request,
            placement,
            previous,
            followedLiveTail: this.followingTail && this.state.frontier.newer === null,
          },
        },
        direction,
        placement,
        { kind: "loading", cursor },
      ),
    );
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
    const segments = appended ?? [shared];
    this.state = install(withCompactionTrim(next, appended, shared), {
      segments,
      frontier:
        appended === null
          ? originalFrontier(segments)
          : rebasedFrontier(this.state.frontier, this.state.segments, segments),
      operation: appended === null ? "replace" : "insert",
      admitted: segment.entries,
      stagingPresentation: "preserve-live",
      hydration: kind,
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
    const { selection, viewport } = this.state;
    const retained = selection.conversationOnly
      ? history.filter((segment) => useful(segment, selection))
      : history;
    return residentCount(retained, selection) >= residentPageLimit && !this.followingTail
      ? retained
      : [...trimOutsideViewport(retained, "older", { viewport, selection }), compacted];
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
    const { pending } = this.state;
    const keepAdmission = pending?.placement.kind === "gap";
    const liveWasVisible = showsLive(this.state);
    const state =
      pending === null || keepAdmission
        ? this.state
        : updateBoundary(this.state, pending.request.direction, pending.placement, pending.previous);
    const resident = state.segments;
    const tail = resident.at(-1);
    const settledTail =
      tail === undefined ||
      tail.hasMoreBelow ||
      this.state.lifecycle?.kind !== "stage" ||
      this.state.lifecycle.presentation !== "continuous-live"
        ? null
        : { ...tail, entries: mergeRows(tail.entries, this.state.pool) };
    const completed = {
      ...state,
      segments: settledTail === null ? resident : [...resident.slice(0, -1), settledTail],
      checkpoint,
      lifecycle: null,
      pool: [],
      provisional: [],
      pending: keepAdmission ? pending : null,
      snapshot: { ...state.snapshot, historyGaps: gapBoundaries(state), activeAssistants: [] },
    };
    this.state = liveWasVisible ? project(completed) : completed;
    return { kind: "accepted", effects: [{ kind: "scratch-rehydration" }] };
  }
}
