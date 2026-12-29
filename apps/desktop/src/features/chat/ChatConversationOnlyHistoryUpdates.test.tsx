import { beforeEach, expect, it, onTestFinished } from "bun:test";
import { act, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { appI18n } from "@/i18n";
import {
  assistant,
  assistantDelta,
  assistantRows,
  boundedPage,
  closeOptions,
  entry,
  expectOnScreen,
  expectOrder,
  history,
  measureOffsets,
  menuTrigger,
  mountedChat,
  mountPagedHistory,
  newerEdge,
  notice,
  olderEdge,
  reduceMotion,
  rowHeight,
  rowStart,
  rowTop,
  scroll,
  setCompact,
  setHistoryDetail,
  settleLayout,
  tool,
  userRow,
  visibleAssistantRow,
} from "@/test-support/chat-destination";
import { hydration } from "@/test-support/chat-runtime";
import { row } from "@/test-support/transcript-window";
import { installChatStorageFixture } from "./chatStorageFixture";

beforeEach(() => {
  onTestFinished(installChatStorageFixture());
});

it.each(["an answer after it", "answers on both sides", "no later answer"] as const)(
  "restores a message after filtering tall live commentary with %s",
  async (placement) => {
    reduceMotion();
    const request = "Compare the daily totals";
    const commentary = "Matching each entry to the ledger";
    const answer = "All entries match";
    const commentSource = { Phase: "commentary", StreamID: "ledger-comment" } as const;
    const answerSource = { Phase: "final_answer", StreamID: "ledger-answer" } as const;
    const height = 700;
    const measureHeight = (element: HTMLElement) =>
      element.getAttribute("role") === "listitem" ? height : undefined;
    measureOffsets(measureHeight);
    const { hydrate, send } = mountedChat([userRow(1, request)], undefined, {
      height: 180,
      measureObservedHeight: measureHeight,
    });
    const step = hydration().RuntimeReadModelUpdate.Activity.ActiveStep;
    if (step === null) throw new Error("Expected an active ledger comparison.");
    await hydrate();
    let sequence = 1;
    if (placement === "answers on both sides") {
      await send(
        assistantDelta(
          ++sequence,
          step.StepID,
          { ...answerSource, StreamID: "earlier-answer" },
          "First total",
        ),
      );
    }
    await send(assistantDelta(++sequence, step.StepID, commentSource, commentary));
    if (placement !== "no later answer") {
      await send(assistantDelta(sequence + 1, step.StepID, answerSource, answer));
    }
    const list = screen.getByRole("list");
    const comment = await visibleAssistantRow(commentary);
    await settleLayout();
    scroll(list, rowStart(list, comment) + 230, "older");
    await settleLayout();
    expect(rowTop(list, comment)).toBe(-230);
    expect(rowTop(list, comment) + comment.offsetHeight).toBeGreaterThan(list.clientHeight);
    expect(list.scrollTop + list.clientHeight).toBeLessThan(list.scrollHeight);
    const next = placement === "no later answer" ? null : await visibleAssistantRow(answer);
    if (next !== null) expect(rowTop(list, next)).toBeGreaterThanOrEqual(list.clientHeight);

    await setCompact(userEvent.setup({ delay: null }), true);
    await settleLayout();
    expect(assistantRows(commentary)).toEqual([]);
    if (next === null) {
      expectOnScreen(list, request);
    } else {
      expect(await visibleAssistantRow(answer)).toBe(next);
      expectOnScreen(list, next);
    }
  },
);

it.each(["the next message", "a retry", "manual scrolling", "the previous message"] as const)(
  "reads an intervening commentary page after filtering with %s",
  async (scenario) => {
    reduceMotion();
    const user = userEvent.setup({ delay: null });
    const first = "Check the payroll ledger";
    const detail = "Inspect the ledger";
    const nearer = "Verifying the payroll totals";
    const previous = scenario === "the previous message";
    const middle = boundedPage(100, 200, [assistant(30, nearer, "commentary")]);
    const inspect = tool(previous ? 40 : 20, detail, "Fixture: payroll");
    const start = boundedPage(null, 100, previous ? [userRow(10, first)] : [userRow(10, first), inspect]);
    const end = boundedPage(200, null, previous ? [inspect] : [assistant(40, "The payroll matches")]);
    const fixture = mountPagedHistory(end, 180, 640);
    await fixture.hydrate();
    const list = screen.getByRole("list");
    await setCompact(user, true);
    await setHistoryDetail(user, "tools");
    await olderEdge(list);
    await fixture.deliverPage({ direction: "older", value: 200 }, middle);
    await fixture.deliverPage({ direction: "older", value: 100 }, start);
    await fixture.stable();
    scroll(list, rowStart(list, detail) + 115, "older");
    await settleLayout();
    expect(rowTop(list, detail)).toBe(-115);
    expect(history().queryByText(nearer)).not.toBeInTheDocument();
    await setHistoryDetail(user, "comments");
    await settleLayout();
    expect(rowTop(list, detail)).toBe(-115);
    await setHistoryDetail(user, "tools", false);
    await settleLayout();
    expect(history().queryByText(detail)).not.toBeInTheDocument();
    const read = previous
      ? ({ direction: "older", value: 200 } as const)
      : ({ direction: "newer", value: 100 } as const);
    if (scenario === "a retry") {
      const blocked = await fixture.take(read);
      await act(async () => {
        blocked.reject(new Error("Fixture: unavailable payroll page"));
      });
      const retry = await screen.findByRole("button", { name: appI18n.t("app.retry") });
      await fixture.stable();
      await user.click(retry);
    }
    if (scenario === "manual scrolling") {
      scroll(list, 50, "older");
      await settleLayout();
      expect(rowTop(list, first)).toBe(-50);
    }
    await fixture.deliverPage(read, middle);
    await fixture.stable();
    if (scenario === "manual scrolling") expect(rowTop(list, first)).toBe(-50);
    else expectOnScreen(list, nearer);
  },
);

it.each(["streaming", "committed", "still pending"] as const)(
  "positions the reader after hiding the commands filling the viewport when the final answer is %s",
  async (state) => {
    reduceMotion();
    const request = "Check all shards before publishing";
    const answer = "All shards passed validation";
    const source = { Phase: "final_answer", StreamID: "shard-validation-answer" } as const;
    const commands = Array.from({ length: 12 }, (_, index) =>
      tool(index + 2, `Read shard ${String(index + 1)}`, "Fixture: shard checked"),
    );
    const entries = [userRow(1, request), ...commands];
    const requestHeight = 700;
    const measureHeight = (element: HTMLElement) => {
      if (element.getAttribute("role") !== "listitem") return undefined;
      return within(element).queryByText(request) === null ? rowHeight : requestHeight;
    };
    measureOffsets(measureHeight);
    const { hydrate, send } = mountedChat(
      state === "committed" ? [...entries, assistant(14, answer)] : entries,
      undefined,
      { height: 200, measureObservedHeight: measureHeight },
    );
    const step = hydration().RuntimeReadModelUpdate.Activity.ActiveStep;
    if (step === null) throw new Error("Expected an active shard validation turn.");
    await hydrate();
    if (state === "streaming") await send(assistantDelta(2, step.StepID, source, answer));
    const list = screen.getByRole("list");
    if (state !== "still pending") await visibleAssistantRow(answer);
    await settleLayout();
    expect(list.scrollTop).toBe(list.scrollHeight - list.clientHeight);

    scroll(list, requestHeight + 2 * rowHeight, "older");
    await settleLayout();
    const visibleCommand = "Read shard 4";
    expectOnScreen(list, visibleCommand);
    expect(rowTop(list, request) + requestHeight).toBeLessThanOrEqual(0);
    if (state === "still pending") {
      expect(assistantRows(answer)).toHaveLength(0);
    } else {
      const next = await visibleAssistantRow(answer);
      expect(rowTop(list, next)).toBeGreaterThanOrEqual(list.clientHeight);
    }

    await setCompact(userEvent.setup({ delay: null }), true);
    await settleLayout();
    expect(history().queryByText(visibleCommand)).not.toBeInTheDocument();
    if (state === "still pending") {
      expectOnScreen(list, request);
      expect(list.scrollHeight - list.clientHeight - list.scrollTop).toBeGreaterThan(80);
      const readPosition = () => {
        const requestRow = entry(request);
        return { top: requestRow === undefined ? null : rowTop(list, requestRow), scroll: list.scrollTop };
      };
      const before = readPosition();

      await send(assistantDelta(2, step.StepID, source, answer));
      await settleLayout();
      const firstFragment = readPosition();

      await send({
        kind: "assistant_source_complete",
        sequence: 3,
        payload: { ...source, StepID: step.StepID, Text: answer, SourceState: "complete" },
      });
      await settleLayout();
      const completion = readPosition();

      await send({
        kind: "committed_row",
        sequence: 4,
        payload: assistant(14, answer, source.Phase, source.StreamID),
      });
      await settleLayout();
      const saved = readPosition();

      await newerEdge(list);
      const final = await visibleAssistantRow(answer);
      expectOnScreen(list, final);
      expect(within(final).getByRole("button", { name: appI18n.t("chatTranscript.copy") })).toBeVisible();
      expect({ firstFragment, completion, saved }).toEqual({
        firstFragment: before,
        completion: before,
        saved: before,
      });
      return;
    }
    const projectedAnswer = await visibleAssistantRow(answer);
    expectOnScreen(list, projectedAnswer);
    if (state === "streaming") {
      await send(assistantDelta(3, step.StepID, source, "."));
      await settleLayout();
      expect(assistantRows(answer)).toHaveLength(0);
      expectOnScreen(list, await visibleAssistantRow(`${answer}.`));
    }
  },
);

it.each(["already committed", "streaming", "waiting for the first fragment"] as const)(
  "keeps following the active turn while filling the viewport with older pages: %s",
  async (state) => {
    reduceMotion();
    const carryover = "Previous count repeated for compaction";
    const answer = "The inventory count is complete";
    const working = appI18n.t("chatTranscript.working");
    const source = { Phase: "final_answer", StreamID: "live-inventory-answer" } as const;
    const committed = assistant(41, answer, source.Phase, source.StreamID);
    const repeated = notice(40, carryover, "info", "manual_compaction_carryover");
    const fixture = mountPagedHistory(
      boundedPage(300, null, state === "already committed" ? [repeated, committed] : [repeated]),
      250,
    );
    await fixture.hydrate();
    await setCompact(userEvent.setup({ delay: null }), true);
    const list = screen.getByRole("list");
    function countWorkingRows() {
      const count = history().queryAllByText(working).length;
      if (count === 1) expectOnScreen(list, working);
      return count;
    }

    const activeStep = hydration().RuntimeReadModelUpdate.Activity.ActiveStep;
    if (activeStep === null) throw new Error("Expected a running inventory turn.");
    if (state === "streaming") await fixture.send(assistantDelta(2, activeStep.StepID, source, answer));
    const copy = { name: appI18n.t("chatTranscript.copy") };
    if (state === "waiting for the first fragment") {
      expect(assistantRows(answer)).toHaveLength(0);
    } else {
      const visible = await visibleAssistantRow(answer);
      if (state === "streaming") expect(within(visible).queryByRole("button", copy)).toBeNull();
      expectOnScreen(list, visible);
    }
    expectOnScreen(list, working);
    expect(history().queryByText(carryover)).not.toBeInTheDocument();

    await fixture.deliverPage({ direction: "older", value: 300 }, boundedPage(200, 300, [row(30)]));
    await fixture.deliverPage({ direction: "older", value: 200 }, boundedPage(100, 200, [row(20)]));
    await fixture.deliverPage({ direction: "older", value: 100 }, boundedPage(null, 100, [row(10)]));
    await fixture.stable();
    expectOnScreen(list, "Message 10");
    const progressAfterPaging = countWorkingRows();
    if (state === "waiting for the first fragment") {
      await fixture.send(assistantDelta(2, activeStep.StepID, source, answer));
      await settleLayout();
    }
    const answersBeforeCommit = assistantRows(answer);
    const progressBeforeCommit = countWorkingRows();
    for (const item of answersBeforeCommit) {
      expect(item).toBeVisible();
      expectOnScreen(list, item);
      if (state !== "already committed") expect(within(item).queryByRole("button", copy)).toBeNull();
    }
    if (state !== "already committed") {
      await fixture.send(
        {
          kind: "assistant_source_complete",
          sequence: 3,
          payload: { ...source, StepID: activeStep.StepID, Text: answer, SourceState: "complete" },
        },
        { kind: "committed_row", sequence: 4, payload: committed },
      );
      await settleLayout();
    }

    expect({
      progressAfterPaging,
      beforeCommit: { answer: answersBeforeCommit.length, progress: progressBeforeCommit },
      afterCommit: assistantRows(answer).length,
    }).toEqual({ progressAfterPaging: 1, beforeCommit: { answer: 1, progress: 1 }, afterCommit: 1 });
    expect(within(await visibleAssistantRow(answer)).getByRole("button", copy)).toBeVisible();
    expectOrder("Message 10", "Message 20", "Message 30", answer, working);
    for (const marker of ["Message 10", "Message 20", "Message 30", answer, working]) {
      expectOnScreen(list, marker);
    }
  },
);

it.each(["enabled", "disabled"] as const)(
  "keeps Errors %s while finding the next message after hiding a tool-only view",
  async (errors) => {
    reduceMotion();
    const user = userEvent.setup({ delay: null });
    const first = "Start the ledger import";
    const firstTool = "Read the first ledger";
    const lastTool = "Read the second ledger";
    const failure = "The import encountered an invalid ledger";
    const next = "Use the corrected ledger";
    const last = "Check the imported balances";
    const tail = boundedPage(500, null, [userRow(60, last)]);
    const nextPage = boundedPage(400, 500, [userRow(50, next)]);
    const errorPage = boundedPage(300, 400, [notice(40, failure, "error")]);
    const secondToolPage = boundedPage(200, 300, [tool(30, lastTool, "Fixture: second ledger")]);
    const firstToolPage = boundedPage(100, 200, [
      tool(17, "Inspect the import directory", "Fixture: ledger directory"),
      tool(18, "List ledger files", "Fixture: ledger names"),
      tool(19, "Read the manifest", "Fixture: import manifest"),
      tool(20, firstTool, "Fixture: first ledger"),
    ]);
    const oldest = boundedPage(null, 100, [userRow(10, first)]);
    const pages = [tail, nextPage, errorPage, secondToolPage, firstToolPage, oldest];
    const fixture = mountPagedHistory(tail, 75);
    await fixture.hydrate();
    await setCompact(user, true);
    await setHistoryDetail(user, "tools");
    if (errors === "enabled") await setHistoryDetail(user, "errors");
    const list = screen.getByRole("list");

    await olderEdge(list);
    await fixture.deliverPage({ direction: "older", value: 500 }, nextPage);
    await olderEdge(list);
    await fixture.deliverPage({ direction: "older", value: 400 }, errorPage);
    await olderEdge(list);
    await fixture.deliverPage({ direction: "older", value: 300 }, secondToolPage);
    await olderEdge(list);
    await fixture.deliverPage({ direction: "older", value: 200 }, firstToolPage);
    scroll(list, rowStart(list, firstTool), "newer");
    await fixture.stable();
    expectOnScreen(list, firstTool);
    expectOnScreen(list, lastTool);

    await setHistoryDetail(user, "tools", false);
    await fixture.deliverPage({ direction: "newer", value: 300 }, errorPage);
    const nextRead = await fixture.take({ direction: "newer", value: 400 });
    let browseRead = fixture.requests.length;
    await act(async () => {
      nextRead.resolve(nextPage);
    });
    await settleLayout();
    expectOnScreen(list, next);
    expect(history().queryByText(firstTool)).not.toBeInTheDocument();
    expect(history().queryByText(lastTool)).not.toBeInTheDocument();

    const markers = errors === "enabled" ? [first, failure, next, last] : [first, next, last];
    // Either edge can revisit a page. Continue on the next request or the reading milestone.
    async function readUntilVisible(expected: readonly string[]) {
      const deadline = performance.now() + 3000;
      while (performance.now() < deadline) {
        const read = await waitFor(() => {
          const requested = fixture.requests[browseRead];
          if (requested !== undefined) return requested;
          for (const marker of expected) {
            expect(history().getByText(marker)).toBeVisible();
            expectOnScreen(list, marker);
          }
          return undefined;
        });
        if (read === undefined) return;
        if (read === null) throw new Error("Unexpected ledger history read without an adjacent cursor.");
        const cursor = read.direction === "older" ? "newerCursor" : "olderCursor";
        const page = pages.find((candidate) => candidate[cursor] === read.value);
        if (page === undefined) {
          throw new Error(`Unexpected ledger history read: ${read.direction}(${String(read.value)}).`);
        }
        await fixture.deliverPage(read, page);
        browseRead++;
      }
      throw new Error(
        `Ledger history did not reach ${expected.join(", ")}: ${JSON.stringify(fixture.requests)}.`,
      );
    }
    // Increase the viewport height so the adjacent messages can be read together.
    act(() => {
      fixture.geometry.resize(list, 250);
    });
    await newerEdge(list);
    await readUntilVisible([last]);
    await olderEdge(list);
    await readUntilVisible(markers);
    expect(history().queryAllByText(failure)).toHaveLength(errors === "enabled" ? 1 : 0);
    expectOrder(...markers);
    await user.click(menuTrigger());
    expect(
      await screen.findByRole("menuitemcheckbox", {
        name: appI18n.t("chat.history.errors"),
        checked: errors === "enabled",
      }),
    ).toBeVisible();
    await closeOptions(user);
  },
);

it.each(["first visit", "return visit"] as const)(
  "loads older messages exactly once while their page is pending on a %s to the edge",
  async (visit) => {
    reduceMotion();
    const user = userEvent.setup({ delay: null });
    const entries = (start: number) => Array.from({ length: 18 }, (_, index) => row(start + index + 1));
    const tail = boundedPage(300, null, entries(400));
    const preceding = boundedPage(200, 300, entries(300));
    const older = boundedPage(100, 200, entries(200));
    const fixture = mountPagedHistory(tail, 250);
    await fixture.hydrate();
    await setCompact(user, true);
    const list = screen.getByRole("list");
    await olderEdge(list);
    await fixture.deliverPage({ direction: "older", value: 300 }, preceding);
    await fixture.stable();
    const read = { direction: "older", value: 200 } as const;
    if (visit === "return visit") {
      await olderEdge(list);
      await fixture.deliverPage(read, older);
      await fixture.stable();
      await newerEdge(list);
      await fixture.deliverPage({ direction: "newer", value: 300 }, tail);
      await newerEdge(list);
      await fixture.stable();
      expectOnScreen(list, "Message 418");
    }
    const requestCount = fixture.requests.length;
    await olderEdge(list);
    expectOnScreen(list, "Message 301");
    expect(history().queryByText("Message 218")).not.toBeInTheDocument();
    const pending = await fixture.take(read);

    scroll(list, rowStart(list, "Message 306"), "newer");
    await settleLayout();
    expectOnScreen(list, "Message 306");
    await olderEdge(list);
    expect(fixture.requests.slice(requestCount)).toEqual([read]);
    await act(async () => {
      pending.resolve(older);
    });
    await settleLayout();
    scroll(list, rowStart(list, "Message 218"), "older");
    await fixture.stable();
    expectOnScreen(list, "Message 218");
    expect(history().getAllByText("Message 218")).toHaveLength(1);
    expectOrder("Message 218", "Message 301");
  },
);

it.each(["stay selected", "are deselected"] as const)(
  "shows the selected error page when tools %s during an interior read",
  async (selection) => {
    reduceMotion();
    const user = userEvent.setup({ delay: null });
    const first = "Audit the purchase orders";
    const command = "Read the purchase orders";
    const failure = "The purchase ledger is unavailable";
    const last = "The audit summary is ready";
    const toolPage = boundedPage(100, 200, [tool(20, command, "Fixture: purchase orders")]);
    const errorPage = boundedPage(200, 300, [notice(30, failure, "error")]);
    const firstPage = boundedPage(null, 100, [userRow(10, first)]);
    const fixture = mountPagedHistory(boundedPage(300, null, [assistant(40, last)]), 300);
    await fixture.hydrate();
    await setCompact(user, true);
    await setHistoryDetail(user, "tools");
    const list = screen.getByRole("list");
    await olderEdge(list);
    await fixture.deliverPage({ direction: "older", value: 300 }, errorPage);
    await fixture.deliverPage({ direction: "older", value: 200 }, toolPage);
    await fixture.deliverPage({ direction: "older", value: 100 }, firstPage);
    await fixture.stable();
    expectOrder(first, command, last);
    expect(history().queryByText(failure)).not.toBeInTheDocument();
    const anchor = rowTop(list, first);
    expectOnScreen(list, first);

    await setHistoryDetail(user, "errors");
    const pending = await fixture.take({ direction: "newer", value: 200 });
    const nextRequest = fixture.requests.length;
    if (selection === "are deselected") {
      await setHistoryDetail(user, "tools", false);
      expect(history().queryByText(command)).not.toBeInTheDocument();
    }
    expect(rowTop(list, first)).toBe(anchor);
    await act(async () => {
      pending.resolve(errorPage);
    });

    // The returned page may still apply, or the viewport may reread the gap from either side.
    const newerPages = new Map([
      [100, toolPage],
      [200, errorPage],
    ]);
    const olderPages = new Map([
      [200, toolPage],
      [300, errorPage],
    ]);
    for (let index = nextRequest; index < nextRequest + 2; index++) {
      const read = await waitFor(() => {
        if (history().queryByText(failure) !== null) return undefined;
        const next = fixture.requests[index];
        expect(next, "Expected the selected error or a new adjacent page read.").toBeDefined();
        return next;
      });
      if (read === undefined) break;
      if (read === null) throw new Error("Expected a read within the purchase audit gap.");
      const page = (read.direction === "newer" ? newerPages : olderPages).get(read.value);
      if (page === undefined) throw new Error("Expected a page within the purchase audit gap.");
      await fixture.deliverPage(read, page);
    }

    expect(await history().findByText(failure)).toBeVisible();
    const visible = selection === "stay selected" ? [first, command, failure, last] : [first, failure, last];
    expectOrder(...visible);
    for (const marker of visible) {
      expect(history().getAllByText(marker)).toHaveLength(1);
      expectOnScreen(list, marker);
    }
    expect(rowTop(list, first)).toBe(anchor);
    if (selection === "are deselected") expect(history().queryByText(command)).not.toBeInTheDocument();
  },
);

it.each(["while the gap is pending", "after the gap is filled"] as const)(
  "loads older messages after visiting the edge %s",
  async (visit) => {
    reduceMotion();
    const user = userEvent.setup({ delay: null });
    const entries = (start: number) => Array.from({ length: 15 }, (_, index) => row(start + index));
    const newer = boundedPage(300, null, entries(40));
    const failure = "The expense ledger is unavailable";
    const gap = boundedPage(200, 300, [notice(30, failure, "error")]);
    const preceding = boundedPage(100, 200, entries(10));
    const older = boundedPage(null, 100, [row(9)]);
    const fixture = mountPagedHistory(newer, 250);
    await fixture.hydrate();
    await setCompact(user, true);
    const list = screen.getByRole("list");
    async function leaveOlderEdge() {
      scroll(list, 6 * rowHeight, "newer");
      await settleLayout();
      expectOnScreen(list, "Message 16");
    }

    await olderEdge(list);
    await fixture.deliverPage({ direction: "older", value: 300 }, gap);
    await fixture.deliverPage({ direction: "older", value: 200 }, preceding);
    await fixture.stable();

    scroll(list, rowStart(list, "Message 24"), "newer");
    await fixture.stable();
    expectOnScreen(list, "Message 24");
    expectOnScreen(list, "Message 40");
    expect(history().queryByText(failure)).not.toBeInTheDocument();
    await setHistoryDetail(user, "errors");
    const gapRead = { direction: "newer", value: 200 } as const;
    const pending = await fixture.take(gapRead);
    const nextRequest = fixture.requests.length;
    if (visit === "while the gap is pending") {
      await olderEdge(list);
      expectOnScreen(list, "Message 10");
      expect(fixture.requests.slice(nextRequest)).toEqual([]);
    }
    await act(async () => {
      pending.resolve(gap);
    });
    await settleLayout();
    if (visit === "while the gap is pending") {
      await leaveOlderEdge();
    } else {
      expectOrder("Message 24", failure, "Message 40");
      expectOnScreen(list, failure);
    }

    const edgeRead = { direction: "older", value: 100 } as const;
    await olderEdge(list);
    expectOnScreen(list, "Message 10");
    const olderPage = await fixture.take(edgeRead);
    await leaveOlderEdge();
    await olderEdge(list);
    expect(fixture.requests.slice(nextRequest)).toEqual([edgeRead]);
    await act(async () => {
      olderPage.resolve(older);
    });
    await olderEdge(list);
    await fixture.stable();
    expectOnScreen(list, "Message 9");
    expectOrder("Message 9", "Message 10");
  },
);

it.each(["the tail", "earlier messages"] as const)(
  "follows new answers as a compact tail grows past the viewport after reading %s",
  async (reading) => {
    reduceMotion();
    const first = "Start the stockroom count";
    const last = "The stockroom count is ready";
    const tools = Array.from({ length: 28 }, (_, i) =>
      tool(i + 2, `Inspect stockroom bin ${String(i + 1)}`, `Fixture: bin ${String(i + 1)}`),
    );
    const { hydrate, send } = mountPagedHistory(
      boundedPage(null, null, [userRow(1, first), ...tools, assistant(30, last)]),
      200,
    );
    await hydrate();
    const list = screen.getByRole("list");
    const working = appI18n.t("chatTranscript.working");
    expect(await history().findByText(working)).toBeVisible();
    await waitFor(() => {
      expect(list.scrollTop).toBe(31 * rowHeight - list.clientHeight);
    });
    if (reading === "earlier messages") {
      await olderEdge(list);
      expectOnScreen(list, first);
      expect(history().queryByText(last)).not.toBeInTheDocument();
    } else {
      expectOnScreen(list, last);
    }

    await setCompact(userEvent.setup({ delay: null }), true);
    await settleLayout();
    expectOrder(first, last, working);
    expectOnScreen(list, first);
    expectOnScreen(list, last);
    expect(list.clientHeight).toBe(200);
    expect(list.scrollHeight).toBe(3 * rowHeight);
    expect(list.scrollTop).toBe(0);

    for (let count = 1; count <= 6; count++) {
      const answer = `Stockroom follow-up ${String(count)}`;
      await send({ kind: "committed_row", sequence: count + 1, payload: assistant(30 + count, answer) });
      await settleLayout();
      expect(history().getAllByText(answer)).toHaveLength(1);
      expect(list.scrollHeight).toBe((3 + count) * rowHeight);
      expect(list.scrollTop).toBe(Math.max(0, list.scrollHeight - list.clientHeight));
      expectOnScreen(list, answer);
    }
  },
);
