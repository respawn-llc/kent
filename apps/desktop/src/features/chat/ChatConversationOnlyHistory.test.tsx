import { afterEach, beforeEach, expect, it, vi } from "bun:test";
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { EntryVisibility, type ChatTranscriptPage } from "@/api";
import { appI18n } from "@/i18n";
import {
  assistant,
  boundedPage,
  choose,
  entry,
  expandTool,
  expectOnScreen,
  expectOrder,
  handler,
  history,
  identifyOptions,
  measureOffsets,
  mountedChat,
  mountPagedHistory,
  newerEdge,
  notice,
  olderEdge,
  reasoning,
  reduceMotion,
  reportPatch,
  rowHeight,
  rowStart,
  rowTop,
  scroll,
  setCompact,
  setHistoryDetail,
  settleLayout,
  text,
  tool,
  transcriptRowHeight,
  userRow,
  type PageRead,
  type User,
} from "@/test-support/chat-destination";
import { deferred, hydration, runtimeUpdate, transcriptPage } from "@/test-support/chat-runtime";
import { row } from "@/test-support/transcript-window";
import { installChatStorageFixture } from "./chatStorageFixture";

let restoreStorage: () => void;
beforeEach(() => {
  restoreStorage = installChatStorageFixture();
});
afterEach(() => {
  restoreStorage();
});

function measureTranscriptRows(height = rowHeight) {
  measureOffsets((element) => transcriptRowHeight(element, height));
}

it.each([9, 0])(
  "keeps the first surviving message below a disappearing row with %i earlier messages and clamps only the result",
  async (earlier) => {
    reduceMotion();
    const anchor = "Anchor after tool details";
    const removed = "Hidden tables before answer";
    const filler = Array.from({ length: earlier }, (_, i) => row(i + 1));
    const entries = [
      ...filler,
      tool(12, removed, "Fixture: first lookup output"),
      tool(13, "Second hidden table", "Fixture: second lookup output"),
      assistant(14, anchor),
    ];
    measureTranscriptRows(100);
    const { hydrate } = mountedChat(entries, undefined, { height: 300 });
    await hydrate();
    const list = screen.getByRole("list");
    expect(await history().findByText(anchor)).toBeVisible();
    scroll(list, rowStart(list, removed), "older");
    await settleLayout();
    expect(rowTop(list, anchor)).toBe(200);
    await setCompact(userEvent.setup({ delay: null }), true);
    await settleLayout();
    expect(rowStart(list, anchor)).toBe(earlier * 100);
    const maximum = Math.max(0, list.scrollHeight - list.clientHeight);
    if (earlier === 9) expect(maximum).toBe(800);
    const expectedTarget = Math.min(maximum, Math.max(0, earlier * 100 - 200));
    expect(list.scrollTop).toBe(expectedTarget);
    expect(rowTop(list, anchor)).toBe(earlier * 100 - expectedTarget);
  },
);

it("keeps a visible commentary anchor when tools between it and a final answer are removed", async () => {
  const tools = "Inspect account export";
  const entries = [
    ...Array.from({ length: 11 }, (_, i) => row(i + 1)),
    tool(12, "Lookup before commentary", "Fixture: earlier table"),
    assistant(13, text.comment, "commentary"),
    tool(14, tools, "Fixture: account export"),
    assistant(15, text.final),
    ...Array.from({ length: 12 }, (_, i) => row(i + 16)),
  ];
  const { hydrate, geometry } = mountedChat(entries, undefined, { height: 180 });
  await hydrate();
  const list = screen.getByRole("list");
  act(() => {
    geometry.resize(list, 1500);
  });
  expect(await history().findByText(text.comment)).toBeVisible();
  const user = userEvent.setup({ delay: null });
  await setCompact(user, true);
  const option = await identifyOptions(user, [text.comment, tools]);
  await choose(user, option(text.comment), true);
  await choose(user, option(tools), true);
  const commentaryStart = rowStart(list, text.comment);
  act(() => {
    geometry.resize(list, 180);
  });
  scroll(list, commentaryStart - 13, "older");
  await settleLayout();
  expect(rowTop(list, text.comment)).toBe(13);
  const distance = rowTop(list, text.final) - rowTop(list, text.comment);
  expect(rowTop(list, text.final)).toBeLessThan(list.clientHeight);
  await choose(user, option(tools), false);
  expect(rowTop(list, text.comment)).toBe(13);
  expect(rowTop(list, text.final) - rowTop(list, text.comment)).toBeLessThan(distance);
  const newAnchor = "Message 20";
  scroll(list, rowStart(list, newAnchor) + 10, "newer");
  await settleLayout();
  expect(rowTop(list, newAnchor)).toBe(-10);
  const offset = rowTop(list, newAnchor);
  await setCompact(user, false);
  expect(rowTop(list, newAnchor)).toBe(offset);
});

it("preserves the first surviving detail after the prior visible tool rows disappear", async () => {
  const toolProbe = "Inspect account export";
  const entries = [
    ...Array.from({ length: 10 }, (_, i) => row(i + 1)),
    tool(11, toolProbe, "Fixture: account export"),
    tool(12, "Scan report", "Fixture: report"),
    reasoning(13, text.reason),
    tool(14, "Find ledger", "Fixture: ledger"),
    tool(15, "Read ledger", "Fixture: closing balance"),
    tool(16, "Inspect notes", "Fixture: notes"),
    ...Array.from({ length: 10 }, (_, i) => row(i + 17)),
  ];
  const { hydrate, geometry } = mountedChat(entries, undefined, { height: 1500 });
  await hydrate();
  expect(await history().findByText(toolProbe)).toBeVisible();
  const user = userEvent.setup({ delay: null });
  await setCompact(user, true);
  const option = await identifyOptions(user, [toolProbe, text.reason]);
  await choose(user, option(toolProbe), true);
  await choose(user, option(text.reason), true);
  const list = screen.getByRole("list");
  const toolStart = rowStart(list, toolProbe);
  act(() => {
    geometry.resize(list, 160);
  });
  scroll(list, toolStart + 10, "older");
  await settleLayout();
  const offset = rowTop(list, text.reason);
  expect(rowTop(list, toolProbe)).toBe(-10);
  expect(offset).toBeGreaterThan(0);
  expect(offset).toBeLessThan(list.clientHeight);
  expect(rowTop(list, "Message 17")).toBeGreaterThanOrEqual(list.clientHeight);
  await choose(user, option(toolProbe), false);
  await settleLayout();
  expect(history().queryByText(toolProbe)).not.toBeInTheDocument();
  expect(rowTop(list, text.reason)).toBe(offset);
});

