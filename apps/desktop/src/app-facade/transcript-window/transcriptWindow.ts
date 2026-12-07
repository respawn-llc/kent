import { ContractError } from "@/api";

import {
  mergeRows,
  rowBatch,
  rowsWithinLatestPage,
  shareSegment,
  validateAdjacent,
  validateTail,
} from "./segments";
import { committedCorrelation, hydratedLive, reduceLive } from "./live";
import {
  beginStage,
  bindStatus,
  classifyHydration,
  compactionStep,
  sameCompaction,
  activityContinues,
} from "./compaction";
import { defersRowsForLiveRead, isOpeningInput } from "./transcriptWindowReads";
import {
  extendHistory,
  residentPageLimit,
  trimOutsideViewport,
  withCompactionTrim,
} from "./transcriptWindowHistory";
import { project } from "./transcriptWindowPresentation";
import type { State } from "./transcriptWindowState";
import type {
  EdgePageOutcome,
  EdgePageRequest,
  LatestPageOutcome,
  LatestPageRequest,
  Segment,
  CommittedRow,
  Hydration,
  RuntimeActivity,
  CompactionStatus,
  ResidentSegments,
  TranscriptBoundary,
  TranscriptDirection,
  TranscriptPageOutcome,
  TranscriptPageRequest,
  TranscriptWindowEffect,
  TranscriptWindowInput,
  TranscriptWindowResult,
  TranscriptWindowSnapshot,
} from "./types";

function isLatestPageOutcome(input: TranscriptPageOutcome): input is LatestPageOutcome {
  return input.request.kind === "latest";
}

function isEdgePageOutcome(input: TranscriptPageOutcome): input is EdgePageOutcome {
  return input.request.kind === "edge";
}

function admitRows(state: State, rows: readonly CommittedRow[]): State {
  const batch = rowBatch(rows);
  validateTail(batch);
  rows.forEach(committedCorrelation);
  if (state.segments.length === 0) {
    const shared = shareSegment(batch, state.segments, state.deferredRows);
    return project({ ...state, deferredRows: mergeRows(state.deferredRows, shared.entries) }, rows);
  }
  const shared = shareSegment(batch, state.segments);
  const tail = state.segments.at(-1);
  if (tail === undefined) return project(state, rows);
  if (tail.hasMoreBelow) {
    if (!defersRowsForLiveRead(state.pendingPage, state.pendingLatest)) return project(state, rows);
    const deferredRows = mergeRows(state.deferredRows, shared.entries);
    return project({ ...state, deferredRows }, rows);
  }
  const segments = [
    ...state.segments.slice(0, -1),
    { ...tail, entries: mergeRows(tail.entries, shared.entries) },
  ];
  return project({ ...state, segments }, rows);
}

function deferredRowsAfterInstall(state: State): readonly CommittedRow[] {
  return state.pendingLatest === null ? [] : state.deferredRows;
}

function settleLatestFailure(state: State, error: Error): State {
  return project({
    ...state,
    pendingLatest: null,
    deferredRows: state.pendingPage?.request.direction === "newer" ? state.deferredRows : [],
    snapshot: {
      ...state.snapshot,
      latestReloadFailure: error instanceof ContractError ? null : error,
    },
  });
}

const hasNoResidentPageCapacity = (
  segments: ResidentSegments,
  viewport: State["viewport"],
  direction: TranscriptDirection,
): boolean => segments.length >= residentPageLimit && viewport?.edges[direction] !== true;

type InstallationResult = Readonly<{
  state: State;
  effects: readonly TranscriptWindowEffect[];
}>;

type TailInstallation = Readonly<{
  segments: ResidentSegments;
  installed: boolean;
}>;

function installTailHandoff(
  state: State,
  segments: ResidentSegments,
  operation: "replace" | "insert",
): TailInstallation {
  const candidate = segments.at(-1);
  if (candidate === undefined || candidate.hasMoreBelow) return { segments, installed: false };
  if (operation === "insert" && candidate === state.segments.at(-1)) return { segments, installed: false };
  const handoff = rowsWithinLatestPage(candidate, state.deferredRows);
  const shared = shareSegment(candidate, state.segments, handoff);
  const tail = { ...shared, entries: mergeRows(shared.entries, handoff) };
  validateTail(tail);
  return { segments: [...segments.slice(0, -1), tail], installed: true };
}

