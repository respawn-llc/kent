import { describe, expect, it } from "bun:test";

import type { ChatTranscriptPayloadByKind } from "@/api";
import { hydration, idle, page, row, sequences, visit } from "@/test-support/transcript-window";

import { TranscriptWindow } from "./index";
const compacting = {
  ...idle,
  State: "running",
  ActiveStep: { StepID: "step", ActiveKind: "compaction" },
} as const;
const activeCompaction: ChatTranscriptPayloadByKind["compaction_status"] = {
  StepID: "step",
  State: "started",
  Mode: "manual",
  Count: 1,
};
const started: ChatTranscriptPayloadByKind["compaction_status"] = {
  ...activeCompaction,
  Count: 0,
};
const completed: ChatTranscriptPayloadByKind["compaction_status"] = {
  ...activeCompaction,
  State: "completed",
};

describe("transcript live membership and compaction", () => {
  it("keeps one assistant identity through source completion and native acceptance", () => {
    const window = new TranscriptWindow();
    window.dispatch({ kind: "initial-hydration", hydration: hydration([]) });
    const source = {
      StepID: "step",
      StreamID: "source",
      Phase: "commentary",
      Text: "Complete source",
      SourceState: "complete",
    } as const;
    window.dispatch({
      kind: "live-fact",
      fact: {
        kind: "assistant_delta",
        payload: { ...source, Delta: "Complete" },
      },
    });
    const key = window.snapshot.items[0]?.key;
    window.dispatch({ kind: "live-fact", fact: { kind: "assistant_source_complete", payload: source } });
    expect(window.snapshot.items).toHaveLength(1);
    expect(window.snapshot.items[0]).toMatchObject({
      key,
      value: { Text: source.Text, SourceState: "complete" },
    });
    const accepted = {
      ...row(1),
      User: null,
      Kind: "assistant",
      Assistant: source,
    } as const;
    expect(window.dispatch({ kind: "committed-row", row: accepted }).kind).toBe("accepted");
    expect(window.snapshot.items).toHaveLength(1);
    expect(window.snapshot.items[0]).toMatchObject({ key, state: "committed" });
    const overlap = window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page(
        [{ ...accepted, Assistant: { StepID: source.StepID, Phase: source.Phase, Text: source.Text } }],
        null,
        300,
      ),
    });
    expect(overlap.kind).toBe("accepted");
    expect(window.snapshot.items[0]?.key).toBe(key);
  });

  it("completes a native call at its original position without replacing neighboring identities", () => {
    const window = new TranscriptWindow();
    window.dispatch({ kind: "initial-hydration", hydration: hydration([row(1)]) });
    const pending = {
      ...row(2),
      Kind: "tool_call",
      User: null,
      ToolCall: { StepID: "step", ToolCallID: "native-call", ToolName: "exec_command" },
    } as const;
    const after = {
      ...row(2),
      Locator: { event_sequence: 2, row_ordinal: 2 },
      Kind: "assistant",
      User: null,
      Assistant: { StepID: "step", Phase: "final_answer", Text: "answer" },
    } as const;
    window.dispatch({ kind: "committed-row", row: pending });
    expect(window.snapshot.items.find((item) => item.kind === "tool_call")?.value.Activity).toBeNull();
    window.dispatch({ kind: "live-fact", fact: { kind: "tool_start", payload: pending.ToolCall } });
    expect(window.snapshot.items.find((item) => item.kind === "tool_call")?.value.Activity).toEqual(
      pending.ToolCall,
    );
    window.dispatch({ kind: "committed-row", row: after });
    const keys = window.snapshot.items.map((item) => item.key);
    const result = {
      ...pending,
      Kind: "tool",
      ToolCall: null,
      Tool: {
        StepID: "step",
        ToolCallID: "native-call",
        ToolName: "exec_command",
        Text: "result",
        IsError: false,
        ViewedImageKind: null,
        AnsweredBySessionID: null,
        AnsweredBySessionShortID: null,
      },
    } as const;
    expect(window.dispatch({ kind: "committed-row", row: result }).kind).toBe("accepted");
    expect(window.snapshot.items.map((item) => item.key)).toEqual(keys);
    expect(window.snapshot.items.map((item) => item.kind)).toEqual(["user", "tool", "assistant"]);
    const completedItem = window.snapshot.items[1];
    const overlap = window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([row(1), pending, after], null, 300),
    });
    expect(overlap.kind).toBe("accepted");
    expect(window.snapshot.items.map((item) => item.kind)).toEqual(["user", "tool", "assistant"]);
    expect(window.snapshot.items[1]?.key).toBe(completedItem?.key);
    expect(window.snapshot.items[1]).toMatchObject({ row: result });
  });

  it("keeps Thinking Status out of transcript items while preserving real reasoning", () => {
    const window = new TranscriptWindow();
    window.dispatch({
      kind: "initial-hydration",
      hydration: hydration([row(1)], 0, {
        ...idle,
        State: "running",
        ActiveStep: { StepID: "step", ActiveKind: "user_turn" },
      }),
    });
    const committed = window.snapshot.items;
    for (const text of ["planning", "checking", "finishing"]) {
      window.dispatch({
        kind: "live-fact",
        fact: { kind: "thinking_status_update", payload: { StepID: "step", Text: text } },
      });
      expect(window.snapshot.thinkingStatus).toEqual({ kind: "text", text });
      expect(window.snapshot.items).toEqual(committed);
    }
    const trace = {
      StepID: "step",
      Identity: { Kent: "trace" },
      Text: "real reasoning",
      CompactText: "real reasoning",
    };
    window.dispatch({ kind: "live-fact", fact: { kind: "reasoning_trace_update", payload: trace } });
    const reasoningTrace = window.snapshot.items.find((item) => item.kind === "reasoning_trace");
    expect(reasoningTrace?.value).toEqual(trace);
    window.dispatch({
      kind: "live-fact",
      fact: { kind: "thinking_status_update", payload: { StepID: "step", Text: "another status" } },
    });
    expect(window.snapshot.items.filter((item) => item.kind === "reasoning_trace")).toHaveLength(1);
    window.dispatch({
      kind: "live-fact",
      fact: {
        kind: "step_state",
        payload: {
          StepID: "step",
          Lifecycle: "finished",
          ActiveKind: "user_turn",
          Status: "completed",
        },
      },
    });
    expect(window.snapshot.items).toEqual(committed);
    window.dispatch({ kind: "runtime-activity", activity: idle });
    expect(window.snapshot.thinkingStatus).toBeNull();
  });

  it("retains status through reasoning and retry but clears lost observation until hydration", () => {
    const window = new TranscriptWindow();
    const source = {
      ...hydration([row(1)], 0, {
        ...idle,
        State: "running",
        ActiveStep: { StepID: "step", ActiveKind: "user_turn" },
      }),
      ActiveThinkingStatus: { StepID: "step", Text: "status" },
    };
    window.dispatch({ kind: "initial-hydration", hydration: source });
    window.dispatch({
      kind: "live-fact",
      fact: {
        kind: "reasoning_trace_update",
        payload: {
          StepID: "step",
          Identity: { Kent: "trace" },
          Text: "reasoning",
          CompactText: "reasoning",
        },
      },
    });
    expect(window.snapshot.thinkingStatus).toEqual({ kind: "text", text: "status" });
    window.dispatch({
      kind: "live-fact",
      fact: { kind: "reasoning_trace_reset", payload: { StepID: "step" } },
    });
    expect(window.snapshot.thinkingStatus).toEqual({ kind: "text", text: "status" });
    expect(sequences(window)).toEqual([1]);
    window.dispatch({ kind: "observation-loss" });
    expect(window.snapshot.thinkingStatus).toBeNull();
    window.dispatch({ kind: "reattachment-hydration", hydration: source });
    expect(window.snapshot.thinkingStatus).toEqual({ kind: "text", text: "status" });
    window.dispatch({ kind: "dispose" });
    expect(window.snapshot.thinkingStatus).toBeNull();
  });
  it("hides status while awaiting a prompt and resumes with fresh matching text", () => {
    const window = new TranscriptWindow();
    const running = {
      ...idle,
      State: "running",
      Reviewer: "invoking",
      ActiveStep: { StepID: "step", ActiveKind: "user_turn" },
    } as const;
    const status = (StepID: string, Text: string) =>
      window.dispatch({
        kind: "live-fact",
        fact: { kind: "thinking_status_update", payload: { StepID, Text } },
      });
    window.dispatch({
      kind: "initial-hydration",
      hydration: {
        ...hydration([row(1)], 0, running),
        ActiveThinkingStatus: { StepID: "step", Text: "first" },
      },
    });
    expect(window.snapshot.thinkingStatus).toEqual({ kind: "text", text: "first" });
    window.dispatch({ kind: "runtime-activity", activity: { ...running, State: "awaiting_prompt" } });
    expect(window.snapshot.thinkingStatus).toBeNull();
    status("step", "during wait");
    window.dispatch({ kind: "runtime-activity", activity: running });
    expect(window.snapshot.thinkingStatus).toEqual({ kind: "working" });
    status("step", "fresh");
    expect(window.snapshot.thinkingStatus).toEqual({ kind: "text", text: "fresh" });
    window.dispatch({
      kind: "runtime-activity",
      activity: {
        ...running,
        ActiveStep: { ...running.ActiveStep, StepID: "next" },
      },
    });
    expect(window.snapshot.thinkingStatus).toEqual({ kind: "working" });
    status("step", "late");
    expect(window.snapshot.thinkingStatus).toEqual({ kind: "working" });
  });
  it("shows asynchronous Reviewer work, with main work taking precedence", () => {
    const window = new TranscriptWindow();
    const reviewer = { ...idle, Reviewer: "invoking" } as const;
    window.dispatch({ kind: "initial-hydration", hydration: hydration([row(1)], 0, reviewer) });
    expect(window.snapshot.thinkingStatus).toEqual({ kind: "reviewing" });
    window.dispatch({
      kind: "runtime-activity",
      activity: {
        ...reviewer,
        State: "running",
        ActiveStep: { StepID: "step", ActiveKind: "user_turn" },
      },
    });
    expect(window.snapshot.thinkingStatus).toEqual({ kind: "working" });
    window.dispatch({ kind: "runtime-activity", activity: reviewer });
    expect(window.snapshot.thinkingStatus).toEqual({ kind: "reviewing" });
    window.dispatch({ kind: "runtime-activity", activity: idle });
    expect(window.snapshot.thinkingStatus).toBeNull();
  });
  it("selects the authoritative active-kind fallback without adding a transcript row", () => {
    const kinds = [
      ["user_turn", "working"],
      ["workflow_turn", "working"],
      ["goal_loop", "working"],
      ["compaction", "compacting"],
      ["user_shell", "running"],
      ["background", "running"],
      ["runtime_maintenance", "running"],
    ] as const;
    for (const [ActiveKind, kind] of kinds) {
      const window = new TranscriptWindow();
      window.dispatch({
        kind: "initial-hydration",
        hydration: hydration([row(1)], 0, {
          ...idle,
          State: "running",
          ActiveStep: { StepID: "step", ActiveKind },
        }),
      });
      expect(window.snapshot.thinkingStatus).toEqual({ kind });
      expect(sequences(window)).toEqual([1]);
    }
  });
  it("retains hidden live rows while browsing and reveals them at the global tail", () => {
    const window = new TranscriptWindow();
    window.dispatch({ kind: "opening-success", permit: window.openingPermit, page: page([row(30)], 300) });
    const live = row(40);
    expect(window.dispatch({ kind: "committed-row", row: live }).kind).toBe("accepted");
    expect(sequences(window)).toEqual([30, 40]);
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
      rows: [row(10), row(20)],
    });
    expect(sequences(window)).toEqual([10, 20]);
    const historical = window.snapshot.items;
    window.dispatch({
      kind: "live-fact",
      fact: {
        kind: "assistant_delta",
        payload: { StepID: "step", StreamID: "browse-stream", Phase: "commentary", Delta: "Draft" },
      },
    });
    expect(window.snapshot.items).toEqual(historical);
    const promoted = {
      ...row(50),
      Kind: "assistant",
      User: null,
      Assistant: {
        StepID: "step",
        StreamID: "browse-stream",
        Phase: "commentary",
        Text: "Committed",
        CondensedText: "",
        committed_at_unix_ms: null,
      },
    } as const;
    const newer = visit(window, "newer");
    window.dispatch({ kind: "committed-row", row: promoted });
    expect(window.snapshot.items).toEqual(historical);
    window.dispatch({
      kind: "page-success",
      request: newer,
      page: page([row(30), row(40)], 300),
    });
    expect(sequences(window)).toEqual([10, 20, 30, 40, 50]);
    expect(window.snapshot.items.at(-1)).toMatchObject({ kind: "assistant", state: "committed" });
    const overlap = window.snapshot.items.find(
      (item) => "row" in item && item.row.Locator.event_sequence === 40,
    );
    expect(overlap && "row" in overlap && overlap.row).toEqual(live);
  });

  it("reconciles committed rows from a stale latest-page read", () => {
    const window = new TranscriptWindow();
    window.dispatch({ kind: "opening-success", permit: window.openingPermit, page: page([row(30)], 300) });
    window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([row(20)], 200, 300),
    });
    window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([row(10)], 100, 200),
    });
    window.dispatch({
      kind: "history-viewport",
      edges: { older: false, newer: false },
      rows: [row(10), row(20)],
    });
    expect(window.snapshot.showsLive).toBe(false);
    const start = window.dispatch({ kind: "jump-to-latest-start" });
    const request = start.effects[0];
    if (request?.kind !== "page-request" || request.request.kind !== "latest")
      throw new Error("Expected latest-page request.");
    window.dispatch({ kind: "committed-row", row: row(50) });
    expect(sequences(window)).toEqual([10, 20]);

    window.dispatch({
      kind: "page-success",
      request: request.request,
      page: page([row(40)], 400),
    });

    expect(sequences(window)).toEqual([40, 50]);
  });

  it("keeps pre-compaction live rows outside the newest page after its boundary advances", () => {
    const window = new TranscriptWindow();
    window.dispatch({ kind: "initial-hydration", hydration: hydration([row(30)]) });
    window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([row(20)], 200, 300),
    });
    window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([row(10)], 100, 200),
    });
    window.dispatch({
      kind: "history-viewport",
      edges: { older: false, newer: false },
      rows: [row(10), row(20)],
    });
    const start = window.dispatch({ kind: "jump-to-latest-start" });
    const request = start.effects[0];
    if (request?.kind !== "page-request" || request.request.kind !== "latest")
      throw new Error("Expected latest-page request.");

    const notice = {
      ...row(50),
      Kind: "notice",
      User: null,
      Notice: { Reason: "provider_overload", Severity: "info" },
    } as const;
    window.dispatch({ kind: "runtime-activity", activity: compacting });
    window.dispatch({ kind: "compaction-status", status: started });
    window.dispatch({ kind: "committed-row", row: notice });
    window.dispatch({ kind: "compaction-status", status: completed });
    window.dispatch({ kind: "scratch-hydration", hydration: hydration([row(60)], 1) });

    window.dispatch({
      kind: "page-success",
      request: request.request,
      page: page([row(60)], 600),
    });

    expect(sequences(window)).toEqual([60]);
  });

  it("shows committed rows at the live end during compaction without replay after exit", () => {
    const window = new TranscriptWindow();
    const initial = hydration([row(30)], 0, compacting, activeCompaction);
    window.dispatch({
      kind: "initial-hydration",
      hydration: {
        ...initial,
        ActiveAssistants: [
          {
            StepID: "step",
            StreamID: "stream",
            Phase: "commentary",
            Text: "Draft",
            SourceState: "streaming",
          },
        ],
      },
    });
    window.dispatch({
      kind: "live-fact",
      fact: {
        kind: "assistant_delta",
        payload: { StepID: "step", StreamID: "stream", Phase: "commentary", Delta: " response" },
      },
    });
    expect(window.snapshot.items.at(-1)).toMatchObject({
      kind: "assistant",
      state: "live",
      value: { Text: "Draft response" },
    });
    const committed = {
      ...row(40),
      Kind: "assistant",
      User: null,
      Assistant: { StepID: "step", StreamID: "stream", Phase: "commentary", Text: "Committed response" },
    } as const;
    expect(window.dispatch({ kind: "committed-row", row: committed }).kind).toBe("accepted");
    expect(sequences(window)).toEqual([30, 40]);
    expect(window.snapshot.items.at(-1)).toMatchObject({
      kind: "assistant",
      state: "committed",
      value: committed.Assistant,
    });
    window.dispatch({ kind: "compaction-status", status: { ...started, State: "failed" } });
    expect(sequences(window)).toEqual([30, 40]);
    const released = window.dispatch({ kind: "runtime-activity", activity: idle });
    expect(released).toEqual({ kind: "accepted", effects: [] });
    expect(sequences(window)).toEqual([30, 40]);
    expect(sequences(window).filter((sequence) => sequence === 40)).toHaveLength(1);
    expect(window.snapshot.items.at(-1)).toMatchObject({
      kind: "assistant",
      state: "committed",
      value: committed.Assistant,
    });
  });

  it("keeps live activity hidden after Jump to latest while showing committed rows", () => {
    const window = new TranscriptWindow();
    const initial = hydration([row(30)], 0, compacting, activeCompaction);
    window.dispatch({
      kind: "initial-hydration",
      hydration: {
        ...initial,
        ActiveAssistants: [
          {
            StepID: "step",
            StreamID: "stream",
            Phase: "commentary",
            Text: "Draft",
            SourceState: "streaming",
          },
        ],
      },
    });
    expect(window.snapshot.showsLive).toBe(true);

    window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([row(20)], 200, 300),
    });
    window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([row(10)], 100, 200),
    });
    window.dispatch({
      kind: "history-viewport",
      edges: { older: false, newer: false },
      rows: [row(10), row(20)],
    });
    const start = window.dispatch({ kind: "jump-to-latest-start" });
    const request = start.effects[0];
    if (request?.kind !== "page-request" || request.request.kind !== "latest")
      throw new Error("Expected latest-page request.");
    window.dispatch({
      kind: "page-success",
      request: request.request,
      page: page([row(40)], 400),
    });

    expect(window.snapshot.showsLive).toBe(false);
    expect(window.snapshot.thinkingStatus).toBeNull();
    expect(sequences(window)).toEqual([40]);
    expect(window.snapshot.activeAssistants).toHaveLength(1);
    expect(window.snapshot.activeAssistants[0]).toMatchObject({
      kind: "assistant",
      value: { Text: "Draft" },
    });
  });

  it("keeps the visible history and appends the compacted page when its boundary arrives", () => {
    const window = new TranscriptWindow();
    window.dispatch({ kind: "initial-hydration", hydration: hydration([row(30)]) });
    window.dispatch({ kind: "committed-row", row: row(40) });
    expect(sequences(window)).toEqual([30, 40]);
    window.dispatch({ kind: "runtime-activity", activity: compacting });
    expect(window.dispatch({ kind: "compaction-status", status: started }).kind).toBe("accepted");
    window.dispatch({ kind: "committed-row", row: row(50) });
    expect(sequences(window)).toEqual([30, 40, 50]);

    expect(window.dispatch({ kind: "compaction-status", status: completed }).effects).toEqual([
      { kind: "scratch-rehydration" },
    ]);
    expect(sequences(window)).toEqual([30, 40, 50]);
    const before = window.snapshot.items.map((item) => item.key);
    window.dispatch({
      kind: "scratch-hydration",
      hydration: {
        ...hydration([row(50)], 1),
        TailSegment: { Entries: [row(50)], HasMoreAbove: true, OlderCursor: 500 },
      },
    });
    expect(sequences(window)).toEqual([30, 40, 50]);
    expect(window.snapshot.items.map((item) => item.key)).toEqual(before);
    expect(window.snapshot.newer.cursor).toBeNull();
  });

  it.each([false, true])("keeps previously loaded pages across compaction (following: %s)", (following) => {
    const window = new TranscriptWindow();
    window.dispatch({ kind: "initial-hydration", hydration: hydration([row(30)]) });
    const older = page([row(20)], 200, 300);
    window.dispatch({ kind: "page-success", request: visit(window, "older"), page: older });
    const keys = window.snapshot.items.map((item) => item.key);
    window.dispatch({ kind: "tail-following", following });
    window.dispatch({ kind: "runtime-activity", activity: compacting });
    window.dispatch({ kind: "compaction-status", status: started });
    window.dispatch({ kind: "committed-row", row: row(50) });
    window.dispatch({ kind: "compaction-status", status: completed });
    window.dispatch({
      kind: "scratch-hydration",
      hydration: {
        ...hydration([row(50)], 1),
        TailSegment: { Entries: [row(50)], HasMoreAbove: true, OlderCursor: 500 },
      },
    });

    expect(sequences(window)).toEqual([20, 30, 50]);
    expect(window.snapshot.items.slice(0, 2).map((item) => item.key)).toEqual(keys);
    window.dispatch({
      kind: "history-viewport",
      edges: { older: false, newer: false },
      rows: [row(30), row(50)],
    });
    expect(sequences(window)).toEqual([30, 50]);
    expect(window.snapshot.newer.cursor).toBeNull();
    window.dispatch({ kind: "page-success", request: visit(window, "older"), page: older });
    expect(sequences(window)).toEqual([20, 30, 50]);
    expect(window.snapshot.items.slice(0, 2).map((item) => item.key)).toEqual(keys);
    expect(window.snapshot.newer.cursor).toBeNull();
  });

  it("preserves the historical window and restores an executing edge's failure at compaction", () => {
    const window = new TranscriptWindow();
    window.dispatch({ kind: "initial-hydration", hydration: hydration([row(30)]) });
    window.dispatch({ kind: "committed-row", row: row(40) });
    window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([row(20)], 200, 300),
    });
    window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([row(10)], 100, 200),
    });
    window.dispatch({
      kind: "history-viewport",
      edges: { older: false, newer: false },
      rows: [row(10), row(20)],
    });
    const failed = visit(window, "older");
    const error = new Error("Read failed");
    window.dispatch({ kind: "page-failure", request: failed, error });
    const retry = window.dispatch({ kind: "retry", direction: "older" }).effects[0];
    if (retry?.kind !== "page-request" || retry.request.kind !== "edge") throw new Error("Expected Retry.");
    window.dispatch({ kind: "runtime-activity", activity: compacting });
    window.dispatch({ kind: "compaction-status", status: started });
    window.dispatch({ kind: "committed-row", row: row(50) });
    const complete = { kind: "compaction-status", status: completed } as const;
    expect(window.dispatch(complete)).toEqual({
      kind: "accepted",
      effects: [{ kind: "scratch-rehydration" }],
    });
    expect(sequences(window)).toEqual([10, 20]);
    expect(window.snapshot.older).toEqual({ kind: "error", cursor: 100, error });
    expect(window.dispatch(complete).effects).toEqual([]);
    expect(window.dispatch({ kind: "page-failure", request: retry.request, error }).kind).toBe("obsolete");
    window.dispatch({ kind: "runtime-activity", activity: idle });
    window.dispatch({
      kind: "page-success",
      request: visit(window, "newer"),
      page: page([row(40), row(50), row(60)], 300),
    });
    expect(sequences(window)).toEqual([10, 20, 40, 50, 60]);
    expect(
      window
        .dispatch({ kind: "scratch-hydration", hydration: hydration([row(60)], 1) })
        .effects.filter((effect) => effect.kind === "scratch-rehydration"),
    ).toEqual([]);
    expect(sequences(window)).toEqual([10, 20, 40, 50, 60]);
  });

  it("settles a global-tail page during compaction with unchanged page edges through success until hydration", () => {
    const window = new TranscriptWindow();
    window.dispatch({ kind: "initial-hydration", hydration: hydration([row(30)]) });
    window.dispatch({ kind: "committed-row", row: row(40) });
    window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([row(20)], 200, 300),
    });
    window.dispatch({
      kind: "page-success",
      request: visit(window, "older"),
      page: page([row(10)], 100, 200),
    });
    window.dispatch({
      kind: "history-viewport",
      edges: { older: false, newer: false },
      rows: [row(10), row(20)],
    });
    window.dispatch({ kind: "runtime-activity", activity: compacting });
    window.dispatch({ kind: "compaction-status", status: started });
    window.dispatch({ kind: "committed-row", row: row(50) });
    const result = window.dispatch({
      kind: "page-success",
      request: visit(window, "newer"),
      page: page([row(40), row(50), row(60)], 300),
    });
    expect(result).toEqual({ kind: "accepted", effects: [] });
    expect(sequences(window)).toEqual([10, 20, 40, 50, 60]);
    const settled = window.snapshot;
    expect(
      window.dispatch({
        kind: "compaction-status",
        status: completed,
      }).effects,
    ).toEqual([{ kind: "scratch-rehydration" }]);
    expect(window.snapshot.items).toEqual(settled.items);
    expect(window.snapshot.older).toEqual(settled.older);
    expect(window.snapshot.newer).toEqual(settled.newer);
    const replacement = hydration([row(70)], 1);
    window.dispatch({
      kind: "reattachment-hydration",
      hydration: {
        ...replacement,
        TailSegment: { Entries: [row(70)], HasMoreAbove: true, OlderCursor: 700 },
      },
    });
    // The local completion is already reflected: equal-count reattachment reconciles, not replaces.
    expect(sequences(window)).toEqual([10, 20, 40, 50, 60, 70]);
    expect(window.snapshot.older).toEqual(settled.older);
    expect(window.snapshot.newer).toEqual(settled.newer);
    window.dispatch({
      kind: "reattachment-hydration",
      hydration: {
        ...replacement,
        SessionStatus: { ...replacement.SessionStatus, CompactionCount: 2 },
        TailSegment: { Entries: [row(70)], HasMoreAbove: true, OlderCursor: 700 },
      },
    });
    expect(sequences(window)).toEqual([70]);
    expect(window.snapshot.older.cursor).toBe(700);
  });

  it("classifies a hydration-reflected completion and keeps its marker inert across activity clear", () => {
    const window = new TranscriptWindow();
    expect(
      window.dispatch({
        kind: "initial-hydration",
        hydration: hydration([row(30)], 1, compacting, activeCompaction),
      }).kind,
    ).toBe("accepted");
    window.dispatch({ kind: "runtime-activity", activity: idle });
    const settled = window.snapshot;
    expect(
      window.dispatch({
        kind: "compaction-status",
        status: completed,
      }),
    ).toEqual({ kind: "accepted", effects: [] });
    expect(window.snapshot).toBe(settled);
    expect(sequences(window)).toEqual([30]);
  });
});