it("preserves the message offset when different checkboxes show the same number of rows between the same endpoints", async () => {
  reduceMotion();
  const command = "Read the forecast spreadsheet";
  const anchor = "Forecast totals";
  const working = appI18n.t("chatTranscript.working");
  const entries = [
    ...Array.from({ length: 10 }, (_, i) => row(i + 1)),
    tool(11, command, "Fixture: forecast workbook"),
    assistant(12, anchor),
    assistant(13, text.comment, "commentary"),
    ...Array.from({ length: 10 }, (_, i) => row(i + 14)),
  ];
  measureTranscriptRows();
  const { hydrate, geometry } = mountedChat(entries, undefined, { height: 1100 });
  await hydrate();
  expect(await history().findByText(anchor)).toBeVisible();
  expect(await history().findByText(working)).toBeVisible();
  expectOrder("Message 1", command, anchor, text.comment, "Message 23", working);
  const user = userEvent.setup({ delay: null });
  await setCompact(user, true);
  const option = await identifyOptions(user, [command, text.comment]);
  await choose(user, option(command), true);
  const first = entry("Message 1");
  const last = entry("Message 23");
  expect(first).toBeDefined();
  expect(last).toBeDefined();
  const before = history().getAllByRole("listitem");
  expect(before[0]).toBe(first);
  expect(before.at(-2)).toBe(last);
  expect(before.at(-1)).toBe(entry(working));
  expectOrder(command, anchor);
  const list = screen.getByRole("list");
  const originalHeight = list.scrollHeight;
  const initialStart = rowStart(list, anchor);
  act(() => {
    geometry.resize(list, 160);
  });
  scroll(list, initialStart - 13, "older");
  await settleLayout();
  const originalStart = rowStart(list, anchor);
  expect(rowTop(list, anchor)).toBe(13);

  await choose(user, option(command), false);
  expect(rowTop(list, anchor)).toBe(13);
  await choose(user, option(text.comment), true);
  await settleLayout();
  expect(history().queryByText(command)).not.toBeInTheDocument();
  expectOrder(anchor, text.comment);
  expect(rowTop(list, anchor)).toBe(13);
  expect(rowStart(list, anchor)).toBe(originalStart - rowHeight);
  expect(list.scrollHeight).toBe(originalHeight);

  act(() => {
    geometry.resize(list, 1100);
  });
  await settleLayout();
  const after = history().getAllByRole("listitem");
  expect(after).toHaveLength(before.length);
  expect(after[0]).toBe(entry("Message 1"));
  expect(after.at(-2)).toBe(entry("Message 23"));
  expect(after.at(-1)).toBe(entry(working));
  expect(history().getByText(text.comment)).toBeVisible();
});

it("restores a surviving anchor far outside the viewport at the pre-change scroll offset", async () => {
  reduceMotion();
  const anchor = "Balance after the imported records";
  const precedingRows = 18;
  const removedRows = 45;
  const entries = [
    ...Array.from({ length: precedingRows }, (_, i) => row(i + 1)),
    ...Array.from({ length: removedRows }, (_, i) =>
      tool(i + 20, `Import batch ${String(i + 1)}`, "Fixture: batch output"),
    ),
    assistant(70, anchor),
    ...Array.from({ length: 80 }, (_, i) => row(i + 71)),
  ];
  measureTranscriptRows();
  const { hydrate, geometry } = mountedChat(entries, undefined, { height: 6200 });
  await hydrate();
  expect(await history().findByText(anchor)).toBeVisible();
  const list = screen.getByRole("list");
  const originalStart = rowStart(list, anchor);
  expect(originalStart).toBe((precedingRows + removedRows) * rowHeight);
  act(() => {
    geometry.resize(list, 160);
  });
  scroll(list, originalStart + 9, "older");
  await settleLayout();
  const oldScroll = list.scrollTop;
  expect(rowTop(list, anchor)).toBe(-9);

  await setCompact(userEvent.setup({ delay: null }), true);
  await settleLayout();
  const newStart = rowStart(list, anchor);
  expect(newStart).toBe(precedingRows * rowHeight);
  expect(oldScroll).toBeLessThan(list.scrollHeight - list.clientHeight);
  // The old offset still fits, but the anchor has moved more than ten viewports above it.
  expect(oldScroll - (newStart + rowHeight)).toBeGreaterThan(10 * list.clientHeight);
  expect(list.scrollTop).toBe(newStart + 9);
  expect(rowTop(list, anchor)).toBe(-9);
});

