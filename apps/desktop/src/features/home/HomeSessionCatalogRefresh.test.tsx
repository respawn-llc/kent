import { act, renderHook, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "bun:test";

import type { SessionCatalogPage, SessionCategory } from "@/api";
import {
  createTestServices,
  startupRoutes,
  TestAppProviders,
  type TestAppServices,
} from "@/test-support/app-services";
import { projectEventsFixture } from "@/test-support/project-events";

import { useHomeSessionPages } from "./HomeProjectModel";

type CatalogRowStatus = "idle" | "error" | "compacting" | "stopped";

type CatalogRowFixture = Readonly<{
  id: string;
  shortID: bigint | null;
  category: SessionCategory;
  name: string | null;
  firstPromptPreview: string | null;
  updatedAt: number;
  status: CatalogRowStatus;
}>;

type CatalogRequest = Readonly<{
  projectID: string;
  category: SessionCategory;
  offset: number;
}>;

function catalogFixture() {
  const requests: CatalogRequest[] = [];
  const statuses = new Map<string, CatalogRowStatus>();
  const statusKey = (projectID: string, category: SessionCategory, offset: number) =>
    `${projectID}:${category}:${String(offset)}`;

  function page(projectID: string, category: SessionCategory, offset: number): SessionCatalogPage {
    requests.push({ projectID, category, offset });
    const rows: readonly CatalogRowFixture[] = [
      {
        id: `${category}-${String(offset)}`,
        shortID: null,
        category,
        name: `${category} at ${String(offset)}`,
        firstPromptPreview: `Preview at ${String(offset)}`,
        updatedAt: offset + 1,
        status: statuses.get(statusKey(projectID, category, offset)) ?? "idle",
      },
    ];
    return {
      projectID,
      category,
      sessions: rows,
      nextOffset: offset < 500 ? offset + 50 : null,
    };
  }

  return {
    requests,
    page,
    setStatus(projectID: string, category: SessionCategory, offset: number, status: CatalogRowStatus) {
      statuses.set(statusKey(projectID, category, offset), status);
    },
  };
}

function renderSessionCatalog(services: TestAppServices, projectID: string, category: SessionCategory) {
  return renderHook(() => useHomeSessionPages(projectID, category, true), {
    wrapper: wrapperFor(services),
  });
}

function wrapperFor(services: TestAppServices) {
  return ({ children }: { children: React.ReactNode }) => (
    <TestAppProviders services={services}>{children}</TestAppProviders>
  );
}

function expectOnlyProjectObservations(
  services: TestAppServices,
  events: ReturnType<typeof projectEventsFixture>,
) {
  expect(services.transport.descriptorSubscriptionStarts).toHaveLength(events.startCount);
  expect(services.transport.attachedSessionCalls).toEqual([]);
}

async function loadSessionPages(
  view: Readonly<{ result: { current: ReturnType<typeof useHomeSessionPages> } }>,
  targetPages: number,
) {
  for (let pages = view.result.current.data?.pages.length ?? 0; pages < targetPages; pages += 1) {
    await act(async () => {
      view.result.current.fetchNextPage();
    });
    await waitFor(() => {
      expect(view.result.current.data?.pages.length).toBe(pages + 1);
    });
  }
}

afterEach(() => {
  vi.restoreAllMocks();
});

it.each(["main", "subagent"] as const)(
  "refreshes retained %s pages from the first retained offset after a scoped catalog change",
  async (category) => {
    const fixture = catalogFixture();
    const services = createTestServices(startupRoutes);
    const list = vi
      .spyOn(services.api, "listSessionPage")
      .mockImplementation(async (projectID, requestCategory, offset) =>
        fixture.page(projectID, requestCategory, offset),
      );
    const events = projectEventsFixture(services.transport);
    const view = renderSessionCatalog(services, "project-1", category);
    await waitFor(() => {
      expect(view.result.current.isSuccess).toBe(true);
    });

    for (let index = 0; index < 10; index += 1) {
      await act(async () => {
        view.result.current.fetchNextPage();
      });
      await waitFor(() => {
        expect(fixture.requests).toHaveLength(index + 2);
      });
    }
    expect(view.result.current.data?.pageParams).toEqual([50, 100, 150, 200, 250, 300, 350, 400, 450, 500]);
    const requestsBefore = fixture.requests.length;

    fixture.setStatus("project-1", category, 100, "error");
    await act(async () => {
      events.emit({
        action: "updated",
        resource: "session_catalog",
        projectID: "project-1",
        entityID: "project-1",
      });
    });

    await waitFor(() => {
      expect(fixture.requests.length).toBeGreaterThanOrEqual(requestsBefore + 10);
    });
    const refreshed = fixture.requests.slice(requestsBefore);
    expect(refreshed.map((request) => request.offset)).toEqual([
      50, 100, 150, 200, 250, 300, 350, 400, 450, 500,
    ]);
    expect(refreshed.every((request) => request.category === category)).toBe(true);

    await waitFor(() => {
      const rows = view.result.current.data?.pages.flatMap((page) => page.sessions) ?? [];
      expect(rows.find((row) => row.id === `${category}-100`)).toMatchObject({ status: "error" });
    });
    const rows = view.result.current.data?.pages.flatMap((page) => page.sessions) ?? [];
    expect(rows.map((row) => row.id)).toEqual(
      [50, 100, 150, 200, 250, 300, 350, 400, 450, 500].map((offset) => `${category}-${String(offset)}`),
    );
    expect(list).toHaveBeenCalled();
    expectOnlyProjectObservations(services, events);
  },
);

it("refreshes only the Project-scoped catalog window", async () => {
  const fixture = catalogFixture();
  const services = createTestServices(startupRoutes);
  vi.spyOn(services.api, "listSessionPage").mockImplementation(async (projectID, category, offset) =>
    fixture.page(projectID, category, offset),
  );
  const events = projectEventsFixture(services.transport);
  const view = renderHook(
    () => ({
      first: useHomeSessionPages("project-1", "main", true),
      second: useHomeSessionPages("project-2", "main", true),
    }),
    { wrapper: wrapperFor(services) },
  );
  await waitFor(() => {
    expect(view.result.current.first.isSuccess).toBe(true);
    expect(view.result.current.second.isSuccess).toBe(true);
  });
  const projectRequests = (projectID: string) =>
    fixture.requests.filter((request) => request.projectID === projectID).length;
  const firstBefore = projectRequests("project-1");
  const secondBefore = projectRequests("project-2");

  await act(async () => {
    events.emit({
      action: "updated",
      resource: "session_catalog",
      projectID: "project-1",
      entityID: "project-1",
    });
  });
  await waitFor(() => {
    expect(projectRequests("project-1")).toBeGreaterThan(firstBefore);
  });
  expect(projectRequests("project-2")).toBe(secondBefore);

  const firstAfter = projectRequests("project-1");
  await act(async () => {
    events.emit({
      action: "updated",
      resource: "session_catalog",
      projectID: "project-2",
      entityID: "project-2",
    });
  });
  await waitFor(() => {
    expect(projectRequests("project-2")).toBeGreaterThan(secondBefore);
  });
  expect(projectRequests("project-1")).toBe(firstAfter);
});

it("retains rows when live observation fails and reads current facts on ordinary re-entry", async () => {
  const fixture = catalogFixture();
  const services = createTestServices(startupRoutes);
  vi.spyOn(services.api, "listSessionPage").mockImplementation(async (projectID, category, offset) =>
    fixture.page(projectID, category, offset),
  );
  const events = projectEventsFixture(services.transport);
  const view = renderHook(
    ({ enabled }: { enabled: boolean }) => useHomeSessionPages("project-1", "main", enabled),
    { initialProps: { enabled: true }, wrapper: wrapperFor(services) },
  );
  await waitFor(() => {
    expect(view.result.current.isSuccess).toBe(true);
  });
  await waitFor(() => {
    expect(events.activeCount).toBe(1);
  });
  await loadSessionPages(view, 2);
  const requestsBeforeFailure = fixture.requests.length;
  const startsBeforeFailure = events.startCount;

  await act(async () => {
    events.emit({
      action: "updated",
      resource: "task",
      projectID: "project-1",
      entityID: "task-1",
    });
  });
  await new Promise((resolve) => setTimeout(resolve, 25));
  expect(fixture.requests).toHaveLength(requestsBeforeFailure);

  await act(async () => {
    events.fail(new Error("catalog observation failed"));
  });
  await waitFor(() => {
    expect(view.result.current.isError).toBe(true);
  });
  expect(view.result.current.data?.pages).toHaveLength(2);
  expect(fixture.requests).toHaveLength(requestsBeforeFailure);
  expect(events.startCount).toBe(startsBeforeFailure);

  fixture.setStatus("project-1", "main", 0, "stopped");
  expect(view.result.current.data?.pages[0]?.sessions[0]).toMatchObject({ status: "idle" });

  view.rerender({ enabled: false });
  await waitFor(() => {
    expect(events.activeCount).toBe(0);
  });
  view.rerender({ enabled: true });
  await waitFor(() => {
    expect(events.activeCount).toBe(1);
  });
  await act(async () => {
    events.open();
  });

  await waitFor(() => {
    expect(view.result.current.data?.pages[0]?.sessions[0]).toMatchObject({ status: "stopped" });
  });
  expect(view.result.current.data?.pages).toHaveLength(2);
  expectOnlyProjectObservations(services, events);
});

it("keeps independent retained windows when switching categories and refreshing one", async () => {
  const fixture = catalogFixture();
  const services = createTestServices(startupRoutes);
  vi.spyOn(services.api, "listSessionPage").mockImplementation(async (projectID, category, offset) =>
    fixture.page(projectID, category, offset),
  );
  const events = projectEventsFixture(services.transport);
  const view = renderHook(
    ({ active }: { active: SessionCategory }) => ({
      main: useHomeSessionPages("project-1", "main", active === "main"),
      subagent: useHomeSessionPages("project-1", "subagent", active === "subagent"),
    }),
    { initialProps: { active: "main" }, wrapper: wrapperFor(services) },
  );
  const requestsFor = (category: SessionCategory) =>
    fixture.requests.filter((request) => request.category === category);
  await waitFor(() => {
    expect(view.result.current.main.isSuccess).toBe(true);
  });
  for (let index = 0; index < 10; index += 1) {
    await act(async () => {
      view.result.current.main.fetchNextPage();
    });
    await waitFor(() => {
      expect(requestsFor("main")).toHaveLength(index + 2);
    });
  }
  expect(view.result.current.main.data?.pageParams).toEqual([
    50, 100, 150, 200, 250, 300, 350, 400, 450, 500,
  ]);

  view.rerender({ active: "subagent" });
  await waitFor(() => {
    expect(view.result.current.subagent.isSuccess).toBe(true);
  });
  for (let index = 0; index < 10; index += 1) {
    await act(async () => {
      view.result.current.subagent.fetchNextPage();
    });
    await waitFor(() => {
      expect(requestsFor("subagent")).toHaveLength(index + 2);
    });
  }
  expect(view.result.current.subagent.data?.pageParams).toEqual([
    50, 100, 150, 200, 250, 300, 350, 400, 450, 500,
  ]);
  expect(view.result.current.main.data?.pageParams).toEqual([
    50, 100, 150, 200, 250, 300, 350, 400, 450, 500,
  ]);

  view.rerender({ active: "main" });
  await waitFor(() => {
    expect(view.result.current.main.isFetching).toBe(false);
  });
  expect(view.result.current.main.data?.pageParams).toEqual([
    50, 100, 150, 200, 250, 300, 350, 400, 450, 500,
  ]);
  const mainBefore = requestsFor("main").length;
  const subagentBefore = requestsFor("subagent").length;

  fixture.setStatus("project-1", "main", 100, "error");
  await act(async () => {
    events.emit({
      action: "updated",
      resource: "session_catalog",
      projectID: "project-1",
      entityID: "project-1",
    });
  });
  await waitFor(() => {
    expect(requestsFor("main").length).toBeGreaterThanOrEqual(mainBefore + 10);
  });
  expect(
    requestsFor("main")
      .slice(mainBefore)
      .map((request) => request.offset),
  ).toEqual([50, 100, 150, 200, 250, 300, 350, 400, 450, 500]);
  expect(requestsFor("subagent")).toHaveLength(subagentBefore);
  await waitFor(() => {
    const rows = view.result.current.main.data?.pages.flatMap((page) => page.sessions) ?? [];
    expect(rows.find((row) => row.id === "main-100")).toMatchObject({ status: "error" });
  });

  view.rerender({ active: "subagent" });
  await waitFor(() => {
    expect(view.result.current.subagent.data?.pageParams).toEqual([
      50, 100, 150, 200, 250, 300, 350, 400, 450, 500,
    ]);
  });
  expect(
    view.result.current.subagent.data?.pages.flatMap((page) => page.sessions).map((row) => row.id),
  ).toEqual([50, 100, 150, 200, 250, 300, 350, 400, 450, 500].map((offset) => `subagent-${String(offset)}`));
  expect(view.result.current.main.data?.pageParams).toEqual([
    50, 100, 150, 200, 250, 300, 350, 400, 450, 500,
  ]);
  expectOnlyProjectObservations(services, events);
});