function installedBoundary(
  state: State,
  operation: "replace" | "insert",
  direction: TranscriptDirection,
  cursor: number | null,
): TranscriptBoundary {
  const previous = state.snapshot[direction];
  if (operation === "insert" && previous.kind === "error" && previous.cursor === cursor) return previous;
  return { kind: "idle", cursor };
}

function installedLifecycle(
  state: State,
  activityPresentation: "preserve-live" | "page-only",
): State["lifecycle"] {
  if (activityPresentation === "page-only" && state.lifecycle?.kind === "stage")
    return { ...state.lifecycle, presentation: "page-only" };
  return state.lifecycle;
}

function installedSnapshot(
  state: State,
  segments: ResidentSegments,
  operation: "replace" | "insert",
  tailInstalled: boolean,
): TranscriptWindowSnapshot {
  const clearsReloadFailure = tailInstalled || operation === "replace";
  return {
    ...state.snapshot,
    latestReloadFailure: clearsReloadFailure ? null : state.snapshot.latestReloadFailure,
    canTrimHistory: segments.length >= residentPageLimit,
    older: installedBoundary(state, operation, "older", segments[0]?.olderCursor ?? null),
    newer: installedBoundary(state, operation, "newer", segments.at(-1)?.newerCursor ?? null),
    opening: { kind: "ready" },
  };
}

function installedState(
  state: State,
  installation: Readonly<{
    operation: "replace" | "insert";
    activityPresentation: "preserve-live" | "page-only";
  }>,
  tail: TailInstallation,
  latestReloadSettled: boolean,
): State {
  const replaces = installation.operation === "replace";
  const deferredRows = tail.installed || replaces ? [] : deferredRowsAfterInstall(state);
  return {
    ...state,
    segments: tail.segments,
    deferredRows,
    viewport: replaces ? null : state.viewport,
    lifecycle: installedLifecycle(state, installation.activityPresentation),
    pendingPage: replaces ? null : state.pendingPage,
    pendingLatest: latestReloadSettled || replaces ? null : state.pendingLatest,
    snapshot: installedSnapshot(state, tail.segments, installation.operation, tail.installed),
  };
}

function install(
  state: State,
  installation: Readonly<{
    segments: ResidentSegments;
    operation: "replace" | "insert";
    admitted: readonly CommittedRow[];
    activityPresentation: "preserve-live" | "page-only";
  }>,
): InstallationResult {
  const { operation, admitted, activityPresentation } = installation;
  const tail = installTailHandoff(state, installation.segments, operation);
  const latestReloadSettled = tail.installed && state.pendingLatest !== null;
  return {
    state: project(
      installedState(state, { operation, activityPresentation }, tail, latestReloadSettled),
      admitted,
    ),
    effects: latestReloadSettled ? [{ kind: "tail-installed" }] : [],
  };
}

function emptyState(opening: "loading" | "disposed"): State {
  return {
    segments: [],
    trimEdge: "older",
    viewport: null,
    deferredRows: [],
    checkpoint: null,
    activity: null,
    latestStatus: null,
    lifecycle: null,
    provisional: [],
    pendingPage: null,
    pendingLatest: null,
    snapshot: {
      canTrimHistory: false,
      showsLive: false,
      thinkingStatus: null,
      latestReloadPending: false,
      latestReloadFailure: null,
      items: [],
      activeAssistants: [],
      older: { kind: "idle", cursor: null },
      newer: { kind: "idle", cursor: null },
      opening: { kind: opening },
    },
  };
}