it.each(["successor and predecessor", "predecessor", "no message"] as const)(
  "restores a reading position from an oversized diff when there is a %s",
  async (neighbor) => {
    reduceMotion();
    const path = "report.txt";
    const added = "Closing balance: 42";
    const predecessor = "Report request before the change";
    const successor = "Report confirmation after the change";
    const hasSuccessor = neighbor === "successor and predecessor";
    const olderCursor = neighbor === "no message" ? null : 8051;
    const diff = reportPatch(20, path, added);
    const predecessorRow = userRow(10, predecessor);
    const earlier = hasSuccessor
      ? [predecessorRow, diff]
      : neighbor === "predecessor"
        ? [predecessorRow]
        : [];
    const head = hasSuccessor ? [assistant(30, successor)] : [diff];
    const predecessorHeight = 700;
    const expandedDiffHeight = 900;
    measureOffsets((element) => {
      if (element.getAttribute("role") !== "listitem") return undefined;
      const contents = within(element);
      if (contents.queryByText(added) !== null) return expandedDiffHeight;
      // Selecting the predecessor should keep the successor beyond the viewport.
      return hasSuccessor && contents.queryByText(predecessor) !== null ? predecessorHeight : undefined;
    });
    const opening = deferred<ChatTranscriptPage>();
    const { hydrate, geometry } = mountedChat(
      head,
      (services) => {
        vi.spyOn(services.api.chat, "getTranscriptPage").mockImplementation(async (_, read) =>
          read === undefined
            ? opening.promise
            : {
                ...transcriptPage(null),
                entries: earlier,
                newerCursor: olderCursor,
                hasMoreBelow: olderCursor !== null,
              },
        );
      },
      { olderCursor, height: 190 },
    );
    await hydrate();
    await act(async () => {
      opening.resolve({ ...transcriptPage(olderCursor), entries: head });
    });
    const list = screen.getByRole("list");
    if (hasSuccessor) await olderEdge(list);
    expect(await history().findByText(path)).toBeVisible();
    if (hasSuccessor) {
      expectOrder(predecessor, path, successor);
      expect(rowStart(list, path) - rowStart(list, predecessor)).toBe(predecessorHeight);
    }
    const user = userEvent.setup({ delay: null });
    await expandTool(user, path, added);
    const diffRow = entry(path);
    if (!(diffRow instanceof HTMLElement)) throw new Error("Missing the expanded diff.");
    act(() => {
      geometry.resize(diffRow, expandedDiffHeight);
    });
    scroll(list, rowStart(list, path) + 260, "older");
    await settleLayout();
    const diffTop = rowTop(list, path);
    expect(diffTop).toBe(-260);
    expect(diffTop + diffRow.offsetHeight).toBeGreaterThan(list.clientHeight);
    if (neighbor !== "no message") expectAboveScreen(list, predecessor);
    if (hasSuccessor) {
      expect(rowTop(list, successor)).toBeGreaterThanOrEqual(list.clientHeight);
    }
    await setCompact(user, true);
    await settleLayout();
    expect(history().queryByText(added)).not.toBeInTheDocument();
    if (neighbor !== "no message") {
      const expected = hasSuccessor ? successor : predecessor;
      expect(await history().findByText(expected)).toBeVisible();
      expectOnScreen(list, expected);
    }
    await setCompact(user, false);
    expect(await history().findByText(path)).toBeVisible();
    await expandTool(user, path, added);
  },
);

it.each([
  "a later message",
  "no later message",
  "a later message after Retry",
  "a later message after scrolling",
] as const)("revisits a provisional predecessor when evicted history contains %s", async (ending) => {
  reduceMotion();
  const user = userEvent.setup({ delay: null });
  const predecessor = "Check monthly balances";
  const successor = "The balances match";
  const tools = (start: number) =>
    Array.from({ length: 12 }, (_, i) =>
      tool(start + i, `Inspect balance ${String(start + i)}`, "Balance checked"),
    );
  const hasSuccessor = ending !== "no later message";
  const tail = boundedPage(300, null, hasSuccessor ? [assistant(80, successor), row(81)] : tools(80));
  // With a single row taller than the viewport, the two positions cannot both be visible.
  const fixture = mountPagedHistory(tail, 150, 260);
  await fixture.hydrate();
  const list = screen.getByRole("list");
  const beforeTail = boundedPage(200, 300, tools(60));
  await olderEdge(list);
  await fixture.deliverPage({ direction: "older", value: 300 }, beforeTail);
  await olderEdge(list);
  await fixture.deliverPage({ direction: "older", value: 200 }, boundedPage(100, 200, tools(40)));
  await olderEdge(list);
  await fixture.deliverPage(
    { direction: "older", value: 100 },
    boundedPage(null, 100, [userRow(10, predecessor), ...tools(20)]),
  );
  await olderEdge(list);
  await fixture.stable();
  scroll(list, rowStart(list, "Inspect balance 20"), "newer");
  await settleLayout();
  expectOnScreen(list, "Inspect balance 20");
  expectAboveScreen(list, predecessor);
  expect(history().queryByText(successor)).not.toBeInTheDocument();

  await setCompact(user, true);
  await fixture.deliverPage({ direction: "newer", value: 200 }, beforeTail);
  const boundary = { direction: "newer", value: 300 } as const;
  if (ending === "a later message after Retry") {
    const blocked = await fixture.take(boundary);
    await act(async () => {
      blocked.reject(new Error("Fixture: unavailable balance page"));
    });
    const retry = await retryButton();
    expectOnScreen(list, predecessor);
    await user.click(retry);
  }
  const read = await fixture.take(boundary);
  expectOnScreen(list, predecessor);
  if (ending === "a later message after scrolling") {
    scroll(list, 50, "newer");
    await settleLayout();
    expect(rowTop(list, predecessor)).toBe(-50);
  }
  await act(async () => {
    read.resolve(tail);
  });
  await fixture.stable();
  if (ending === "a later message after scrolling") {
    expect(rowTop(list, predecessor)).toBe(-50);
    return;
  }
  const expected = hasSuccessor ? successor : predecessor;
  expectOnScreen(list, expected);

  await fixture.send({ kind: "committed_row", sequence: 2, payload: assistant(100, "A new answer") });
  await fixture.stable();
  expectOnScreen(list, expected);
});

it.each(["reading the middle", "following the tail"] as const)(
  "restores the same part of a tool-only history after showing an empty conversation while %s",
  async (position) => {
    reduceMotion();
    const commands = Array.from({ length: 40 }, (_, index) => {
      const sequence = index + 1;
      return {
        summary: `Inspect shard ${String(sequence)}`,
        output: `Shard ${String(sequence)} checked`,
        sequence,
      };
    });
    const entries = commands.map(({ sequence, summary, output }) => tool(sequence, summary, output));
    const { hydrate } = mountPagedHistory(boundedPage(null, null, entries), 200);
    await hydrate({ RuntimeReadModelUpdate: runtimeUpdate(2, 1, "registered_idle").payload });
    const list = screen.getByRole("list");
    const user = userEvent.setup({ delay: null });
    await waitFor(() => {
      expect(list.scrollTop).toBe(list.scrollHeight - list.clientHeight);
    });
    expect(list.scrollTop).toBeGreaterThan(0);

    const anchor = commands[position === "reading the middle" ? 10 : 39];
    if (anchor === undefined) throw new Error("Missing shard history fixture.");
    if (position === "reading the middle") {
      scroll(list, 10 * rowHeight, "older");
      await settleLayout();
      expect(list.scrollTop).toBeLessThan(list.scrollHeight - list.clientHeight);
    }
    expectOnScreen(list, anchor.summary);
    const before = rowTop(list, anchor.summary);
    const offset = list.scrollTop;

    await setCompact(user, true);
    await settleLayout();
    for (const { summary } of commands) expect(history().queryByText(summary)).not.toBeInTheDocument();

    await setCompact(user, false);
    await settleLayout();
    expect(list.scrollTop).toBe(offset);
    expect(rowTop(list, anchor.summary)).toBe(before);
    await expandTool(user, anchor.summary, anchor.output);
  },
);

