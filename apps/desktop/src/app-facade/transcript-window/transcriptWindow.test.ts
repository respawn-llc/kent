import { describe, expect, it } from "bun:test";

import type { ChatTranscriptPage, ChatTranscriptPayloadByKind } from "@/api";
import { hydration, page, row, sequences, visit } from "@/test-support/transcript-window";

import { TranscriptWindow, type TranscriptPageRequest } from "./index";

function open(window: TranscriptWindow, tail: ChatTranscriptPage): void {
  expect(window.dispatch({ kind: "opening-success", permit: window.openingPermit, page: tail }).kind).toBe(
    "accepted",
  );
}

describe("bounded transcript window", () => {
  it("retains both conflicting payloads as diagnostic evidence without replacing resident rows", () => {
    const window = new TranscriptWindow();
    const resident = row(30);
    open(window, page([resident], null));
    if (resident.User === null) throw new Error("Expected user fixture");
    const incoming = { ...resident, User: { ...resident.User, Text: "changed" } };
    const before = window.snapshot;
    const result = window.dispatch({ kind: "replace-window", page: page([incoming], null) });
    expect(result.kind).toBe("contract-failure");
    if (result.kind !== "contract-failure") throw new Error("Expected conflicting payload rejection");
    expect(result.error.cause).toEqual({ locator: incoming.Locator, resident, incoming });
    expect(window.snapshot).toBe(before);
  });

  it("finishes a live stream when its persisted completed row arrived first", () => {
    const window = new TranscriptWindow();
    const completed = {
      ...row(30),
      Kind: "assistant",
      User: null,
      Assistant: {
        StepID: "step",
        StreamID: null,
        Phase: "commentary",
        Text: "Finished",
        CondensedText: null,
        committed_at_unix_ms: null,
      },
    } as const;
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
        row: { ...completed, Assistant: { ...completed.Assistant, StreamID: "stream" } },
      }).kind,
    ).toBe("accepted");
    expect(window.snapshot.items).toHaveLength(1);
    expect(window.snapshot.items[0]).toMatchObject({
      kind: "assistant",
      state: "committed",
      value: { Text: completed.Assistant.Text },
    });
  });

  it("can revisit streamed assistant history when persisted pages omit live stream correlation", () => {
    const window = new TranscriptWindow();
    const streamed = {
      ...row(40),
      Kind: "assistant",
      User: null,
      Assistant: {
        StepID: "step",
        StreamID: "stream",
        Phase: "commentary",
        Text: "Finished",
        CondensedText: null,
        committed_at_unix_ms: null,
      },
    } as const;
    const persisted = { ...streamed, Assistant: { ...streamed.Assistant, StreamID: null } };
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
        page: page([{ ...persisted, Assistant: { ...persisted.Assistant, Text: "Different content" } }], 200),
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
      const command = (sequence: number): ChatTranscriptPage["entries"][number] => ({
        ...row(sequence),
        Kind: "tool_call",
        User: null,
        ToolCall: { StepID: "import", ToolCallID: `inventory-${String(sequence)}`, ToolName: "read_file" },
      });
      const error = {
        ...row(30),
        Kind: "notice",
        User: null,
        Notice: {
          Reason: "runtime_diagnostic",
          Severity: "error",
          MessageType: null,
          Diagnostic: { Code: "fixture", Detail: "Invalid inventory manifest" },
        },
      } as const;
      const firstCommand = command(11);
      const nextCommand = command(20);
      const next = row(40);
      const messages = Array.from({ length: 9 }, (_, index) => row(index + 1));
      const previous = row(10);
      const oldest = page([...messages, previous, firstCommand], null, 100);
      const commands = page([nextCommand, command(21), command(22)], 100, 200);
      const errorPage = page([error], 200, 300);
      const tail = page([next, row(41), row(42)], 300);
      const pages = [oldest, commands, errorPage, tail];

      const window = new TranscriptWindow({
        conversationOnly: true,
        details: new Set(["errors", "tools"]),
      });
      const deliver = (request: TranscriptPageRequest, page: ChatTranscriptPage) => {
        expect(window.dispatch({ kind: "page-success", request, page }).kind).toBe("accepted");
      };
      const viewport = (...rows: ChatTranscriptPage["entries"]): TranscriptPageRequest | undefined => {
        const { effects } = window.dispatch({
          kind: "history-viewport",
          rows,
          edges: { older: false, newer: false },
        });
        for (const effect of effects) {
          if (effect.kind === "page-request") return effect.request;
        }
        return undefined;
      };
      const adjacentPage = ({ direction, cursor }: TranscriptPageRequest) => {
        const side = direction === "newer" ? "olderCursor" : "newerCursor";
        const adjacent = pages.find((candidate) => candidate[side] === cursor);
        if (adjacent === undefined)
          throw new Error(`Unknown inventory history read: ${direction}(${String(cursor)})`);
        return adjacent;
      };

      open(window, tail);
      deliver(visit(window, "older"), errorPage);
      expect(sequences(window)).toContain(30);
      deliver(visit(window, "older"), commands);
      viewport(nextCommand);
      deliver(visit(window, "older"), oldest);
      viewport(firstCommand, nextCommand);
      expect(sequences(window)).toContain(11);
      expect(sequences(window)).toContain(20);

      window.dispatch({
        kind: "selection",
        selection: { conversationOnly: true, details: new Set(["errors"]) },
      });
      // Serve intervening pages but hold the next message's page while the reader can still move.
      let pending: TranscriptPageRequest | undefined;
      for (let remaining = pages.length; remaining > 0; remaining--) {
        const request = viewport();
        if (request === undefined) break;
        const adjacent = adjacentPage(request);
        if (adjacent === tail) {
          pending = request;
          break;
        }
        deliver(request, adjacent);
      }
      if (pending === undefined) throw new Error("Expected the next messages to be loading.");
      if (reader === "scrolls away") {
        window.dispatch({ kind: "history-scroll" });
        viewport(row(5), row(6));
      }
      deliver(pending, tail);

      // Move from the earlier message to the newly loaded one and serve adjacent reads.
      for (let remaining = pages.length; remaining > 0; remaining--) {
        const request = viewport(previous, next);
        if (request === undefined) break;
        deliver(request, adjacentPage(request));
      }
      expect(sequences(window).filter((sequence) => sequence >= 10 && sequence <= 40)).toEqual([10, 30, 40]);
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

  it("loads past three visible pages at the requested edge and trims after scrolling", () => {
    const window = new TranscriptWindow();
    open(window, page([row(50)], 500));
    for (const sequence of [40, 30, 20, 10]) {
      window.dispatch({
        kind: "history-viewport",
        rows: Array.from({ length: (50 - sequence) / 10 }, (_, index) => row(50 - index * 10)),
        edges: { older: true, newer: sequence >= 30 },
      });
      window.dispatch({
        kind: "page-success",
        request: visit(window, "older"),
        page: page([row(sequence)], sequence === 10 ? null : sequence * 10, (sequence + 10) * 10),
      });
    }
    expect(sequences(window)).toEqual([10, 20, 30, 40, 50]);
    window.dispatch({
      kind: "history-viewport",
      edges: { older: true, newer: false },
      rows: [row(10), row(20), row(30)],
    });
    expect(sequences(window)).toEqual([10, 20, 30]);
    expect(window.snapshot.newer.cursor).toBe(400);
  });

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
      value: source.User,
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
    const hidden = { ...row(20), Visibility: "hidden" } as const;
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
        payload: {
          StepID: "step",
          ToolCallID: "tool",
          ToolName: "shell",
          Presentation: null,
        },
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
