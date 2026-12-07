import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import type { ComponentProps, ReactElement } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "bun:test";
import { QueryClient } from "@tanstack/react-query";

import type { ChatTranscriptPage } from "@/api";
import { TranscriptWindow, type TranscriptCommittedItem, type TranscriptRenderSlots } from "@/app-facade";
import { hydration, pagedTranscriptHistory, row } from "@/test-support/transcript-window";
import { deferred, runtimeApi, runtimeHost, RuntimeHarness, target } from "@/test-support/chat-runtime";
import {
  installResizeObserverGeometry,
  installVirtualizedScrollGeometry,
} from "@/test-support/resize-observer";

import { TranscriptWindowView } from "./index";

function installReducedMotionPreference(): () => void {
  const previous = Object.getOwnPropertyDescriptor(globalThis, "matchMedia");
  Object.defineProperty(globalThis, "matchMedia", {
    configurable: true,
    value: vi.fn((query: string) => ({
      matches: query === "(prefers-reduced-motion: reduce)",
      media: query,
      onchange: null,
      addListener: vi.fn(),
      removeListener: vi.fn(),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      dispatchEvent: vi.fn(),
    })),
  });
  return () => {
    if (previous === undefined) Reflect.deleteProperty(globalThis, "matchMedia");
    else Object.defineProperty(globalThis, "matchMedia", previous);
  };
}

function presentationOverrides(change: string): Partial<ComponentProps<typeof TranscriptWindowView>> {
  return {
    ...(change === "inset" ? { bottomInset: 40 } : {}),
    ...(change === "jump" ? { scrollRequest: Symbol() } : {}),
    ...(change === "update" ? { presentationUpdate: { kind: "replacement" } } : {}),
  };
}

let geometry: ReturnType<typeof installResizeObserverGeometry>;
const originalOffsetHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetHeight");
const originalOffsetWidth = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetWidth");

const reasoningIdentity = {
  Provider: { ItemID: "reasoning-item", SummaryIndex: 0 },
  Kent: null,
} as const;

function committedPromotions(): readonly TranscriptCommittedItem["row"][] {
  return [
    {
      Kind: "assistant",
      Locator: { event_sequence: 1, row_ordinal: 1 },
      Visibility: "ongoing",
      Integrity: 0,
      User: null,
      Assistant: {
        StepID: "step",
        StreamID: "assistant-stream",
        Text: "Committed assistant",
        CondensedText: "",
        Phase: "commentary",
        committed_at_unix_ms: null,
      },
      ToolCall: null,
      Tool: null,
      ReasoningTrace: null,
      Notice: null,
      ReviewerFeedback: null,
      ReviewerError: null,
    },
    {
      Kind: "tool",
      Locator: { event_sequence: 2, row_ordinal: 1 },
      Visibility: "ongoing",
      Integrity: 0,
      User: null,
      Assistant: null,
      ToolCall: null,
      Tool: {
        ViewedImageKind: null,
        StepID: "step",
        ToolCallID: "tool-call",
        ToolName: "shell",
        Text: "Committed tool",
        IsError: false,
        AnsweredBySessionID: null,
        AnsweredBySessionShortID: null,
        ResultSummary: "",
        CondensedText: "",
        Presentation: null,
      },
      ReasoningTrace: null,
      Notice: null,
      ReviewerFeedback: null,
      ReviewerError: null,
    },
    {
      Kind: "reasoning_trace",
      Locator: { event_sequence: 3, row_ordinal: 1 },
      Visibility: "ongoing",
      Integrity: 0,
      User: null,
      Assistant: null,
      ToolCall: null,
      Tool: null,
      ReasoningTrace: {
        StepID: "step",
        CompactText: "Committed reasoning",
        Text: "Committed reasoning detail",
        duration_ms: null,
        ProvisionalIdentity: reasoningIdentity,
      },
      Notice: null,
      ReviewerFeedback: null,
      ReviewerError: null,
    },
  ];
}

function reasoningRow(sequence: number, text: string, stepID = "step"): TranscriptCommittedItem["row"] {
  return {
    ...row(sequence),
    Kind: "reasoning_trace",
    User: null,
    ReasoningTrace: {
      StepID: stepID,
      CompactText: text,
      Text: text,
      duration_ms: null,
      ProvisionalIdentity: null,
    },
  };
}