const segments = ["A0", "A1", "A2", "A3", "G1", "G2", "G3", "G4", "B", "C", "T"] as const;
type Segment = (typeof segments)[number];
const cursorByPage = new Map(
  segments.map((segment, index) => [segment, index === 0 ? null : 701 + index * 179]),
);
const messagesPerPage = 24;
const historyRowHeight = 120;
const historyViewportHeight = 5 * historyRowHeight;
const conversationPageHeight = messagesPerPage * historyRowHeight;
const firstMarker = (segment: Segment) => `${segment} message 1`;
const lastMarker = (segment: Segment) => `${segment} message ${String(messagesPerPage)}`;
const gapMarker = (segment: Segment) => `Details from ${segment}`;
const gapPayload = (segment: Segment) => `Fixture: result in segment ${segment}`;
const tailMarker = "Active-tail command 23";
const toolsOptionProbe = "Lookup in conversation B";
const retryButton = async (scope?: HTMLElement) =>
  (scope === undefined ? screen : within(scope)).findByRole("button", { name: appI18n.t("app.retry") });

async function olderRetryButton() {
  const boundary = await screen.findByTestId("virtual-boundary-previous");
  return retryButton(boundary);
}

function cursorFor(segment: Segment) {
  const cursor = cursorByPage.get(segment);
  if (cursor === undefined) throw new Error(`No boundary defined for ${segment}.`);
  return cursor;
}

function historyPage(segment: Segment): ChatTranscriptPage {
  const index = segments.indexOf(segment);
  return boundedPage(cursorFor(segment), nextCursor(segment), segmentRows(segment, (index + 1) * 100));
}

function segmentRows(segment: Segment, firstSequence: number): ChatTranscriptPage["entries"] {
  const gaps: readonly Segment[] = ["G1", "G2", "G3", "G4"];
  if (gaps.includes(segment)) return [tool(firstSequence, gapMarker(segment), gapPayload(segment))];
  if (segment === "T") {
    return Array.from({ length: 24 }, (_, i) =>
      tool(firstSequence + i, `Active-tail command ${String(i + 1)}`, `Fixture: output ${String(i + 1)}`),
    );
  }
  const messages = Array.from({ length: messagesPerPage }, (_, i) =>
    userRow(firstSequence + i * 2, `${segment} message ${String(i + 1)}`),
  );
  return segment === "B"
    ? [
        ...messages.slice(0, 12),
        tool(firstSequence + 23, toolsOptionProbe, "Fixture: B lookup output"),
        ...messages.slice(12),
      ]
    : messages;
}

function nextCursor(segment: Segment) {
  const next = segments[segments.indexOf(segment) + 1];
  return next === undefined ? null : cursorFor(next);
}

function seek(direction: PageRead["direction"], page: Segment): PageRead {
  const value = direction === "newer" ? cursorFor(page) : nextCursor(page);
  if (value === null) throw new Error(`Cannot request ${page} from ${direction} edge.`);
  return { direction, value };
}

function makeLongChat() {
  const fixture = mountPagedHistory(historyPage("T"), historyViewportHeight, historyRowHeight);
  const deliver = async (read: PageRead | null, page: Segment) =>
    fixture.deliverPage(read, historyPage(page));
  async function openCompact(user: User) {
    await fixture.hydrate();
    expect(await history().findByText(tailMarker)).toBeVisible();
    await setCompact(user, true);
    expect(history().queryByText(tailMarker)).not.toBeInTheDocument();
    await deliver(seek("older", "C"), "C");
    await fixture.stable();
    return screen.getByRole("list");
  }
  return { ...fixture, openCompact, deliver };
}

async function moveToB(fixture: ReturnType<typeof makeLongChat>, list: HTMLElement) {
  await olderEdge(list);
  await fixture.deliver(seek("older", "B"), "B");
  await fixture.stable();
}

function expectAboveScreen(list: HTMLElement, marker: string) {
  const row = entry(marker);
  if (row === undefined) throw new Error(`Missing transcript fixture row: ${marker}`);
  expect(rowTop(list, marker) + row.offsetHeight).toBeLessThanOrEqual(0);
}

it("keeps a subscribed message in the current segment while earlier pages fill its viewport", async () => {
  reduceMotion();
  const user = userEvent.setup({ delay: null });
  const latest = "Report follow-up sent from the current turn";
  const markers = ["January report request", "February report request", "March report request"] as const;
  const tail = boundedPage(300, null, [notice(40, text.carryover, "info", "manual_compaction_carryover")]);
  const fixture = mountPagedHistory(tail, 260);
  await fixture.hydrate();
  const list = screen.getByRole("list");
  await setCompact(user, true);
  expect(history().queryByText(text.carryover)).not.toBeInTheDocument();
  await fixture.send({ kind: "committed_row", sequence: 2, payload: userRow(41, latest) });
  for (const [index, older, newer] of [
    [2, 200, 300],
    [1, 100, 200],
    [0, null, 100],
  ] as const) {
    await olderEdge(list);
    expectOnScreen(list, latest);
    await fixture.deliverPage(
      { direction: "older", value: newer },
      boundedPage(older, newer, [userRow(10 * (index + 1), markers[index])]),
    );
  }
  await fixture.stable();
  expect(history().getAllByText(latest)).toHaveLength(1);
  expectOrder(...markers, latest);
  for (const marker of [...markers, latest]) expectOnScreen(list, marker);
});

