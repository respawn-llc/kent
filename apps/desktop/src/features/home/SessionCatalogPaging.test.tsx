import { beforeAll, describe, expect, it } from "bun:test";
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import type { InfiniteData } from "@tanstack/react-query";
import type { SessionCatalogPage, SessionGroup } from "@/api";
import { appI18n, initializeI18n } from "@/i18n";
import { installVirtualizedScrollGeometry } from "@/test-support/resize-observer";
import {
  active,
  attention,
  catalogFixture,
  inactive,
  main,
  session,
  sessions,
  subagent,
  type Group,
  createCatalogView,
  installCatalogNavigationMock,
  findGroupHeader,
  groupHeader,
  selectCategory,
  sessionTargets,
} from "@/test-support/session-catalog";

await installCatalogNavigationMock();
const { HomeRoute } = await import("@/features/home");
const renderCatalog = createCatalogView(HomeRoute);
beforeAll(async () => initializeI18n());

type CatalogFixture = ReturnType<typeof catalogFixture>;
type CatalogWindow = Readonly<{ list: HTMLElement; wireGroup: Group; group: SessionGroup }>;

describe("Session catalog grouped infinite scroll", () => {
  it.each([main, subagent] as const)(
    "only retries the requested group once while continuation is pending in category %s",
    async (category) => {
      const fixture = catalogFixture();
      let view: ReturnType<typeof renderCatalog> | undefined;
      const geometry = installVirtualizedScrollGeometry(600);
      try {
        const running = session("Running", 1, category);
        const history = sessions("History", 100, 51, category);
        fixture.setGroup(active, [running], "project-1", category);
        fixture.setGroup(inactive, history, "project-1", category);
        view = renderCatalog(fixture, category);
        await fixture.expectFirstPass(0, category);
        await fixture.open();
        await fixture.expectFirstPass(3, category);
        await settled(fixture);
        fireEvent.click(await findGroupHeader(inactive));
        const runningList = await listForRow("Running");
        const historyList = await listForRow("History 1");
        const start = fixture.requests.length;

        // The other category is disabled and Active has no continuation.
        scrollToEdge(runningList, "end");
        fixture.failNextPage(inactive, 50);
        scrollToEdge(historyList, "end");
        const retry = await within(historyList).findByRole("button", { name: appI18n.t("app.retry") });
        expect(offsets(fixture, "inactive")).toEqual([0]);
        expect(
          fixture.requests.slice(start).map(({ request }) => ({
            category: request.category,
            group: request.group,
            offset: request.offset,
          })),
        ).toEqual([{ category, group: inactive, offset: 50 }]);

        fixture.holdPages(true);
        fireEvent.click(retry);
        fireEvent.click(retry);
        await fixture.expectCalls(start + 2);
        const pending = fixture.requests[start + 1];
        if (pending === undefined) throw new Error("Expected a pending continuation retry.");
        expect(pending.request).toMatchObject({ category, group: inactive, offset: 50 });
        await act(async () => {
          scrollToEdge(historyList, "end");
          scrollToEdge(historyList, "end");
          scrollToEdge(runningList, "end");
          await new Promise((resolve) => requestAnimationFrame(resolve));
        });
        expect(fixture.requests).toHaveLength(start + 2);
        expect(offsets(fixture, "inactive")).toEqual([0]);
        fixture.holdPages(false);
        await act(async () => {
          pending.release();
        });
        await settled(fixture);
        expect(offsets(fixture, "inactive")).toEqual([0, 50]);
        await act(async () => {
          scrollToEdge(historyList, "end");
          scrollToEdge(runningList, "end");
          await new Promise((resolve) => requestAnimationFrame(resolve));
        });
        expect(fixture.requests).toHaveLength(start + 2);
      } finally {
        try {
          view?.unmount();
          fixture.queryClient.clear();
        } finally {
          geometry.restore();
        }
      }
    },
  );

  it("refreshes, pages and retries Inactive while an Active continuation is pending", async () => {
    const fixture = catalogFixture();
    fixture.setGroup(active, sessions("Running", 100, 51));
    const last = session("Last saved", 1);
    fixture.setGroup(inactive, [...sessions("History", 200, 50), last]);
    const geometry = installVirtualizedScrollGeometry(600);
    let view: ReturnType<typeof renderCatalog> | undefined;
    try {
      view = renderCatalog(fixture);
      await fixture.expectFirstPass();
      await fixture.open();
      await fixture.expectFirstPass(3);
      await settled(fixture);
      fireEvent.click(await findGroupHeader(inactive));
      const running = await listForRow("Running 1");
      const history = await listForRow("History 1");
      const start = fixture.requests.length;
      fixture.holdPages(true);
      scrollToEdge(running, "end");
      await fixture.expectCalls(start + 1);
      const pending = fixture.requests[start];
      if (pending === undefined) throw new Error("Expected the Active continuation.");
      expect(pending.request).toMatchObject({ group: active, offset: 50 });
      fixture.holdPages(false);

      await fixture.emit(last);
      await waitFor(() => {
        expect(fixture.queryClient.isFetching()).toBe(1);
        expect(
          fixture.requests
            .slice(start + 1)
            .map(({ request }) => request.group)
            .sort(),
        ).toEqual([attention, inactive].sort());
      });
      fixture.failNextPage(inactive, 50);
      scrollToEdge(history, "end");
      fireEvent.click(await within(history).findByRole("button", { name: appI18n.t("app.retry") }));
      expect(await within(history).findByRole("button", { name: "Last saved" })).toBeVisible();
      expect(offsets(fixture, "inactive")).toEqual([0, 50]);
      expect(offsets(fixture, "active")).toEqual([0]);

      await act(async () => {
        pending.release();
      });
      await settled(fixture);
      const groupOffsets = (group: Group) =>
        fixture.requests
          .slice(start)
          .filter(({ request }) => request.group === group)
          .map(({ request }) => request.offset);
      expect(groupOffsets(active)).toEqual([50, 0, 50]);
      expect(groupOffsets(inactive)).toEqual([0, 50, 50]);
    } finally {
      try {
        fixture.holdPages(false);
        view?.unmount();
        fixture.queryClient.clear();
        await fixture.release(0);
      } finally {
        geometry.restore();
      }
    }
  });

  it("refreshes the retained Session pages when returning from Subagents", async () => {
    const fixture = catalogFixture();
    fixture.queryClient.setDefaultOptions({ queries: { retry: false, staleTime: 4_000 } });
    fixture.setGroup(inactive, sessions("History", 100, 51));
    const geometry = installVirtualizedScrollGeometry(600);
    let view: ReturnType<typeof renderCatalog> | undefined;
    try {
      view = renderCatalog(fixture);
      await fixture.expectFirstPass();
      const list = await listForRow("History 1");
      await scrollToPage(fixture, { list, wireGroup: inactive, group: "inactive" }, 50, "end");
      const before = fixture.requests.length;
      selectCategory(subagent);
      await fixture.expectFirstPass(before, subagent);
      await settled(fixture);

      const revisit = fixture.requests.length;
      selectCategory(main);
      await listForRow("History 1");
      await settled(fixture);
      const requests = fixture.requests.slice(revisit).map(({ request }) => request);
      expect(requests.every((request) => request.category === main)).toBe(true);
      expect(
        requests.filter((request) => request.group === inactive).map((request) => request.offset),
      ).toEqual([0, 50]);
    } finally {
      try {
        view?.unmount();
        fixture.queryClient.clear();
      } finally {
        geometry.restore();
      }
    }
  });

  it("shows older attention and active Sessions independently of 200 newer inactive Sessions", async () => {
    const fixture = catalogFixture();
    const waiting = session("Waiting for a decision", 1);
    const running = session("Running old Session", 2);
    fixture.setGroup(attention, [waiting]);
    fixture.setGroup(active, [running]);
    fixture.setGroup(inactive, sessions("Archived Session", 100, 200));
    const view = renderCatalog(fixture);
    try {
      await fixture.expectFirstPass();
      await screen.findByRole("button", { name: "Waiting for a decision" });
      await screen.findByRole("button", { name: "Running old Session" });
      expect(groupHeader(inactive)).toHaveAttribute("aria-expanded", "false");
      expect(screen.queryByRole("button", { name: "Archived Session 1" })).toBeNull();
      await fixture.open();
      await fixture.expectFirstPass(3);
      await settled(fixture);
      expect(fixture.retainedPages()).toBe(3);
      expect(screen.getByRole("button", { name: "Waiting for a decision" })).toBeInTheDocument();
      expect(screen.getByRole("button", { name: "Running old Session" })).toBeInTheDocument();
      expect(fixture.requests).toHaveLength(6);
    } finally {
      view.unmount();
      fixture.queryClient.clear();
    }
  });

  it.each(["expanded", "collapsed", "reset fails"] as const)(
    "bounds all three windows, reads in both directions, and restores a shortened inactive group (%s)",
    async (state) => {
      const fixture = catalogFixture();
      let view: ReturnType<typeof renderCatalog> | undefined;
      const geometry = installVirtualizedScrollGeometry(600);
      try {
        const waiting = sessions("Waiting", 1, 200);
        const running = sessions("Running", 1000, 200);
        const history = sessions("History", 2000, 250);
        fixture.setGroup(attention, waiting);
        fixture.setGroup(active, running);
        fixture.setGroup(inactive, history);
        view = renderCatalog(fixture);
        await fixture.expectFirstPass();
        await findGroupHeader(inactive);
        await fixture.open();
        await fixture.expectFirstPass(3);
        await settled(fixture);
        expect(fixture.retainedPages()).toBe(3);

        // The following header can be reached while the earlier lists are long.
        fireEvent.click(groupHeader(inactive));
        const waitingWindow: CatalogWindow = {
          list: await listForRow("Waiting 1"),
          wireGroup: attention,
          group: "needs_attention",
        };
        const runningWindow: CatalogWindow = {
          list: await listForRow("Running 1"),
          wireGroup: active,
          group: "active",
        };
        const historyWindow: CatalogWindow = {
          list: await listForRow("History 1"),
          wireGroup: inactive,
          group: "inactive",
        };
        await pageThrough(fixture, waitingWindow, 150);
        await pageThrough(fixture, runningWindow, 150);
        if (state === "reset fails") {
          fixture.failNextPage(inactive, 50);
          scrollToEdge(historyWindow.list, "end");
          const retry = await within(historyWindow.list).findByRole("button", {
            name: appI18n.t("app.retry"),
          });
          expect(offsets(fixture, "inactive")).toEqual([0]);
          fireEvent.click(retry);
          await waitFor(() => {
            expect(offsets(fixture, "inactive")).toContain(50);
          });
          await settled(fixture);
          await pageThrough(fixture, historyWindow, 200, 100);
        } else {
          await pageThrough(fixture, historyWindow, 200);
        }
        await waitFor(() => {
          expect(offsets(fixture, "needs_attention")).toEqual([50, 100, 150]);
          expect(offsets(fixture, "active")).toEqual([50, 100, 150]);
          expect(offsets(fixture, "inactive")).toEqual([50, 100, 150, 200]);
        });
        expect(fixture.retainedPages()).toBe(10);

        // The leading page has been evicted; scrolling back reads offset zero.
        await scrollToPage(fixture, waitingWindow, 0, "start");
        await scrollToPage(fixture, runningWindow, 0, "start");
        await scrollToPage(fixture, historyWindow, 0, "start");
        await scrollToPage(fixture, historyWindow, 200, "end");
        await waitFor(() => {
          expect(offsets(fixture, "inactive")).toEqual([50, 100, 150, 200]);
        });

        if (state === "collapsed") fireEvent.click(groupHeader(inactive));
        const changeStart = fixture.requests.length;
        fixture.setGroup(inactive, history.slice(0, 40));
        if (state === "reset fails") fixture.failNextPage(inactive, 0);
        const member = history[0];
        if (member === undefined) throw new Error("Expected a Session in the shortened history.");
        await fixture.emit(member);

        await waitFor(() => {
          const changed = fixture.requests.slice(changeStart);
          const emptyWindow = changed.find(
            ({ request }) => request.group === inactive && request.offset === 50,
          );
          expect(emptyWindow?.response.outcome).toMatchObject({
            case: "success",
            value: { sessions: [], groupInfo: { group: inactive, hasSessions: true } },
          });
        });
        if (state === "collapsed") {
          await waitFor(() => {
            expect(offsets(fixture, "inactive")).toEqual([50]);
          });
          await settled(fixture);
          expect(groupHeader(inactive)).toHaveAttribute("aria-expanded", "false");
          const requestedFirstPage = (start: number) =>
            fixture.requests
              .slice(start)
              .some(({ request }) => request.group === inactive && request.offset === 0);
          expect(requestedFirstPage(changeStart)).toBe(false);
          const expandStart = fixture.requests.length;
          fireEvent.click(groupHeader(inactive));
          await waitFor(() => {
            expect(requestedFirstPage(expandStart)).toBe(true);
          });
        }
        if (state === "reset fails") {
          fireEvent.click(await screen.findByRole("button", { name: appI18n.t("app.retry") }));
        }
        await waitFor(() => {
          expect(offsets(fixture, "inactive")).toEqual([0]);
          expect(groupHeader(inactive)).toHaveAttribute("aria-expanded", "true");
        });
        const recovered = await screen.findByRole("button", { name: "History 1" });
        fireEvent.click(recovered);
        expect(sessionTargets).toContainEqual({
          projectID: "project-1",
          sessionID: member.sessionId,
          catalogOrigin: { category: "main" },
        });
        expect(fixture.peakPages).toBeLessThanOrEqual(10);
        expect(fixture.requests.every(({ request }) => request.limit === 50)).toBe(true);
      } finally {
        try {
          view?.unmount();
          fixture.queryClient.clear();
        } finally {
          geometry.restore();
        }
      }
    },
    30_000,
  );
});

