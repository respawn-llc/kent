import { beforeEach, expect, it, onTestFinished } from "bun:test";
import { act, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { appI18n } from "@/i18n";
import {
  assistant,
  boundedPage,
  expectOnScreen,
  expectOrder,
  history,
  mountPagedHistory,
  notice,
  olderEdge,
  reduceMotion,
  rowHeight,
  rowTop,
  setCompact,
  setHistoryDetail,
  settleLayout,
  tool,
  userRow,
} from "@/test-support/chat-destination";
import { installChatStorageFixture } from "./chatStorageFixture";

beforeEach(() => {
  onTestFinished(installChatStorageFixture());
});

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