it("recovers already skipped tools when the selection expands during an interior page read", async () => {
  reduceMotion();
  const user = userEvent.setup({ delay: null });
  const first = "Start the invoice audit";
  const last = "The invoice audit is ready";
  const details = [
    "Read the invoice register",
    "Check duplicate invoices",
    "Compare the audit totals",
  ] as const;
  const detailPage = (index: 0 | 1 | 2) =>
    boundedPage((index + 1) * 100, (index + 2) * 100, [
      tool((index + 2) * 10, details[index], `Fixture: invoice audit ${String(index + 1)}`),
    ]);
  const fixture = mountPagedHistory(boundedPage(400, null, [assistant(50, last)]), 300);
  await fixture.hydrate();
  await setCompact(user, true);
  const list = screen.getByRole("list");
  for (const index of [2, 1, 0] as const) {
    await olderEdge(list);
    const page = detailPage(index);
    await fixture.deliverPage({ direction: "older", value: (index + 2) * 100 }, page);
  }
  await fixture.deliverPage({ direction: "older", value: 100 }, boundedPage(null, 100, [userRow(10, first)]));
  await fixture.stable();
  expectOnScreen(list, first);
  expectOnScreen(list, last);
  const anchor = rowTop(list, first);

  await setHistoryDetail(user, "errors");
  await fixture.deliverPage({ direction: "newer", value: 100 }, detailPage(0));
  const inFlight = await fixture.take({ direction: "newer", value: 200 });
  expect(history().queryByText(details[0])).not.toBeInTheDocument();
  const admitted = fixture.requests.length;
  await setCompact(user, false);
  expect(fixture.requests).toHaveLength(admitted);
  expect(rowTop(list, first)).toBe(anchor);
  await act(async () => {
    inFlight.resolve(detailPage(1));
  });
  expect(await history().findByText(details[1])).toBeVisible();

  const remaining = new Map([
    [100, detailPage(0)],
    [300, detailPage(2)],
  ]);
  while (remaining.size > 0) {
    const candidates: (PageRead | null | undefined)[] = Array.from(remaining.keys(), (value) => ({
      direction: "newer",
      value,
    }));
    // The accepted page can split the gap. Either remaining part may be read first.
    const expectedIndex = admitted + 2 - remaining.size;
    await waitFor(() => {
      expect(candidates).toContainEqual(fixture.requests[expectedIndex]);
    });
    const read = fixture.requests[expectedIndex];
    const page = read == null ? undefined : remaining.get(read.value);
    if (read == null || page === undefined)
      throw new Error("Expected an adjacent read for a missing tool page.");
    await fixture.deliverPage(read, page);
    remaining.delete(read.value);
  }
  await fixture.stable();
  expectOrder(first, ...details, last);
  for (const marker of [first, ...details, last]) {
    expect(history().getAllByText(marker)).toHaveLength(1);
    expectOnScreen(list, marker);
  }
  expect(rowTop(list, first)).toBe(anchor);
});

it("offers Retry when restoring tools beyond the last message at a filtered-empty tail", async () => {
  reduceMotion();
  const user = userEvent.setup({ delay: null });
  const first = "Review the expense ledger";
  const detail = "Inspect ledger entries";
  const result = "Fixture: ledger reconciliation output";
  const newest = "Ledger reminder from the previous turn";
  const fixture = mountPagedHistory(boundedPage(200, null, [notice(30, newest, "warning")]), 240);
  await fixture.hydrate();
  await setCompact(user, true);
  const list = screen.getByRole("list");
  const page = boundedPage(100, 200, [tool(20, detail, result)]);
  await fixture.deliverPage({ direction: "older", value: 200 }, page);
  await fixture.deliverPage({ direction: "older", value: 100 }, boundedPage(null, 100, [userRow(10, first)]));
  await newerEdge(list);
  await fixture.stable();
  expectOnScreen(list, first);
  expect(history().queryByText(detail)).not.toBeInTheDocument();
  expect(history().queryByText(newest)).not.toBeInTheDocument();
  const anchor = rowTop(list, first);
  await setHistoryDetail(user, "tools");
  const boundary = { direction: "newer", value: 100 } as const;
  const blocked = await fixture.take(boundary);
  await act(async () => {
    blocked.reject(new Error("Fixture: unavailable ledger page"));
  });
  const retry = await retryButton(list);
  expect(screen.getAllByRole("button", { name: appI18n.t("app.retry") })).toEqual([retry]);
  expect(rowTop(list, first)).toBe(anchor);
  await fixture.stable();
  await user.click(retry);
  await fixture.deliverPage(boundary, page);
  await fixture.stable();
  expectOrder(first, detail);
  expect(rowTop(list, first)).toBe(anchor);
  expect(history().queryByText(newest)).not.toBeInTheDocument();
  await expandTool(user, detail, result);
});

it.each(["no gesture", "scroll down"] as const)(
  "loads earlier messages when compacting the tail at the bottom after %s",
  async (gesture) => {
    reduceMotion();
    const tools = Array.from({ length: 24 }, (_, i) =>
      tool(100 + i, `Check account ${String(i + 1)}`, `Fixture: account ${String(i + 1)}`),
    );
    const fixture = mountPagedHistory(boundedPage(null, null, tools), 200);
    const list = await screen.findByRole("list");
    await waitFor(() => {
      expect(list.scrollTop).toBe(800);
    });
    // Publish the older boundary after the newest page has opened at the bottom.
    await fixture.hydrate({ TailSegment: { Entries: tools, OlderCursor: 100, HasMoreAbove: true } });
    const working = appI18n.t("chatTranscript.working");
    expect(await history().findByText(working)).toBeVisible();
    await fixture.stable();
    expect(list.scrollHeight).toBe(1000);
    expect(list.clientHeight).toBe(200);
    expect(list.scrollTop).toBe(800);
    if (gesture === "scroll down") fireEvent.wheel(list, { deltaY: 100 });
    await fixture.stable();

    await setCompact(userEvent.setup({ delay: null }), true);
    expect(history().getByText(working)).toBeVisible();
    expect(history().queryByText("Check account 24")).not.toBeInTheDocument();
    const earlier = Array.from({ length: 6 }, (_, i) =>
      userRow(10 + i, `Reconcile account ${String(i + 1)}`),
    );
    await fixture.deliverPage({ direction: "older", value: 100 }, boundedPage(null, 100, earlier));
    await fixture.stable();
    expectOnScreen(list, "Reconcile account 6");
    expectOrder("Reconcile account 6", working);
  },
);

