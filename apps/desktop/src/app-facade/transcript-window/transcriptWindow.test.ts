import { describe, expect, it } from "bun:test";

import {
  AssistantPhase,
  EntryVisibility,
  NoticeMessageType,
  NoticeReason,
  NoticeSeverity,
  type ChatTranscriptPage,
  type ChatTranscriptPayloadByKind,
} from "@/api";
import {
  committed,
  hydration,
  idle,
  page,
  row,
  sequences,
  userWithUnknownField,
  visit,
} from "@/test-support/transcript-window";

import { TranscriptWindow, type TranscriptPageRequest, type TranscriptWindowResult } from "./index";

function open(window: TranscriptWindow, tail: ChatTranscriptPage): void {
  expect(window.dispatch({ kind: "opening-success", permit: window.openingPermit, page: tail }).kind).toBe(
    "accepted",
  );
}

function command(sequence: number): ChatTranscriptPage["entries"][number] {
  return committed(sequence, {
    case: "toolCall",
    value: { stepId: "import", toolCallId: `inventory-${String(sequence)}`, toolName: "read_file" },
  });
}

function errorRow(sequence: number): ChatTranscriptPage["entries"][number] {
  return committed(sequence, {
    case: "notice",
    value: {
      reason: NoticeReason.RUNTIME_DIAGNOSTIC,
      severity: NoticeSeverity.ERROR,
      diagnostic: { code: "fixture", detail: "Invalid inventory manifest" },
    },
  });
}

function pageRequest(result: TranscriptWindowResult): TranscriptPageRequest | undefined {
  for (const effect of result.effects) {
    if (effect.kind === "page-request") return effect.request;
  }
  return undefined;
}

function onlyHistoryRetry(window: TranscriptWindow, cursor: number, error: Error) {
  const { older, newer, historyGaps } = window.snapshot;
  const retries = [
    { boundary: older, action: { kind: "retry", direction: "older" } as const },
    { boundary: newer, action: { kind: "retry", direction: "newer" } as const },
    ...(historyGaps ?? []).map(({ leftCursor, boundary }) => ({
      boundary,
      action: { kind: "retry-gap", leftCursor } as const,
    })),
  ].filter(({ boundary }) => boundary.kind === "error");
  expect(retries).toHaveLength(1);
  const retry = retries[0];
  if (retry === undefined) throw new Error("Expected an actionable history failure.");
  expect(retry.boundary).toMatchObject({ cursor, error });
  return retry.action;
}

function historyReads(window: TranscriptWindow, pages: readonly ChatTranscriptPage[]) {
  const deliver = (request: TranscriptPageRequest, page: ChatTranscriptPage) =>
    window.dispatch({ kind: "page-success", request, page });
  const viewport = (rows: ChatTranscriptPage["entries"], edges = { older: false, newer: false }) =>
    pageRequest(window.dispatch({ kind: "history-viewport", rows, edges }));
  const edge = (direction: TranscriptPageRequest["direction"]) =>
    pageRequest(window.dispatch({ kind: "edge-visit", direction, older: true, newer: true }));
  const adjacentPage = ({ direction, cursor }: TranscriptPageRequest) => {
    const side = direction === "newer" ? "olderCursor" : "newerCursor";
    const adjacent = pages.find((candidate) => candidate[side] === cursor);
    if (adjacent === undefined)
      throw new Error(`Unknown inventory history read: ${direction}(${String(cursor)})`);
    return adjacent;
  };
  const settle = (nextRead: () => TranscriptPageRequest | undefined, admitted?: TranscriptPageRequest) => {
    let request = admitted;
    for (let remaining = pages.length; remaining > 0; remaining--) {
      request ??= nextRead();
      if (request === undefined) return;
      const result = deliver(request, adjacentPage(request));
      expect(result.kind).toBe("accepted");
      request = pageRequest(result);
    }
  };
  return { deliver, viewport, edge, adjacentPage, settle };
}