const slots: TranscriptRenderSlots<ReactElement | null> = {
  user: (item) => <div data-testid={`family-${item.kind}`}>{item.value.Text}</div>,
  assistant: (item) => <div data-testid={`family-${item.kind}`}>{item.state}</div>,
  tool: (item) => <div data-testid={`family-${item.kind}`}>{item.state}</div>,
  reasoning: (group) => (
    <div data-key={group.key} data-testid={`family-${group.kind}`}>
      {group.members.map((member) => (
        <span key={member.key}>
          {member.state}: {member.value.Text}
        </span>
      ))}
    </div>
  ),
  notice: (item) => <div data-testid={`family-${item.kind}`} />,
  thinkingStatus: (item) =>
    item === null ? null : (
      <div data-testid="family-thinking-status">{item.kind === "text" ? item.text : item.kind}</div>
    ),
};

describe("TranscriptWindowView", () => {
  beforeEach(() => {
    geometry = installResizeObserverGeometry();
    Object.defineProperty(HTMLElement.prototype, "offsetHeight", { configurable: true, get: () => 600 });
    Object.defineProperty(HTMLElement.prototype, "offsetWidth", { configurable: true, get: () => 800 });
  });

  afterEach(() => {
    geometry.restore();
    if (originalOffsetHeight === undefined) Reflect.deleteProperty(HTMLElement.prototype, "offsetHeight");
    else Object.defineProperty(HTMLElement.prototype, "offsetHeight", originalOffsetHeight);
    if (originalOffsetWidth === undefined) Reflect.deleteProperty(HTMLElement.prototype, "offsetWidth");
    else Object.defineProperty(HTMLElement.prototype, "offsetWidth", originalOffsetWidth);
  });

  it("offers the assistant entrance only for a newly arriving response", () => {
    const initial = committedPromotions()[0];
    if (initial?.Assistant == null) throw new Error("Missing assistant fixture");
    const window = new TranscriptWindow();
    window.dispatch({ kind: "initial-hydration", hydration: hydration([initial]) });
    const liveUpdate = { kind: "content" } as const;
    const assistant = vi.fn(slots.assistant);
    const content = (update?: ComponentProps<typeof TranscriptWindowView>["presentationUpdate"]) => (
      <TranscriptWindowView
        boundaryErrorMessage={(error) => error.message}
        estimateSize={() => 60}
        onInput={vi.fn()}
        retryLabel="Retry"
        slots={{ ...slots, assistant }}
        snapshot={window.snapshot}
        presentationUpdate={update}
      />
    );
    const view = render(content());
    expect(assistant).toHaveBeenCalledWith(expect.objectContaining({ state: "committed" }), false);
    assistant.mockClear();
    window.dispatch({
      kind: "committed-row",
      row: {
        ...initial,
        Locator: { event_sequence: 2, row_ordinal: 1 },
        Assistant: { ...initial.Assistant, StreamID: "new-stream" },
      },
    });
    view.rerender(content(liveUpdate));
    expect(assistant).toHaveBeenCalledWith(expect.objectContaining({ key: "2:1" }), true);
    expect(assistant).toHaveBeenCalledWith(expect.objectContaining({ key: "1:1" }), false);
  });

  it("groups adjacent reasoning traces with the same Live Execution Step ID", () => {
    const window = new TranscriptWindow();
    window.dispatch({ kind: "initial-hydration", hydration: hydration([]) });
    window.dispatch({ kind: "committed-row", row: reasoningRow(1, "First summary") });
    window.dispatch({ kind: "committed-row", row: reasoningRow(2, "Second summary") });
    const sourceItems = structuredClone(window.snapshot.items);

    render(
      <TranscriptWindowView
        boundaryErrorMessage={(error) => error.message}
        estimateSize={() => 60}
        onInput={vi.fn()}
        retryLabel="Retry"
        slots={slots}
        snapshot={window.snapshot}
      />,
    );

    const groups = screen.getAllByTestId("family-reasoning_group");
    expect(groups).toHaveLength(1);
    expect(groups[0]).toHaveTextContent("First summary");
    expect(groups[0]).toHaveTextContent("Second summary");
    expect(window.snapshot.items).toEqual(sourceItems);
    expect(window.snapshot.items).toHaveLength(2);
    expect(window.snapshot.items.every((item) => item.kind === "reasoning_trace")).toBe(true);
  });

  it("starts a new reasoning group after intervening items and at a Live Execution boundary", () => {
    const window = new TranscriptWindow();
    window.dispatch({ kind: "initial-hydration", hydration: hydration([]) });
    window.dispatch({ kind: "committed-row", row: reasoningRow(1, "Before message") });
    window.dispatch({ kind: "committed-row", row: row(2) });
    window.dispatch({ kind: "committed-row", row: reasoningRow(3, "After message") });
    window.dispatch({ kind: "committed-row", row: reasoningRow(4, "Next Step", "next-step") });

    render(
      <TranscriptWindowView
        boundaryErrorMessage={(error) => error.message}
        estimateSize={() => 60}
        onInput={vi.fn()}
        retryLabel="Retry"
        slots={slots}
        snapshot={window.snapshot}
      />,
    );

    const groups = screen.getAllByTestId("family-reasoning_group");
    expect(groups).toHaveLength(3);
    expect(groups[0]).toHaveTextContent("Before message");
    expect(groups[1]).toHaveTextContent("After message");
    expect(groups[2]).toHaveTextContent("Next Step");
    expect(screen.getByText("Message 2")).toBeInTheDocument();
  });

  it("keeps split reasoning groups on distinct presentation identities", () => {
    const window = new TranscriptWindow();
    window.dispatch({
      kind: "initial-hydration",
      hydration: {
        ...hydration([]),
        ActiveReasoningTraces: [
          {
            StepID: "step",
            Identity: reasoningIdentity,
            CompactText: "Original live summary",
            Text: "Original live summary",
          },
        ],
      },
    });
    const content = () => (
      <TranscriptWindowView
        boundaryErrorMessage={(error) => error.message}
        estimateSize={() => 60}
        onInput={vi.fn()}
        retryLabel="Retry"
        slots={slots}
        snapshot={window.snapshot}
      />
    );
    const view = render(content());
    const originalKey = screen.getByTestId("family-reasoning_group").getAttribute("data-key");
    expect(originalKey).not.toBeNull();

    window.dispatch({ kind: "committed-row", row: reasoningRow(1, "Earlier completed summary") });
    view.rerender(content());

    const combined = screen.getByTestId("family-reasoning_group");
    expect(combined).toHaveAttribute("data-key", originalKey);
    expect(combined).toHaveTextContent("Earlier completed summary");
    expect(combined).toHaveTextContent("Original live summary");

    window.dispatch({ kind: "committed-row", row: row(2) });
    view.rerender(content());

    const groups = screen.getAllByTestId("family-reasoning_group");
    expect(groups).toHaveLength(2);
    expect(groups[0]).toHaveTextContent("Earlier completed summary");
    expect(groups[1]).toHaveTextContent("Original live summary");
    expect(groups[0]?.getAttribute("data-key")).not.toBe(groups[1]?.getAttribute("data-key"));
  });

  it("keeps local user content mounted when the same input is committed", () => {
    const window = new TranscriptWindow();
    window.dispatch({ kind: "initial-hydration", hydration: hydration([]) });
    const inputID = crypto.randomUUID();
    const text = "A submitted message";
    const committed = { ...row(1), User: { Text: text, QueueItemIDs: [inputID] } };
    const content = (local: boolean) => (
      <TranscriptWindowView
        boundaryErrorMessage={(error) => error.message}
        estimateSize={() => 60}
        localMessages={local ? [{ inputID, content: <div data-testid="family-user">{text}</div> }] : []}
        onInput={vi.fn()}
        retryLabel="Retry"
        slots={slots}
        snapshot={window.snapshot}
      />
    );
    const view = render(content(true));
    const preview = screen.getByTestId("family-user");
    window.dispatch({ kind: "committed-row", row: committed });
    view.rerender(content(false));

    expect(screen.getByTestId("family-user")).toBe(preview);
    expect(preview).toBeInTheDocument();
  });

  it.each([
    "confirmation",
    "addition",
    "removal",
    "reordering",
    "replacement",
    "inset",
    "jump",
    "update",
  ] as const)("preserves tail request semantics during submitted input %s", (change) => {
    const scrollGeometry = installVirtualizedScrollGeometry(600);
    const transcript = new TranscriptWindow();
    transcript.dispatch({
      kind: "initial-hydration",
      hydration: hydration(Array.from({ length: 20 }, (_, index) => row(index + 1))),
    });
    const inputIDs = [crypto.randomUUID(), crypto.randomUUID()] as const;
    const nextIDs = {
      confirmation: inputIDs,
      addition: [...inputIDs, crypto.randomUUID()],
      removal: inputIDs.slice(0, 1),
      reordering: [...inputIDs].reverse(),
      replacement: [inputIDs[0], crypto.randomUUID()],
      inset: inputIDs,
      jump: inputIDs,
      update: inputIDs,
    }[change];
    const content = (
      ids: readonly string[],
      overrides: Partial<ComponentProps<typeof TranscriptWindowView>> = {},
    ) => (
      <TranscriptWindowView
        boundaryErrorMessage={(error) => error.message}
        estimateSize={() => 600}
        localMessages={ids.map((inputID) => ({ inputID, content: <div /> }))}
        onInput={vi.fn()}
        overlay={(following) => <input type="checkbox" checked={following} readOnly />}
        retryLabel="Retry"
        slots={slots}
        snapshot={transcript.snapshot}
        {...overrides}
      />
    );
    const view = render(content(inputIDs));
    try {
      const list = screen.getByRole("list");
      list.scrollTop = list.scrollHeight - list.clientHeight;
      fireEvent.scroll(list);
      list.scrollTop = list.scrollHeight - list.clientHeight - 20;
      fireEvent.scroll(list);
      expect(screen.getByRole("checkbox")).toBeChecked();
      const before = list.scrollTop;
      expect(before).toBeGreaterThan(0);
      expect(before).toBeLessThan(list.scrollHeight - list.clientHeight);
      fireEvent.scroll(list);
      const scrolling = vi.spyOn(list, "scrollTo");
      view.rerender(content(nextIDs, presentationOverrides(change)));
      if (change === "confirmation" || change === "jump") {
        expect(list.scrollTop).toBe(before);
        if (change === "jump") {
          expect(scrolling).toHaveBeenCalledWith(expect.objectContaining({ behavior: "smooth" }));
        }
      } else {
        expect(list.scrollTop).toBe(list.scrollHeight - list.clientHeight);
      }
    } finally {
      view.unmount();
      scrollGeometry.restore();
    }
  });

  it("scrolls to the accepted tail after hydration and a committed notice", async () => {
    const scrollGeometry = installVirtualizedScrollGeometry(600);
    const restoreMatchMedia = installReducedMotionPreference();
    const history = pagedTranscriptHistory();
    const newestRead = deferred<ChatTranscriptPage>();
    const pages = [
      Promise.resolve(history.initialPage),
      ...history.steps.flatMap((step) => (step.kind === "page" ? [Promise.resolve(step.page)] : [])),
      newestRead.promise,
    ];
    const fixture = runtimeApi({ pages });
    const owner = new RuntimeHarness(fixture.api, target, new QueryClient(), runtimeHost());
    owner.start();
    let view: ReturnType<typeof render> | undefined;
    const content = () => (
      <TranscriptWindowView
        boundaryErrorMessage={(error) => error.message}
        estimateSize={() => 60}
        onInput={vi.fn()}
        overlay={(following) => <input type="checkbox" checked={following} readOnly />}
        presentationUpdate={owner.snapshot.transcriptPresentationUpdate}
        retryLabel="Retry"
        slots={slots}
        snapshot={owner.snapshot.transcript}
      />
    );
    try {
      await waitFor(() => {
        expect(owner.snapshot.transcript.opening.kind).toBe("ready");
      });
      for (const step of history.steps) {
        if (step.kind === "viewport") {
          owner.transcript.dispatch(step.input);
        } else {
          owner.transcript.dispatch({
            kind: "edge-visit",
            direction: "older",
            older: true,
            newer: false,
          });
          await waitFor(() => {
            expect(owner.snapshot.transcript.older).toEqual({
              kind: "idle",
              cursor: step.page.olderCursor,
            });
          });
        }
      }
      view = render(content());
      const list = screen.getByRole("list");
      list.scrollTop = 0;
      fireEvent.scroll(list);
      expect(screen.getByRole("checkbox")).not.toBeChecked();

      owner.transcript.dispatch({ kind: "latest-reload-start" });
      await waitFor(() => {
        expect(fixture.getTranscriptPage).toHaveBeenCalledTimes(pages.length);
      });
      const tail = Array.from({ length: 20 }, (_, index) => row(81 + index));
      await act(async () => {
        fixture.handlers[0]?.onEvent({
          sequence: 1,
          kind: "hydration",
          payload: {
            ...hydration(tail),
            TailSegment: { Entries: tail, OlderCursor: 800, HasMoreAbove: true },
          },
        });
        fixture.handlers[0]?.onEvent({
          sequence: 2,
          kind: "committed_row",
          payload: {
            ...row(101),
            Kind: "notice",
            User: null,
            Notice: { Reason: "provider_overload", Severity: "info" },
          },
        });
      });

      const scrolling = vi.spyOn(list, "scrollTo");
      view.rerender(content());
      await waitFor(() => {
        expect(list.scrollTop).toBe(list.scrollHeight - list.clientHeight);
      });
      expect(scrolling).toHaveBeenCalledWith(expect.objectContaining({ behavior: "auto" }));
    } finally {
      view?.unmount();
      owner.dispose();
      scrollGeometry.restore();
      restoreMatchMedia();
    }
  });

  it("keeps typed family presentations mounted through committed promotion", () => {
    const window = new TranscriptWindow();
    const initial = hydration([]);
    window.dispatch({
      kind: "initial-hydration",
      hydration: {
        ...initial,
        ActiveAssistants: [
          {
            StepID: "step",
            StreamID: "assistant-stream",
            Phase: "commentary",
            Text: "Live assistant",
            SourceState: "streaming",
          },
        ],
        InFlightTools: [
          {
            StepID: "step",
            ToolCallID: "tool-call",
            ToolName: "shell",
            Presentation: null,
          },
        ],
        ActiveReasoningTraces: [
          {
            StepID: "step",
            Identity: reasoningIdentity,
            CompactText: "Live reasoning",
            Text: "Live reasoning detail",
          },
        ],
      },
    });
    const onInput = vi.fn();
    const content = () => (
      <TranscriptWindowView
        boundaryErrorMessage={(error) => error.message}
        estimateSize={() => 60}
        onInput={onInput}
        retryLabel="Retry"
        slots={slots}
        snapshot={window.snapshot}
      />
    );
    const view = render(content());
    const before = new Map(
      ["assistant", "tool", "reasoning_group"].map((family) => [
        family,
        screen.getByTestId(`family-${family}`),
      ]),
    );
    for (const row of committedPromotions()) {
      if (row.Tool !== null) {
        expect(
          window.dispatch({
            kind: "committed-row",
            row: {
              ...row,
              Kind: "tool_call",
              Tool: null,
              ToolCall: { StepID: "step", ToolCallID: "tool-call", ToolName: "shell" },
            },
          }).kind,
        ).toBe("accepted");
        view.rerender(content());
        const previous = before.get("tool");
        if (previous === undefined) throw new Error("Missing initial tool presentation.");
        expect(screen.getByTestId("family-tool_call")).toBe(previous);
      }
      expect(window.dispatch({ kind: "committed-row", row }).kind).toBe("accepted");
    }
    view.rerender(
      <TranscriptWindowView
        boundaryErrorMessage={(error) => error.message}
        estimateSize={() => 60}
        onInput={onInput}
        retryLabel="Retry"
        slots={slots}
        snapshot={window.snapshot}
      />,
    );

    for (const family of ["assistant", "tool", "reasoning_group"]) {
      const presentation = screen.getByTestId(`family-${family}`);
      const previous = before.get(family);
      if (previous === undefined) throw new Error(`Missing initial presentation for ${family}.`);
      expect(presentation === previous).toBe(true);
      expect(presentation).toHaveTextContent("committed");
    }
  });

  it("derives exact edge failure presentation from the reducer snapshot and emits its Retry transition", () => {
    const window = new TranscriptWindow();
    window.dispatch({
      kind: "initial-hydration",
      hydration: {
        ...hydration([]),
        TailSegment: { Entries: [], HasMoreAbove: true, OlderCursor: 987 },
      },
    });
    const request = window.dispatch({
      kind: "edge-visit",
      direction: "older",
      older: true,
      newer: false,
    }).effects[0];
    if (request?.kind !== "page-request" || request.request.kind !== "edge")
      throw new Error("Expected older page request.");
    const onInput = vi.fn();
    const boundaryErrorMessage = vi.fn(() => "Localized history failure");

    const view = render(
      <TranscriptWindowView
        boundaryErrorMessage={boundaryErrorMessage}
        estimateSize={() => 60}
        onInput={onInput}
        retryLabel="Retry"
        slots={slots}
        snapshot={window.snapshot}
      />,
    );
    expect(screen.getByRole("status")).toBeInTheDocument();

    const error = new Error("History read failed");
    window.dispatch({ kind: "page-failure", request: request.request, error });
    view.rerender(
      <TranscriptWindowView
        boundaryErrorMessage={boundaryErrorMessage}
        estimateSize={() => 60}
        onInput={onInput}
        retryLabel="Retry"
        slots={slots}
        snapshot={window.snapshot}
      />,
    );

    expect(boundaryErrorMessage).toHaveBeenCalledWith(error);
    fireEvent.click(within(screen.getByRole("alert")).getByRole("button"));
    expect(onInput).toHaveBeenCalledTimes(1);
    expect(onInput).toHaveBeenCalledWith({ kind: "retry", direction: "older" });
  });
});