async function rereadNewerConversation(
  fixture: ReturnType<typeof makeLongChat>,
  list: HTMLElement,
  neighbor: Segment,
  page: Segment,
) {
  await newerEdge(list);
  expectOnScreen(list, lastMarker(neighbor));
  await fixture.deliver(seek("newer", page), page);
  const first = firstMarker(page);
  expectOrder(lastMarker(neighbor), first);
  scroll(list, rowStart(list, first) + 6 * historyRowHeight, "newer");
  await settleLayout();
  expectOnScreen(list, `${page} message 8`);
  await fixture.stable();
}

it("releases hidden segments, scans them in both directions after eviction, and reopens an interior gap in place", async () => {
  reduceMotion();
  const user = userEvent.setup({ delay: null });
  const fixture = makeLongChat();
  const list = await fixture.openCompact(user);
  await moveToB(fixture, list);
  // B and C fill the window. Start inside B, clear of the range that triggers older reads.
  scroll(list, 10 * historyRowHeight, "older");
  await fixture.stable();
  expectOnScreen(list, "B message 12");
  const option = await identifyOptions(user, [toolsOptionProbe]);
  await fixture.stable();
  await olderEdge(list);
  for (const gap of ["G4", "G3", "G2", "G1"] as const) {
    await fixture.deliver(seek("older", gap), gap);
    expect(history().queryByText(gapMarker(gap))).not.toBeInTheDocument();
  }
  await fixture.deliver(seek("older", "A3"), "A3");
  await fixture.stable();
  for (const page of ["A2", "A1", "A0"] as const) {
    await olderEdge(list);
    await fixture.deliver(seek("older", page), page);
    await fixture.stable();
  }
  await olderEdge(list);
  expectOnScreen(list, firstMarker("A0"));
  await fixture.stable();
  expect(history().queryByText(lastMarker("B"))).not.toBeInTheDocument();

  await rereadNewerConversation(fixture, list, "A1", "A2");
  await rereadNewerConversation(fixture, list, "A2", "A3");
  await newerEdge(list);
  expectOnScreen(list, lastMarker("A3"));
  for (const page of ["G1", "G2", "G3", "G4", "B"] as const) await fixture.deliver(seek("newer", page), page);
  await fixture.stable();

  const anchor = lastMarker("A3");
  const firstB = firstMarker("B");
  scroll(list, rowStart(list, anchor) + 11, "newer");
  await settleLayout();
  expect(rowTop(list, anchor)).toBe(-11);
  expect(rowTop(list, firstB)).toBeGreaterThan(0);
  expect(rowTop(list, firstB)).toBeLessThan(list.clientHeight);
  expectOrder(anchor, firstB);
  expect(history().queryByText(gapMarker("G1"))).not.toBeInTheDocument();
  await fixture.stable();
  await fixture.send({
    kind: "committed_row",
    sequence: 2,
    payload: assistant(1200, "A new answer at the live tail"),
  });
  expect(rowTop(list, anchor)).toBe(-11);
  expect(history().queryByText("A new answer at the live tail")).not.toBeInTheDocument();
  await fixture.stable();

  await choose(user, option(toolsOptionProbe), true);
  const read = await fixture.take(seek("newer", "G1"));
  expect(rowTop(list, anchor)).toBe(-11);
  expectOrder(anchor, firstB);
  await fixture.stable();
  await act(async () => {
    read.resolve(historyPage("G1"));
  });
  expect(await history().findByText(gapMarker("G1"))).toBeVisible();
  expect(rowTop(list, anchor)).toBe(-11);
  expectOrder(anchor, gapMarker("G1"), firstB);
  expect(history().getAllByText(gapMarker("G1"))).toHaveLength(1);
  await expandTool(user, gapMarker("G1"), gapPayload("G1"));
});

it.each(["older", "newer"] as const)(
  "fills a compact-empty tail after Jump to latest following a scroll toward %s messages",
  async (direction) => {
    reduceMotion();
    const user = userEvent.setup({ delay: null });
    const fixture = makeLongChat();
    const list = await fixture.openCompact(user);
    await moveToB(fixture, list);
    await olderEdge(list);
    for (const page of ["G4", "G3", "G2", "G1", "A3"] as const) {
      await fixture.deliver(seek("older", page), page);
    }
    const start = rowStart(list, firstMarker("B")) + 4 * historyRowHeight;
    scroll(list, start, "older");
    await fixture.stable();
    const offset = start + (direction === "older" ? -1 : 1) * historyRowHeight;
    scroll(list, offset, direction);
    await fixture.stable();
    expect(list.scrollTop).toBe(offset);
    expectOnScreen(list, "B message 6");
    expect(history().queryByText(lastMarker("C"))).not.toBeInTheDocument();

    await user.click(await screen.findByRole("button", { name: appI18n.t("chat.tail.jump") }));
    await fixture.deliver(null, "T");
    expect(history().queryByText("B message 6")).not.toBeInTheDocument();
    expect(history().queryByText(tailMarker)).not.toBeInTheDocument();
    await fixture.deliver(seek("older", "C"), "C");
    await fixture.stable();
    expectOnScreen(list, lastMarker("C"));
    expect(history().getAllByText(lastMarker("C"))).toHaveLength(1);
    expect(history().queryByText(tailMarker)).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: appI18n.t("chat.tail.jump") })).not.toBeInTheDocument();
  },
);