function offsets(fixture: CatalogFixture, group: SessionGroup): readonly number[] {
  // The cache is observed by public QueryClient API and catalog page data, independent of query key layout.
  const data = fixture.queryClient
    .getQueriesData<Partial<InfiniteData<SessionCatalogPage, number>>>({})
    .map(([, value]) => value)
    .find((value) => value?.pages?.[0]?.groupInfo?.group === group);
  return data?.pageParams ?? [];
}

async function listForRow(name: string): Promise<HTMLElement> {
  await screen.findByRole("button", { name });
  const list = screen
    .getAllByRole("list")
    .find((element) => within(element).queryByRole("button", { name }) !== null);
  if (list === undefined) throw new Error("Expected the Session row inside a scrollable list.");
  return list;
}

async function pageThrough(fixture: CatalogFixture, window: CatalogWindow, through: number, from = 50) {
  for (let offset = from; offset <= through; offset += 50) {
    await scrollToPage(fixture, window, offset, "end");
  }
}

async function scrollToPage(
  fixture: CatalogFixture,
  window: CatalogWindow,
  offset: number,
  edge: "start" | "end",
) {
  const start = fixture.requests.length;
  scrollToEdge(window.list, edge);
  await waitFor(() => {
    expect(
      fixture.requests
        .slice(start)
        .some(({ request }) => request.group === window.wireGroup && request.offset === offset),
    ).toBe(true);
    expect(offsets(fixture, window.group)).toContain(offset);
  });
  await settled(fixture);
}

function scrollToEdge(list: HTMLElement, edge: "start" | "end") {
  list.scrollTop = edge === "start" ? 0 : Math.max(0, list.scrollHeight - list.clientHeight);
  fireEvent.scroll(list);
}

async function settled(fixture: CatalogFixture) {
  await waitFor(() => {
    expect(fixture.queryClient.isFetching()).toBe(0);
  });
  await act(async () => {
    await new Promise((resolve) => requestAnimationFrame(resolve));
  });
}