/** One mounted host owns this controller and executes its effects; no transport work happens here. */
export class TranscriptWindow {
  private openingAttempt = Symbol("transcript opening");
  private state = emptyState("loading");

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
      return this.reduce(input);
    } catch (error) {
      if (!(error instanceof ContractError)) throw error;
      return { kind: "contract-failure", error, effects: [] };
    }
  }

  private reduce(
    input: Exclude<TranscriptWindowInput, { kind: "dispose" } | { hydration: Hydration }>,
  ): TranscriptWindowResult {
    if (input.kind === "tail-following") {
      this.followingTail = input.following;
      return { kind: "obsolete", effects: [] };
    }
    if (input.kind === "observation-loss") return this.discardProvisional();
    if (input.kind === "opening-retry") return this.retryOpening();
    if (isOpeningInput(input)) return this.opening(input);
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
      | { kind: "latest-reload-start" }
      | { kind: "edge-visit" }
      | { kind: "retry" }
      | { kind: "page-failure" | "page-success" }
      | { kind: "runtime-activity" }
      | { kind: "compaction-status" }
      | { kind: "history-viewport" }
    >,
  ): TranscriptWindowResult {
    switch (input.kind) {
      case "latest-reload-start":
        return this.beginLatestReload();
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
      deferredRows: [],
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
    const installation = install(this.state, {
      segments: [segment],
      operation: "replace",
      admitted: segment.entries,
      activityPresentation: "page-only",
    });
    this.state = installation.state;
    return { kind: "accepted", effects: installation.effects };
  }

  private beginLatestReload(): TranscriptWindowResult {
    if (this.state.pendingLatest !== null || this.snapshot.newer.cursor === null)
      return { kind: "accepted", effects: [] };
    const request: LatestPageRequest = { admission: Symbol("latest transcript page"), kind: "latest" };
    this.state = project({
      ...this.state,
      pendingLatest: request,
      snapshot: { ...this.snapshot, latestReloadFailure: null },
    });
    return { kind: "accepted", effects: [{ kind: "page-request", request }] };
  }

  private discardProvisional(): TranscriptWindowResult {
    this.state = project({ ...this.state, provisional: [], activity: null, latestStatus: null });
    return { kind: "accepted", effects: [] };
  }

  private completePage(input: TranscriptPageOutcome): TranscriptWindowResult {
    if (!this.currentRequest(input.request)) return { kind: "obsolete", effects: [] };
    if (isLatestPageOutcome(input)) return this.completeLatestPage(input);
    if (isEdgePageOutcome(input)) return this.completeEdgePage(input);
    return { kind: "obsolete", effects: [] };
  }

  private completeLatestPage(input: LatestPageOutcome): TranscriptWindowResult {
    if (input.kind === "page-failure") {
      this.state = settleLatestFailure(this.state, input.error);
      return { kind: "accepted", effects: [] };
    }
    try {
      validateTail(input.page);
      return this.replace(input.page);
    } catch (error) {
      if (!(error instanceof ContractError)) throw error;
      this.state = settleLatestFailure(this.state, error);
      throw error;
    }
  }

  private completeEdgePage(input: EdgePageOutcome): TranscriptWindowResult {
    if (input.kind === "page-failure") {
      this.state = project({
        ...this.state,
        pendingPage: null,
        deferredRows: this.state.pendingLatest === null ? [] : this.state.deferredRows,
        snapshot: {
          ...this.snapshot,
          [input.request.direction]: { kind: "error", cursor: input.request.cursor, error: input.error },
        },
      });
      return { kind: "accepted", effects: [] };
    }
    validateAdjacent(input.page, input.request);
    const { segments, viewport } = this.state;
    if (segments.length === 0) throw new ContractError("Transcript edge request has no resident neighbor.");
    const older = input.request.direction === "older";
    const trimEdge = older ? "newer" : "older";
    const retained = trimOutsideViewport(segments, trimEdge, viewport);
    if (hasNoResidentPageCapacity(retained, viewport, input.request.direction)) {
      this.state = project({
        ...this.state,
        pendingPage: null,
        deferredRows: this.state.pendingLatest === null ? [] : this.state.deferredRows,
        snapshot: {
          ...this.snapshot,
          [input.request.direction]: { kind: "idle", cursor: input.request.cursor },
        },
      });
      return { kind: "accepted", effects: [] };
    }
    const page = shareSegment(input.page, segments);
    const installation = install(
      { ...this.state, trimEdge, pendingPage: null },
      {
        segments: extendHistory(retained, page, older),
        operation: "insert",
        admitted: input.page.entries,
        activityPresentation: input.page.hasMoreBelow ? "preserve-live" : "page-only",
      },
    );
    this.state = installation.state;
    return { kind: "accepted", effects: installation.effects };
  }

  private trimHistory(viewport: NonNullable<State["viewport"]>): TranscriptWindowResult {
    const { segments, trimEdge, pendingPage, pendingLatest } = this.state;
    if (segments.length < residentPageLimit) return { kind: "obsolete", effects: [] };
    this.state = { ...this.state, viewport };
    if (pendingPage !== null || pendingLatest !== null || viewport.rows.length === 0)
      return { kind: "obsolete", effects: [] };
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
      activityPresentation: "preserve-live",
    }).state;
    return { kind: "accepted", effects: [] };
  }

  private retry(direction: TranscriptDirection): TranscriptWindowResult {
    const boundary = this.snapshot[direction];
    if (this.state.pendingPage !== null || this.state.pendingLatest !== null || boundary.kind !== "error")
      return { kind: "accepted", effects: [] };
    return this.begin(direction, boundary.cursor);
  }

  private currentRequest(request: TranscriptPageRequest): boolean {
    const pending = request.kind === "latest" ? this.state.pendingLatest : this.state.pendingPage?.request;
    if (pending === null || pending === undefined) return false;
    if (pending.admission !== request.admission) return false;
    if (pending.kind !== request.kind) {
      throw new ContractError("Transcript page outcome must match the admitted direction and cursor.");
    }
    if (
      request.kind === "edge" &&
      pending.kind === "edge" &&
      (pending.direction !== request.direction || pending.cursor !== request.cursor)
    )
      throw new ContractError("Transcript page outcome must match the admitted direction and cursor.");
    return true;
  }

  private visit(input: Extract<TranscriptWindowInput, { kind: "edge-visit" }>): TranscriptWindowResult {
    if (this.state.pendingPage !== null || this.state.pendingLatest !== null)
      return { kind: "accepted", effects: [] };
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
    const request: EdgePageRequest = {
      admission: Symbol("transcript edge"),
      kind: "edge",
      direction,
      cursor,
    };
    this.state = project({
      ...this.state,
      pendingPage: { request, previous: this.snapshot[direction] },
      snapshot: { ...this.snapshot, [direction]: { kind: "loading", cursor } },
    });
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
    const shared = shareSegment(segment, this.state.segments);
    const compactionHydration = this.compactionHydration(kind, checkpoint, shared);
    const next = {
      ...this.state,
      checkpoint,
      lifecycle,
      provisional,
      activity: hydration.RuntimeReadModelUpdate.Activity,
      latestStatus: hydration.ActiveThinkingStatus,
    };
    const { appended } = compactionHydration;
    const installation = install(withCompactionTrim(next, appended, shared), {
      segments: appended ?? [shared],
      operation: appended === null ? "replace" : "insert",
      admitted: segment.entries,
      activityPresentation: "preserve-live",
    });
    this.state = installation.state;
    return {
      kind: "accepted",
      effects: [
        { kind: appended === null ? "hydration-replaced" : "compaction-appended" },
        ...installation.effects,
      ],
    };
  }

  private compactionHydration(
    kind: "initial-hydration" | "scratch-hydration" | "reattachment-hydration",
    checkpoint: number,
    compacted: Segment,
  ): Readonly<{ appended: ResidentSegments | null }> {
    if (kind !== "scratch-hydration" || checkpoint !== this.state.checkpoint) {
      return { appended: null };
    }
    return { appended: this.afterCompaction(compacted) };
  }

  private afterCompaction(compacted: Segment): ResidentSegments | null {
    const segments = this.state.segments;
    const tail = segments.at(-1);
    const cursor = compacted.olderCursor;
    if (tail === undefined || cursor === null) return null;
    if (tail.hasMoreBelow) return segments;
    const settledTail = tail;
    if (tail.olderCursor === cursor) {
      return [
        ...segments.slice(0, -1),
        { ...compacted, entries: mergeRows(settledTail.entries, compacted.entries) },
      ];
    }
    const previous = { ...settledTail, newerCursor: cursor, hasMoreBelow: true };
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
    this.state = project({ ...this.state, activity, lifecycle });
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
    let snapshot = this.snapshot;
    const retainAcceptedPage = this.state.pendingLatest !== null;
    if (this.state.pendingPage !== null && !retainAcceptedPage) {
      snapshot = {
        ...snapshot,
        [this.state.pendingPage.request.direction]: this.state.pendingPage.previous,
      };
    }
    this.state = project({
      ...this.state,
      checkpoint,
      lifecycle: null,
      provisional: [],
      pendingPage: retainAcceptedPage ? this.state.pendingPage : null,
      deferredRows: retainAcceptedPage ? this.state.deferredRows : [],
      snapshot: { ...snapshot, activeAssistants: [] },
    });
    return { kind: "accepted", effects: [{ kind: "scratch-rehydration" }] };
  }
}