it.each(["success", "failure"] as const)(
  "applies the current mode to the exterior page already in flight, with %s recovery",
  async (outcome) => {
    reduceMotion();
    const user = userEvent.setup({ delay: null });
    const fixture = makeLongChat();
    const list = await fixture.openCompact(user);
    await moveToB(fixture, list);
    await olderEdge(list);
    for (const page of ["G4", "G3", "G2", "G1", "A3"] as const)
      await fixture.deliver(seek("older", page), page);
    await fixture.stable();
    await user.click(await screen.findByRole("button", { name: appI18n.t("chat.tail.jump") }));
    await fixture.deliver(null, "T");
    await fixture.deliver(seek("older", "C"), "C");
    await fixture.stable();
    expect(history().queryByText(tailMarker)).not.toBeInTheDocument();
    await moveToB(fixture, list);
    await olderEdge(list);
    const request = seek("older", "G4");
    const read = await fixture.take(request);
    const anchor = firstMarker("B");
    expectOnScreen(list, anchor);
    const before = rowTop(list, anchor);
    const admittedCount = fixture.requests.length;
    await setCompact(user, false);
    expect(rowTop(list, anchor)).toBe(before);
    expect(fixture.requests).toHaveLength(admittedCount);
    if (outcome === "failure") {
      await act(async () => {
        read.reject(new Error("Fixture: report page unavailable"));
      });
      const retry = await olderRetryButton();
      expect(rowTop(list, anchor)).toBe(before);
      await settleLayout();
      expect(fixture.requests).toHaveLength(admittedCount);
      expect(screen.getAllByRole("button", { name: appI18n.t("app.retry") })).toEqual([retry]);
      await user.click(retry);
      await fixture.deliver(request, "G4");
    } else {
      await act(async () => {
        read.resolve(historyPage("G4"));
      });
    }
    expect(await history().findByText(gapMarker("G4"))).toBeVisible();
    expect(rowTop(list, anchor)).toBe(before);
    expectOrder(gapMarker("G4"), anchor);
    await expandTool(user, gapMarker("G4"), gapPayload("G4"));
  },
);

it("retries the same failed cursor while scanning through compact-empty history", async () => {
  const user = userEvent.setup({ delay: null });
  const fixture = makeLongChat();
  const list = await fixture.openCompact(user);
  await moveToB(fixture, list);
  await olderEdge(list);
  for (const gap of ["G4", "G3"] as const) await fixture.deliver(seek("older", gap), gap);
  const boundary = seek("older", "G2");
  const blocked = await fixture.take(boundary);
  const failure = new Error("Fixture: unavailable gap page");
  await act(async () => {
    blocked.reject(failure);
  });
  const retry = await olderRetryButton();
  expect(history().getByText(firstMarker("B"))).toBeVisible();
  expect(history().queryByText(gapMarker("G3"))).not.toBeInTheDocument();
  await olderEdge(list);
  await fixture.stable();
  expect(screen.getAllByRole("button", { name: appI18n.t("app.retry") })).toEqual([retry]);
  await user.click(retry);
  await fixture.deliver(boundary, "G2");
  await fixture.deliver(seek("older", "G1"), "G1");
  await fixture.deliver(seek("older", "A3"), "A3");
  await fixture.stable();
  expect(await history().findByText(lastMarker("A3"))).toBeVisible();
  expect(history().queryByText(gapMarker("G2"))).not.toBeInTheDocument();
});

it("keeps a fourth conversation segment while it intersects the viewport and rereads it after leaving", async () => {
  reduceMotion();
  const user = userEvent.setup({ delay: null });
  const fixture = makeLongChat();
  const list = await fixture.openCompact(user);
  await moveToB(fixture, list);
  await olderEdge(list);
  for (const page of ["G4", "G3", "G2", "G1"] as const) await fixture.deliver(seek("older", page), page);
  const a3 = await fixture.take(seek("older", "A3"));
  // Keep B and C in view as A3 arrives, before the trim rule can release C.
  act(() => {
    fixture.geometry.resize(list, 4 * conversationPageHeight);
  });
  await settleLayout();
  expectOnScreen(list, firstMarker("B"));
  expectOnScreen(list, lastMarker("C"));
  await act(async () => {
    a3.resolve(historyPage("A3"));
  });
  await settleLayout();
  await olderEdge(list);
  expectOnScreen(list, firstMarker("A3"));
  expectOnScreen(list, firstMarker("B"));
  expectOnScreen(list, lastMarker("C"));
  const a2 = await fixture.take(seek("older", "A2"));
  // Fit three full conversations plus one row. The scroll limit places part of
  // A2 in view when the older page is inserted before A3.
  act(() => {
    fixture.geometry.resize(list, 3 * conversationPageHeight + historyRowHeight);
  });
  await settleLayout();
  expectOnScreen(list, firstMarker("A3"));
  expectOnScreen(list, firstMarker("C"));
  await act(async () => {
    a2.resolve(historyPage("A2"));
  });
  await settleLayout();
  const firstOnScreen = lastMarker("A2");
  const lastOnScreen = firstMarker("C");
  expect(await history().findByText(firstOnScreen)).toBeVisible();
  scroll(list, rowStart(list, firstOnScreen) - 5, "older");
  await settleLayout();
  expectOnScreen(list, firstOnScreen);
  expectOnScreen(list, firstMarker("A3"));
  expectOnScreen(list, firstMarker("B"));
  expectOnScreen(list, lastOnScreen);
  expectOrder(firstOnScreen, firstMarker("A3"), firstMarker("B"), lastOnScreen);
  await fixture.stable();
  act(() => {
    fixture.geometry.resize(list, historyViewportHeight);
  });
  await olderEdge(list);
  await fixture.deliver(seek("older", "A1"), "A1");
  // Move well into A1 before returning; A3 and C have left the viewport.
  scroll(list, rowStart(list, lastMarker("A1")) - 12 * historyRowHeight, "older");
  await settleLayout();
  expectOnScreen(list, "A1 message 14");
  await fixture.stable();
  expect(history().queryByText(lastOnScreen)).not.toBeInTheDocument();

  await rereadNewerConversation(fixture, list, "A2", "A3");
  await newerEdge(list);
  expectOnScreen(list, lastMarker("A3"));
  for (const page of ["G1", "G2", "G3", "G4", "B"] as const) await fixture.deliver(seek("newer", page), page);
  await fixture.stable();
  await rereadNewerConversation(fixture, list, "B", "C");
});