describe("bounded transcript window", () => {
  it("reuses a committed row when a later page carries different unknown protobuf fields", () => {
    const resident = userWithUnknownField(30, 1);
    const incoming = userWithUnknownField(30, 2);
    const window = new TranscriptWindow();
    open(window, page([resident], null));
    const visible = window.snapshot.items[0];

    expect(window.dispatch({ kind: "replace-window", page: page([incoming], null) }).kind).toBe("accepted");
    expect(window.snapshot.items[0]).toBe(visible);
  });

  it("retains both conflicting payloads as diagnostic evidence without replacing resident rows", () => {
    const window = new TranscriptWindow();
    const resident = row(30);
    open(window, page([resident], null));
    const incoming = row(30, { text: "changed" });
    const before = window.snapshot;
    const result = window.dispatch({ kind: "replace-window", page: page([incoming], null) });
    expect(result.kind).toBe("contract-failure");
    if (result.kind !== "contract-failure") throw new Error("Expected conflicting payload rejection");
    expect(JSON.parse(JSON.stringify(result.error.cause))).toMatchObject({
      locator: { eventSequence: "30", rowOrdinal: 1 },
      resident: { user: { text: resident.row.value.text } },
      incoming: { user: { text: incoming.row.value.text } },
    });
    expect(window.snapshot).toBe(before);
  });

  it("finishes a live stream when its persisted completed row arrived first", () => {
    const window = new TranscriptWindow();
    const completed = committed(30, {
      case: "assistant",
      value: { stepId: "step", phase: AssistantPhase.COMMENTARY, text: "Finished" },
    });
    open(window, page([completed], null));
    window.dispatch({
      kind: "live-fact",
      fact: {
        kind: "assistant_delta",
        payload: {
          StepID: "step",
          StreamID: "stream",
          Phase: "commentary",
          Delta: "Finished",
        },
      },
    });
    expect(
      window.dispatch({
        kind: "committed-row",
        row: {
          ...completed,
          row: { case: "assistant", value: { ...completed.row.value, streamId: "stream" } },
        },
      }).kind,
    ).toBe("accepted");
    expect(window.snapshot.items).toHaveLength(1);
    expect(window.snapshot.items[0]).toMatchObject({
      kind: "assistant",
      state: "committed",
      value: { text: completed.row.value.text },
    });
  });

  it("can revisit streamed assistant history when persisted pages omit live stream correlation", () => {
    const window = new TranscriptWindow();
    const streamed = committed(40, {
      case: "assistant",
      value: { stepId: "step", streamId: "stream", phase: AssistantPhase.COMMENTARY, text: "Finished" },
    });
    const persisted = {
      ...streamed,
      row: { case: "assistant", value: { ...streamed.row.value, streamId: undefined } },
    } as const;
    open(window, page([row(30)], 300));
    expect(window.dispatch({ kind: "committed-row", row: streamed }).kind).toBe("accepted");
    expect(
      window.dispatch({
        kind: "page-success",
        request: visit(window, "older"),
        page: page([row(20)], 200, 300),
      }).kind,
    ).toBe("accepted");
    expect(
      window.dispatch({
        kind: "page-success",
        request: visit(window, "older"),
        page: page([row(10)], null, 200),
      }).kind,
    ).toBe("accepted");
    window.dispatch({
      kind: "history-viewport",
      edges: { older: false, newer: false },
      rows: [row(10), row(20)],
    });
    expect(
      window.dispatch({
        kind: "page-success",
        request: visit(window, "newer"),
        page: page([row(30), persisted], 300),
      }).kind,
    ).toBe("accepted");
    expect(window.snapshot.items.filter((item) => item.kind === "assistant")).toHaveLength(1);
    expect(
      window.dispatch({
        kind: "replace-window",
        page: page(
          [
            {
              ...persisted,
              row: { case: "assistant", value: { ...persisted.row.value, text: "Different content" } },
            },
          ],
          200,
        ),
      }).kind,
    ).toBe("contract-failure");
  });

  it("keeps a third page until the viewport passes it", () => {
    const window = new TranscriptWindow();
    open(window, page([row(30)], 300));
    window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([row(20)], 200, 300),
    });
    window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([row(10)], null, 200),
    });
    window.dispatch({
      kind: "history-viewport",
      edges: { older: false, newer: false },
      rows: [row(20), row(30)],
    });
    expect(sequences(window)).toEqual([10, 20, 30]);
    window.dispatch({
      kind: "history-viewport",
      edges: { older: false, newer: false },
      rows: [row(10), row(20)],
    });
    expect(sequences(window)).toEqual([10, 20]);
    expect(window.snapshot.newer.cursor).toBe(300);
    window.dispatch({ kind: "page-success", request: visit(window, "newer"), page: page([row(30)], 300) });
    window.dispatch({
      kind: "history-viewport",
      edges: { older: false, newer: false },
      rows: [row(10), row(20), row(30)],
    });
    expect(sequences(window)).toEqual([10, 20, 30]);
    window.dispatch({
      kind: "history-viewport",
      edges: { older: false, newer: false },
      rows: [row(20), row(30)],
    });
    expect(sequences(window)).toEqual([20, 30]);
    expect(window.snapshot.older.cursor).toBe(200);
  });

  it.each(["scrolls away", "waits in place"] as const)(
    "keeps a selected error reachable when the reader %s during a search for the next message",
    (reader) => {
      const firstCommand = command(11);
      const nextCommand = command(20);
      const next = row(40);
      const messages = Array.from({ length: 9 }, (_, index) => row(index + 1));
      const previous = row(10);
      const oldest = page([...messages, previous, firstCommand], null, 100);
      const commands = page([nextCommand, command(21), command(22)], 100, 200);
      const errorPage = page([errorRow(30)], 200, 300);
      const tail = page([next, row(41), row(42)], 300);
      const pages = [oldest, commands, errorPage, tail];

      const window = new TranscriptWindow({
        conversationOnly: true,
        details: new Set(["errors", "tools"]),
      });
      const { deliver, viewport, adjacentPage, settle } = historyReads(window, pages);

      open(window, tail);
      expect(deliver(visit(window, "older"), errorPage).kind).toBe("accepted");
      expect(sequences(window)).toContain(30);
      expect(deliver(visit(window, "older"), commands).kind).toBe("accepted");
      viewport([nextCommand]);
      expect(deliver(visit(window, "older"), oldest).kind).toBe("accepted");
      viewport([firstCommand, nextCommand]);
      expect(sequences(window)).toContain(11);
      expect(sequences(window)).toContain(20);

      window.dispatch({
        kind: "selection",
        selection: { conversationOnly: true, details: new Set(["errors"]) },
      });
      // Serve intervening pages but hold the next message's page while the reader can still move.
      let pending: TranscriptPageRequest | undefined;
      for (let remaining = pages.length; remaining > 0; remaining--) {
        const request = viewport([]);
        if (request === undefined) break;
        const adjacent = adjacentPage(request);
        if (adjacent === tail) {
          pending = request;
          break;
        }
        expect(deliver(request, adjacent).kind).toBe("accepted");
      }
      if (pending === undefined) throw new Error("Expected the next messages to be loading.");
      if (reader === "scrolls away") {
        window.dispatch({ kind: "history-scroll" });
        viewport([row(5), row(6)]);
      }
      expect(deliver(pending, tail).kind).toBe("accepted");

      // Move from the earlier message to the newly loaded one and serve adjacent reads.
      settle(() => viewport([previous, next]));
      expect(sequences(window).filter((sequence) => sequence >= 10 && sequence <= 40)).toEqual([10, 30, 40]);
    },
  );

  it.each(["taller than the viewport", "at the newer edge"] as const)(
    "loads a selected tool between a visible message and a streaming final answer %s",
    (answerPosition) => {
      const first = row(1);
      const last = row(2);
      const tool = command(20);
      const toolPage = page([tool], 100, 300);
      const carryover = committed(30, {
        case: "notice",
        value: {
          reason: NoticeReason.RUNTIME_DIAGNOSTIC,
          severity: NoticeSeverity.INFO,
          messageType: NoticeMessageType.COMPACTION_PRESERVED_USER_MESSAGE,
          diagnostic: { code: "fixture", detail: "Carryover from inventory compaction" },
        },
      });
      const window = new TranscriptWindow({ conversationOnly: true, details: new Set() });
      const { deliver } = historyReads(window, [toolPage]);
      open(window, page([carryover], 300));
      window.dispatch({ kind: "tail-following", following: false });
      expect(deliver(visit(window, "older"), toolPage).kind).toBe("accepted");
      expect(deliver(visit(window, "older"), page([first, last], null, 100)).kind).toBe("accepted");
      const answer = {
        StepID: "inventory-turn",
        StreamID: "inventory-answer",
        Phase: "final_answer",
      } as const;
      expect(
        window.dispatch({
          kind: "live-fact",
          fact: { kind: "assistant_delta", payload: { ...answer, Delta: "Inventory reconciled" } },
        }).kind,
      ).toBe("accepted");
      const viewport = {
        kind: "history-viewport",
        rows: [last],
        liveRowsVisible: true,
        // The start of a long streaming answer can intersect the viewport while its end is below it.
        edges: { older: false, newer: answerPosition === "at the newer edge" },
      } as const;
      expect(pageRequest(window.dispatch(viewport))).toBeUndefined();
      expect(window.snapshot.items.map((item) => item.kind)).toEqual(["user", "user", "assistant"]);
      expect(sequences(window)).toEqual([1, 2]);

      window.dispatch({
        kind: "selection",
        selection: { conversationOnly: true, details: new Set(["tools"]) },
      });
      const request = pageRequest(window.dispatch(viewport));
      expect({ direction: request?.direction, cursor: request?.cursor }).toEqual({
        direction: "newer",
        cursor: 100,
      });
      if (request === undefined)
        throw new Error("Expected an adjacent read at the start of the final answer.");
      expect(sequences(window)).toEqual([1, 2]);
      expect(deliver(request, toolPage).kind).toBe("accepted");
      expect(sequences(window)).toEqual([1, 2, 20]);
      expect(window.snapshot.items.map((item) => item.kind)).toEqual([
        "user",
        "user",
        "tool_call",
        "assistant",
      ]);
      expect(window.snapshot.items.at(-1)).toMatchObject({
        kind: "assistant",
        state: "live",
        value: { Phase: "final_answer", Text: "Inventory reconciled" },
      });
    },
  );

  it.each(["the subscription", "the opening page"] as const)(
    "finds the previous message when hiding a commentary row supplied by %s",
    (source) => {
      const earlier = page([row(10)], null, 300);
      const before = Array.from({ length: 15 }, (_, index) => command(31 + index));
      const commentary = committed(50, {
        case: "assistant",
        value: {
          stepId: "inventory-turn",
          phase: AssistantPhase.COMMENTARY,
          text: "Checking the remaining bins",
        },
      });
      const after = Array.from({ length: 15 }, (_, index) => command(60 + index));
      const observed = [commentary, ...after];
      const tools = [...before, ...after].map(({ locator }) => Number(locator.eventSequence));
      const window = new TranscriptWindow({
        conversationOnly: true,
        details: new Set(["comments", "tools"]),
      });
      const { deliver, viewport } = historyReads(window, [earlier]);
      open(window, page(source === "the opening page" ? [...before, ...observed] : before, 300));
      if (source === "the subscription") {
        for (const row of observed) {
          expect(window.dispatch({ kind: "committed-row", row }).kind).toBe("accepted");
        }
      }
      window.dispatch({ kind: "tail-following", following: false });
      // Only the commentary intersects the viewport. The neighboring tools are still selected.
      expect(viewport([commentary])).toBeUndefined();
      expect(sequences(window)).toContain(50);

      window.dispatch({
        kind: "selection",
        selection: { conversationOnly: true, details: new Set(["tools"]) },
      });
      expect(sequences(window)).toEqual(tools);
      const request = viewport([...before.slice(-2), ...after.slice(0, 2)]);
      expect({ direction: request?.direction, cursor: request?.cursor }).toEqual({
        direction: "older",
        cursor: 300,
      });
      if (request === undefined) throw new Error("Expected the adjacent page with the previous message.");
      expect(deliver(request, earlier).kind).toBe("accepted");
      expect(sequences(window)).toEqual([10, ...tools]);
    },
  );

  it.each(["pending", "failed", "settled"] as const)(
    "keeps a selected error reachable across compaction when its history read is %s",
    (read) => {
      const first = row(1);
      const latest = row(50);
      const oldest = page([first], null, 100);
      const errors = page([errorRow(10)], 100, 300);
      const before = command(30);
      const compacted = command(40);
      const pages = [oldest, errors, page([before], 300, 400), page([compacted], 400)];
      const window = new TranscriptWindow({ conversationOnly: true, details: new Set() });
      const { deliver, viewport, edge, settle } = historyReads(window, pages);
      const atNewerEdge = (...rows: ChatTranscriptPage["entries"]) =>
        viewport(rows, { older: false, newer: true });

      expect(window.dispatch({ kind: "initial-hydration", hydration: hydration([before], 2) }).kind).toBe(
        "accepted",
      );
      expect(deliver(visit(window, "older"), errors).kind).toBe("accepted");
      expect(deliver(visit(window, "older"), oldest).kind).toBe("accepted");
      viewport([first]);
      expect(sequences(window)).toEqual([1]);
      window.dispatch({
        kind: "selection",
        selection: { conversationOnly: true, details: new Set(["errors"]) },
      });
      const request = atNewerEdge(first) ?? edge("newer");
      if (request === undefined) throw new Error("Expected a read to restore the selected error.");
      expect(request).toMatchObject({ direction: "newer", cursor: 100 });

      const failure = new Error("Inventory history unavailable");
      if (read === "failed") {
        expect(window.dispatch({ kind: "page-failure", request, error: failure }).kind).toBe("accepted");
        onlyHistoryRetry(window, request.cursor, failure);
      } else if (read === "settled") {
        expect(deliver(request, errors).kind).toBe("accepted");
        expect(sequences(window)).toEqual([1, 10]);
      }

      const step = { ActiveKind: "compaction", StepID: "inventory-compaction" } as const;
      const compaction = { StepID: step.StepID, Mode: "manual" } as const;
      expect(
        window.dispatch({
          kind: "runtime-activity",
          activity: { ...idle, State: "running", ActiveStep: step },
        }).kind,
      ).toBe("accepted");
      expect(
        window.dispatch({ kind: "compaction-status", status: { ...compaction, State: "started", Count: 0 } })
          .kind,
      ).toBe("accepted");
      expect(
        window.dispatch({
          kind: "compaction-status",
          status: { ...compaction, State: "completed", Count: 3 },
        }).kind,
      ).toBe("accepted");
      expect(sequences(window)).toContain(1);
      const refreshed = window.dispatch({
        kind: "scratch-hydration",
        hydration: {
          ...hydration([compacted], 3),
          TailSegment: { Entries: [compacted], HasMoreAbove: true, OlderCursor: 400 },
        },
      });
      expect(refreshed.kind).toBe("accepted");
      const appended = window.dispatch({ kind: "committed-row", row: latest });
      expect(appended.kind).toBe("accepted");
      expect(sequences(window)).toContain(1);
      let next = pageRequest(refreshed) ?? pageRequest(appended);

      if (read === "failed") {
        expect(next).toBeUndefined();
        expect(atNewerEdge(first)).toBeUndefined();
        expect(edge("newer")).toBeUndefined();
        const retry = onlyHistoryRetry(window, request.cursor, failure);
        next = pageRequest(window.dispatch(retry));
        expect(next).toMatchObject({ direction: "newer", cursor: request.cursor });
        expect(pageRequest(window.dispatch(retry))).toBeUndefined();
      } else if (read === "pending") {
        const outcome = deliver(request, errors);
        expect(["accepted", "obsolete"]).toContain(outcome.kind);
        next ??= pageRequest(outcome);
      }

      settle(() => {
        const visible = sequences(window);
        if (visible.includes(10) && visible.includes(50)) return undefined;
        return atNewerEdge(first, ...(visible.includes(50) ? [latest] : [])) ?? edge("newer");
      }, next);
      expect(sequences(window)).toEqual([1, 10, 50]);
    },
  );

  it.each(["reading history", "following the tail"] as const)(
    "keeps the selected errors when hiding the only other rows while %s, even after a new message",
    (position) => {
      const first = errorRow(2);
      const second = errorRow(10);
      const oldest = page([first], null, 100);
      const errors = page([second], 100, 300);
      const commands = Array.from({ length: 20 }, (_, index) => command(30 + index));
      const tail = page(commands, 300);
      const pages = [oldest, errors, tail];
      const window = new TranscriptWindow({ conversationOnly: true, details: new Set(["errors", "tools"]) });
      const { viewport, edge, settle } = historyReads(window, pages);
      const visibleErrors = () => {
        const visible = sequences(window);
        return [first, second].filter(({ locator }) => visible.includes(Number(locator.eventSequence)));
      };
      open(window, tail);
      const following = position === "following the tail";
      window.dispatch({ kind: "tail-following", following });
      viewport([command(following ? 49 : 35)]);
      window.dispatch({
        kind: "selection",
        selection: { conversationOnly: true, details: new Set(["errors"]) },
      });

      settle(() => viewport(visibleErrors()) ?? edge("older"));
      const before = sequences(window);
      expect(window.dispatch({ kind: "committed-row", row: row(50) }).kind).toBe("accepted");
      settle(() =>
        sequences(window).includes(50)
          ? undefined
          : (viewport(visibleErrors(), { older: false, newer: true }) ?? edge("newer")),
      );
      expect({ before, after: sequences(window) }).toEqual({ before: [2, 10], after: [2, 10, 50] });
    },
  );

  it("keeps the visible page when the reader reverses while an adjacent page is loading", () => {
    const window = new TranscriptWindow();
    open(window, page([row(40)], 400));
    window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([row(30)], 300, 400),
    });
    window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([row(20)], 200, 300),
    });
    const request = visit(window, "older");
    window.dispatch({ kind: "history-viewport", edges: { older: false, newer: false }, rows: [row(40)] });
    const older = page([row(10)], null, 200);
    window.dispatch({ kind: "page-success", request, page: older });
    expect(sequences(window)).toEqual([20, 30, 40]);
    expect(window.snapshot.older).toEqual({ kind: "idle", cursor: 200 });
    window.dispatch({
      kind: "history-viewport",
      edges: { older: false, newer: false },
      rows: [row(20), row(30)],
    });
    window.dispatch({ kind: "page-success", request: visit(window, "older"), page: older });
    expect(sequences(window)).toEqual([10, 20, 30]);
  });

  it.each(["saved messages", "only a streaming final answer"] as const)(
    "loads past three visible pages and trims when the viewport moves to %s",
    (visible) => {
      const tail = page([row(50)], 500);
      const earlier = [
        page([row(40)], 400, 500),
        page([row(30)], 300, 400),
        page([row(20)], 200, 300),
        page([row(10)], null, 200),
      ];
      const window = new TranscriptWindow(
        visible === "only a streaming final answer"
          ? { conversationOnly: true, details: new Set() }
          : undefined,
      );
      const { deliver, viewport } = historyReads(window, earlier);
      open(window, tail);
      const allRows = [...tail.entries];
      for (const neighboringPage of earlier) {
        viewport(allRows, { older: true, newer: allRows.length <= 2 });
        expect(deliver(visit(window, "older"), neighboringPage).kind).toBe("accepted");
        allRows.unshift(...neighboringPage.entries);
      }
      const allSequences = [10, 20, 30, 40, 50];
      expect(sequences(window)).toEqual(allSequences);

      if (visible === "saved messages") {
        viewport(allRows.slice(0, 3), { older: true, newer: false });
        expect(sequences(window)).toEqual([10, 20, 30]);
        expect(window.snapshot.newer.cursor).toBe(400);
        return;
      }

      const answer = "Audit totals reconcile with the stock register";
      expect(
        window.dispatch({
          kind: "live-fact",
          fact: {
            kind: "assistant_delta",
            payload: { StepID: "audit-turn", StreamID: "audit-answer", Phase: "final_answer", Delta: answer },
          },
        }).kind,
      ).toBe("accepted");
      const streaming = { kind: "assistant", state: "live", value: { Phase: "final_answer", Text: answer } };
      expect(window.snapshot.items.at(-1)).toMatchObject(streaming);
      window.dispatch({ kind: "tail-following", following: false });
      window.dispatch({
        kind: "history-viewport",
        rows: [],
        liveRowsVisible: true,
        // The viewport is inside the answer and has not reached either edge.
        edges: { older: false, newer: false },
      });

      const kept = sequences(window);
      expect(kept.length).toBeLessThanOrEqual(3);
      expect(kept).toEqual(allSequences.slice(allSequences.length - kept.length));
      expect(kept.at(-1)).toBe(50);
      const released = earlier[kept.length - 1];
      if (released === undefined) throw new Error("Missing the adjacent earlier page.");
      expect(window.snapshot.items.at(-1)).toMatchObject(streaming);

      window.dispatch({ kind: "history-scroll" });
      viewport(allRows.slice(allRows.length - kept.length), { older: true, newer: false });
      const reread = visit(window, "older");
      expect(reread).toMatchObject({ direction: "older", cursor: released.newerCursor });
      expect(deliver(reread, released).kind).toBe("accepted");
      expect(sequences(window)).toEqual(allSequences.slice(allSequences.length - kept.length - 1));
      expect(window.snapshot.items.at(-1)).toMatchObject(streaming);
    },
  );

  it("opens one admitted tail once, retaining source rows and opaque edges", () => {
    const window = new TranscriptWindow();
    expect(window.snapshot.items).toEqual([]);
    expect(window.snapshot.opening.kind).toBe("loading");
    const source = row(30);
    const input = {
      kind: "opening-success",
      permit: window.openingPermit,
      page: page([source], 987),
    } as const;

    expect(window.dispatch(input).kind).toBe("accepted");
    expect(window.snapshot.items.flatMap((item) => ("row" in item ? [item.row] : []))).toEqual([source]);
    const first = window.snapshot.items[0];
    expect(first && "row" in first && first.row).toBe(source);
    expect(window.snapshot.items[0]).toMatchObject({
      state: "committed",
      kind: "user",
      value: source.row.value,
    });
    expect(window.snapshot.older).toEqual({ kind: "idle", cursor: 987 });
    expect(window.snapshot.newer).toEqual({ kind: "idle", cursor: null });
    expect(window.snapshot.opening.kind).toBe("ready");
    const settled = window.snapshot;
    expect(window.dispatch(input).kind).toBe("obsolete");
    expect(window.snapshot).toBe(settled);
  });

  it("moves across neighboring opaque cursors and evicts only the opposite nonadjacent segment", () => {
    const window = new TranscriptWindow();
    const tail = page([row(20), row(30)], 987);
    const middle = page([row(20)], 123, 987);
    const earlier = page([row(10)], 50, 123);
    const oldest = page([row(5)], null, 50);
    open(window, tail);

    const older = visit(window, "older");
    expect(older).toMatchObject({ direction: "older", cursor: 987 });
    expect(window.snapshot.older).toMatchObject({ kind: "loading", cursor: 987 });
    expect(window.dispatch({ kind: "page-success", request: { ...older }, page: middle }).kind).toBe(
      "accepted",
    );
    expect(sequences(window)).toEqual([20, 30]);
    expect(window.dispatch({ kind: "page-success", request: older, page: middle }).kind).toBe("obsolete");

    const nextOlder = visit(window, "older");
    expect(nextOlder.cursor).toBe(123);
    const retained = window.snapshot.items[0]?.key;
    window.dispatch({ kind: "page-success", request: nextOlder, page: earlier });
    expect(sequences(window)).toEqual([10, 20, 30]);
    expect(window.snapshot.items[1]?.key).toBe(retained);
    expect(window.snapshot.newer.cursor).toBeNull();
    window.dispatch({ kind: "history-viewport", edges: { older: false, newer: false }, rows: [row(10)] });
    window.dispatch({ kind: "page-success", request: visit(window, "older"), page: oldest });
    expect(sequences(window)).toEqual([5, 10, 20]);
    expect(window.snapshot.older.cursor).toBeNull();
    expect(window.snapshot.newer.cursor).toBe(987);

    window.dispatch({ kind: "history-viewport", edges: { older: false, newer: false }, rows: [row(20)] });
    const newer = visit(window, "newer");
    expect(newer).toMatchObject({ direction: "newer", cursor: 987 });
    window.dispatch({ kind: "page-success", request: newer, page: tail });
    expect(sequences(window)).toEqual([10, 20, 30]);
    expect(window.snapshot.older.cursor).toBe(50);
    expect(window.snapshot.newer.cursor).toBeNull();
  });

  it("keeps empty and hidden-only shells navigable without rendering hidden rows", () => {
    const window = new TranscriptWindow();
    open(window, page([], 987));
    const hidden = { ...row(20), visibility: EntryVisibility.HIDDEN } as const;
    window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([hidden], 123, 987),
    });
    expect(window.snapshot.items).toEqual([]);
    expect(window.snapshot.older.cursor).toBe(123);
    window.dispatch({ kind: "page-success", request: visit(window, "older"), page: page([], 456, 123) });
    expect(window.snapshot.items).toEqual([]);
    expect(window.snapshot.older.cursor).toBe(456);
    expect(window.snapshot.newer.cursor).toBeNull();
    window.dispatch({ kind: "page-success", request: visit(window, "older"), page: page([], 789, 456) });
    expect(window.snapshot.newer.cursor).toBe(987);
    window.dispatch({ kind: "page-success", request: visit(window, "newer"), page: page([], 987) });
    expect(window.snapshot.older.cursor).toBe(456);
    expect(window.snapshot.newer.cursor).toBeNull();
  });

  it("uses deliberate direction for competing edges, loads one edge, and retries only the failed cursor", () => {
    const window = new TranscriptWindow();
    open(window, page([row(40)], 400));
    window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([row(30)], 300, 400),
    });
    window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([row(20)], 200, 300),
    });
    window.dispatch({
      kind: "history-viewport",
      edges: { older: false, newer: false },
      rows: [row(20), row(30)],
    });
    const newer = visit(window, "newer");
    expect(newer).toMatchObject({ direction: "newer", cursor: 400 });
    expect(
      window.dispatch({ kind: "edge-visit", direction: "older", older: true, newer: true }).effects,
    ).toEqual([]);
    expect(window.snapshot.older.kind).toBe("idle");
    const error = new Error("Page read failed");
    window.dispatch({ kind: "page-failure", request: newer, error });
    expect(sequences(window)).toEqual([20, 30]);
    expect(window.snapshot.newer).toEqual({ kind: "error", cursor: 400, error });
    expect(
      window.dispatch({ kind: "edge-visit", direction: "newer", older: false, newer: true }).effects,
    ).toEqual([]);

    const retry = window.dispatch({ kind: "retry", direction: "newer" }).effects[0];
    if (retry?.kind !== "page-request") throw new Error("Expected exact-cursor Retry.");
    expect(retry.request).toMatchObject({ direction: "newer", cursor: 400 });
    expect(retry.request.admission).not.toBe(newer.admission);
    expect(window.dispatch({ kind: "retry", direction: "newer" }).effects).toEqual([]);
    expect(
      window.dispatch({ kind: "page-success", request: retry.request, page: page([row(40)], 400) }).effects,
    ).toEqual([]);
    expect(sequences(window)).toEqual([20, 30, 40]);
    expect(window.snapshot.newer).toEqual({ kind: "idle", cursor: null });
    expect(window.snapshot.older.kind).toBe("idle");
    const older = visit(window, "older");
    expect(older).toMatchObject({ direction: "older", cursor: 200 });
  });

  it("rejects one malformed bounded batch atomically without settling the current edge", () => {
    const window = new TranscriptWindow();
    open(window, page([row(30)], 987));
    const request = visit(window, "older");
    const before = window.snapshot;
    const duplicate = row(20);
    const result = window.dispatch({
      kind: "page-success",
      request,
      page: page([duplicate, duplicate], 123, 987),
    });
    expect(result.kind).toBe("contract-failure");
    expect(result.effects).toEqual([]);
    expect(window.snapshot).toBe(before);
    expect(window.dispatch({ kind: "page-success", request, page: page([duplicate], 123, 987) }).kind).toBe(
      "accepted",
    );
    expect(sequences(window)).toEqual([20, 30]);
  });

  it("replaces the window, clears exact failures, and obsoletes both outcomes of prior edge work", () => {
    for (const outcome of ["success", "failure"] as const) {
      const window = new TranscriptWindow();
      open(window, page([row(40)], 400));
      window.dispatch({
        kind: "page-success",
        request: visit(window, "older"),
        page: page([row(30)], 300, 400),
      });
      window.dispatch({
        kind: "page-success",
        request: visit(window, "older"),
        page: page([row(20)], 200, 300),
      });
      window.dispatch({
        kind: "history-viewport",
        edges: { older: false, newer: false },
        rows: [row(20), row(30)],
      });
      const failed = visit(window, "older");
      window.dispatch({ kind: "page-failure", request: failed, error: new Error("Edge failed") });
      window.dispatch({
        kind: "page-failure",
        request: visit(window, "newer"),
        error: new Error("Other edge failed"),
      });
      const retry = window.dispatch({ kind: "retry", direction: "newer" }).effects[0];
      if (retry?.kind !== "page-request") throw new Error("Expected exact-cursor Retry.");
      expect(window.snapshot.older.kind).toBe("error");
      expect(window.snapshot.newer.kind).toBe("loading");
      expect(window.dispatch({ kind: "replace-window", page: page([row(50)], 200) }).effects).toEqual([]);
      expect(sequences(window)).toEqual([50]);
      expect(window.snapshot.older).toEqual({ kind: "idle", cursor: 200 });
      expect(window.snapshot.newer).toEqual({ kind: "idle", cursor: null });
      const replacement = window.snapshot;

      const result =
        outcome === "success"
          ? window.dispatch({ kind: "page-success", request: retry.request, page: page([row(40)], 400) })
          : window.dispatch({
              kind: "page-failure",
              request: retry.request,
              error: new Error("Old edge failed"),
            });
      expect(result.kind).toBe("obsolete");
      expect(result.effects).toEqual([]);
      expect(window.snapshot).toBe(replacement);
      expect(window.dispatch({ kind: "retry", direction: "older" }).effects).toEqual([]);
      const current = visit(window, "older");
      expect(current.cursor).toBe(200);
      expect(current.admission).not.toBe(retry.request.admission);
    }
  });

  it("keeps active page admission after observation loss", () => {
    const window = new TranscriptWindow();
    open(window, page([row(30)], 300));
    const request = visit(window, "older");
    const before = window.snapshot.items;

    expect(window.dispatch({ kind: "observation-loss" }).kind).toBe("accepted");
    expect(window.snapshot.items).toEqual(before);
    expect(window.snapshot.older).toEqual({ kind: "loading", cursor: 300 });
    expect(
      window.dispatch({
        kind: "page-success",
        request,
        page: page([row(20)], 200, 300),
      }).kind,
    ).toBe("accepted");
    expect(visit(window, "older").admission).not.toBe(request.admission);
  });

  it("discards provisional presentation without clearing membership on observation loss", () => {
    const window = new TranscriptWindow();
    open(window, page([row(30)], 300));
    window.dispatch({
      kind: "live-fact",
      fact: {
        kind: "assistant_delta",
        payload: {
          StepID: "step",
          StreamID: "stream",
          Phase: "commentary",
          Delta: "Draft",
        },
      },
    });
    expect(window.snapshot.items.at(-1)).toMatchObject({ kind: "assistant", state: "live" });

    window.dispatch({ kind: "observation-loss" });

    expect(sequences(window)).toEqual([30]);
    expect(window.snapshot.items).toHaveLength(1);
    expect(window.snapshot.older).toEqual({ kind: "idle", cursor: 300 });
    expect(window.snapshot.newer).toEqual({ kind: "idle", cursor: null });
  });

  it("discards provisional presentation while retaining a pending directional page", () => {
    const window = new TranscriptWindow();
    open(window, page([row(30)], 300));
    window.dispatch({
      kind: "live-fact",
      fact: {
        kind: "tool_start",
        payload: committed(1, {
          case: "toolCall",
          value: { stepId: "step", toolCallId: "tool", toolName: "shell" },
        }).row.value,
      },
    });
    const request = visit(window, "older");

    window.dispatch({ kind: "observation-loss" });

    expect(sequences(window)).toEqual([30]);
    expect(window.snapshot.items).toHaveLength(1);
    expect(window.snapshot.older).toEqual({ kind: "loading", cursor: 300 });
    expect(
      window.dispatch({
        kind: "page-success",
        request,
        page: page([row(20)], 200, 300),
      }).kind,
    ).toBe("accepted");
  });

  it("installs an initial hydration tail and closes the outstanding opening permit", () => {
    const window = new TranscriptWindow();
    const tail: ChatTranscriptPayloadByKind["hydration"]["TailSegment"] = {
      Entries: [row(30)],
      HasMoreAbove: true,
      OlderCursor: 987,
    };
    expect(
      window.dispatch({
        kind: "initial-hydration",
        hydration: { ...hydration(tail.Entries), TailSegment: tail },
      }).kind,
    ).toBe("accepted");
    expect(sequences(window)).toEqual([30]);
    expect(window.snapshot.older).toEqual({ kind: "idle", cursor: 987 });
    expect(window.snapshot.newer).toEqual({ kind: "idle", cursor: null });
    const hydrated = window.snapshot;
    expect(
      window.dispatch({ kind: "opening-success", permit: window.openingPermit, page: page([row(10)], null) })
        .kind,
    ).toBe("obsolete");
    expect(window.snapshot).toBe(hydrated);
  });

  it("reports the complete-open failure without partial membership and disposes the mounted owner", () => {
    const window = new TranscriptWindow();
    const error = new Error("Session open failed");
    const failure = { kind: "opening-failure", permit: window.openingPermit, error } as const;
    expect(window.dispatch(failure)).toEqual({
      kind: "accepted",
      effects: [{ kind: "opening-failed", error }],
    });
    expect(window.snapshot.opening).toEqual({ kind: "error", error });
    expect(window.snapshot.items).toEqual([]);
    expect(window.dispatch(failure).kind).toBe("obsolete");
    expect(window.dispatch({ kind: "retry", direction: "older" }).effects).toEqual([]);
    expect(window.dispatch({ kind: "dispose" }).kind).toBe("disposed");
    const disposed = window.snapshot;
    expect(
      window.dispatch({ kind: "opening-success", permit: window.openingPermit, page: page([row(30)], 987) })
        .kind,
    ).toBe("disposed");
    expect(window.snapshot).toBe(disposed);

    const mounted = new TranscriptWindow();
    open(mounted, page([row(30)], 987));
    const request = visit(mounted, "older");
    mounted.dispatch({ kind: "dispose" });
    expect(mounted.snapshot.items).toEqual([]);
    expect(mounted.snapshot.opening.kind).toBe("disposed");
    expect(mounted.dispatch({ kind: "page-success", request, page: page([row(20)], 123, 987) }).kind).toBe(
      "disposed",
    );
    expect(mounted.dispatch({ kind: "replace-window", page: page([row(40)], 456) }).kind).toBe("disposed");
    expect(mounted.dispatch({ kind: "dispose" }).kind).toBe("disposed");
  });
});