it("keeps the active selection through opening, observation and hidden-row integrity Retry", async () => {
  const marker = "Lookup before an observation loss";
  const entries = [userRow(1, text.request), tool(2, marker, "Fixture: earlier payload")];
  const { chat, send } = mountedChat(entries, (services) => {
    vi.spyOn(services.api.chat, "getTranscriptPage").mockRejectedValueOnce(
      new Error("Fixture: opening page unavailable"),
    );
  });
  const observed = async (listener: ReturnType<typeof handler>) =>
    act(async () => {
      listener.onEvent({
        kind: "hydration",
        sequence: 1,
        payload: {
          ...hydration(),
          TailSegment: { Entries: entries, OlderCursor: null, HasMoreAbove: false },
        },
      });
    });
  const user = userEvent.setup({ delay: null });
  await waitFor(() => {
    expect(chat.handlers).toHaveLength(1);
  });
  await act(async () => {
    handler(chat).onError(new Error("Fixture: unavailable during opening"));
  });
  const openingState = await screen.findByTestId("error-state");
  const openingRetry = within(openingState).getByRole("button", { name: appI18n.t("app.retry") });
  await setCompact(user, true);
  await user.click(openingRetry);
  await waitFor(() => {
    expect(chat.handlers).toHaveLength(2);
  });
  await observed(handler(chat));
  expect(await history().findByText(text.request)).toBeVisible();
  const option = await identifyOptions(user, [marker]);
  await choose(user, option(marker), true);

  await act(async () => {
    handler(chat).onError(new Error("Fixture: observation dropped"));
  });
  const observationRetry = await retryButton();
  expect(history().getByText(text.request)).toBeVisible();
  expect(history().getByText(marker)).toBeVisible();
  await user.click(observationRetry);
  await waitFor(() => {
    expect(chat.handlers).toHaveLength(3);
  });
  await observed(handler(chat));
  expect(history().getByText(marker)).toBeVisible();
  expect(screen.queryByRole("button", { name: appI18n.t("app.retry") })).not.toBeInTheDocument();

  await send({
    kind: "committed_row",
    sequence: 2,
    payload: { ...assistant(2, text.hidden), visibility: EntryVisibility.HIDDEN },
  });
  const integrityRetry = await retryButton();
  expect(history().getByText(text.request)).toBeVisible();
  await user.click(integrityRetry);
  await waitFor(() => {
    expect(chat.handlers).toHaveLength(4);
  });
  await observed(handler(chat));
  expect(history().getAllByText(text.request)).toHaveLength(1);
  expect(history().getAllByText(marker)).toHaveLength(1);
  expect(chat.services.api.chat.getTranscriptPage).toHaveBeenCalledTimes(2);
});

it("uses the current choice on a newly compacted tail and follows a new answer", async () => {
  reduceMotion();
  const entries = [userRow(1, text.request), ...Array.from({ length: 5 }, (_, i) => row(i + 2))];
  measureTranscriptRows();
  const { chat, hydrate, send } = mountedChat(entries, undefined, { height: 190 });
  await hydrate();
  expect(await history().findByText(text.request)).toBeVisible();
  await setCompact(userEvent.setup({ delay: null }), true);
  await settleLayout();
  const list = screen.getByRole("list");
  const before = list.scrollHeight - list.clientHeight;
  expect(before).toBeGreaterThan(0);
  expect(list.scrollTop).toBe(before);
  const status = hydration();
  const activity = {
    ...status.RuntimeReadModelUpdate.Activity,
    State: "running",
    ActiveStep: { StepID: "report-compaction", ActiveKind: "compaction" },
  } as const;
  const compaction = {
    StepID: activity.ActiveStep.StepID,
    Mode: "manual",
  } as const;
  const finished = status.SessionStatus.CompactionCount + 1;
  const carryover = notice(10, text.carryover, "info", "manual_compaction_carryover");
  await send(
    {
      kind: "runtime_read_model_update",
      sequence: 2,
      payload: { Version: { ...status.RuntimeReadModelUpdate.Version, Sequence: 3 }, Activity: activity },
    },
    { kind: "compaction_status", sequence: 3, payload: { ...compaction, State: "started", Count: 0 } },
    { kind: "committed_row", sequence: 4, payload: carryover },
    {
      kind: "compaction_status",
      sequence: 5,
      payload: { ...compaction, State: "completed", Count: finished },
    },
  );
  await waitFor(() => {
    expect(chat.handlers).toHaveLength(2);
  });
  const olderCursor = 7357;
  const newFinal = assistant(11, "Compacted report answer");
  await act(async () => {
    handler(chat).onEvent({
      kind: "hydration",
      sequence: 1,
      payload: {
        ...status,
        SessionStatus: { ...status.SessionStatus, CompactionCount: finished },
        RuntimeReadModelUpdate: {
          ...status.RuntimeReadModelUpdate,
          Version: { ...status.RuntimeReadModelUpdate.Version, Sequence: 4 },
        },
        TailSegment: { OlderCursor: olderCursor, HasMoreAbove: true, Entries: [carryover, newFinal] },
      },
    });
  });
  expect(await history().findByText("Compacted report answer")).toBeVisible();
  expect(history().queryByText(text.carryover)).not.toBeInTheDocument();
  expect(history().getAllByText(text.request)).toHaveLength(1);
  await settleLayout();
  expect(screen.getByRole("list")).toBe(list);
  const afterCompaction = list.scrollHeight - list.clientHeight;
  expect(afterCompaction).toBeGreaterThan(before);
  expect(list.scrollTop).toBe(afterCompaction);
  const nextAnswer = "The next report is also ready";
  await send({ kind: "committed_row", sequence: 2, payload: assistant(12, nextAnswer) });
  await settleLayout();
  const afterAnswer = list.scrollHeight - list.clientHeight;
  expect(afterAnswer).toBeGreaterThan(afterCompaction);
  expect(list.scrollTop).toBe(afterAnswer);
  expect(rowTop(list, nextAnswer)).toBeGreaterThanOrEqual(0);
  expect(rowTop(list, nextAnswer)).toBeLessThan(list.clientHeight);
});
