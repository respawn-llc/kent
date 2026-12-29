import {
  act,
  fireEvent,
  render as renderReact,
  renderHook,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useCallback, type ReactElement } from "react";
import { beforeAll, beforeEach, expect, it, mock, vi } from "bun:test";
import { createTestServices, startupRoutes, TestAppProviders } from "@/test-support/app-services";
import { createBrowserNativeBridge } from "@/test-support/native-bridge";
import { deferred } from "@/test-support/chat-runtime";
import { projectEventsFixture } from "@/test-support/project-events";
import { installVirtualizedScrollGeometry } from "@/test-support/resize-observer";

import { appI18n, initializeI18n } from "@/i18n";
import { clearLastProjectRoute, formatRelativeTime, type SessionChatTarget } from "@/app-facade";
import type { SessionCatalogStatus, SessionCatalogSummary } from "@/api";
import type { ProjectTasksViewMemory } from "./projectTasksViewMemory";

it.each(["main", "subagent"] as const)(
  "rejects repeated %s paging and retry while retaining a pending page",
  async (category) => {
    const services = createTestServices([]);
    const list = vi.spyOn(services.api, "listSessionPage").mockResolvedValue({
      projectID: "project-1",
      category,
      sessions: [],
      nextOffset: 50,
    });
    const view = renderHook(() => useHomeSessionPages("project-1", category, true), {
      wrapper: ({ children }: { children: React.ReactNode }) => (
        <TestAppProviders services={services}>{children}</TestAppProviders>
      ),
    });
    await waitFor(() => {
      expect(view.result.current.isSuccess).toBe(true);
    });
    const response = deferred<Awaited<ReturnType<typeof services.api.listSessionPage>>>();
    list.mockReturnValue(response.promise);
    await act(async () => {
      view.result.current.fetchNextPage();
      view.result.current.fetchNextPage();
      view.result.current.refetch();
    });
    expect(list).toHaveBeenCalledTimes(2);
    await act(async () => {
      response.resolve({ projectID: "project-1", category, sessions: [], nextOffset: null });
    });
  },
);

it.each(["main", "subagent"] as const)(
  "ignores disabled %s requests and missing continuation edges",
  async (category) => {
    const services = createTestServices([]);
    const list = vi.spyOn(services.api, "listSessionPage").mockResolvedValue({
      projectID: "project-1",
      category,
      sessions: [],
      nextOffset: null,
    });
    const view = renderHook(({ enabled }) => useHomeSessionPages("project-1", category, enabled), {
      initialProps: { enabled: false },
      wrapper: ({ children }: { children: React.ReactNode }) => (
        <TestAppProviders services={services}>{children}</TestAppProviders>
      ),
    });
    await act(async () => {
      view.result.current.fetchNextPage();
      view.result.current.refetch();
    });
    expect(list).not.toHaveBeenCalled();
    view.rerender({ enabled: true });
    await waitFor(() => {
      expect(view.result.current.isSuccess).toBe(true);
    });
    await act(async () => {
      view.result.current.fetchNextPage();
    });
    expect(list).toHaveBeenCalledTimes(1);
  },
);

const catalogStatuses = [
  "working",
  "compacting",
  "waiting_for_question",
  "waiting_for_approval",
  "error",
  "stopped",
  "idle",
] as const satisfies readonly SessionCatalogStatus[];

function accessibleDescription(name: string): string | null {
  let description: string | null = null;
  screen.getByRole("button", {
    name,
    description: (content) => {
      description = content;
      return true;
    },
  });
  return description;
}

type ProjectQueryFixture = Readonly<{
  data: Readonly<{ displayName: string; projectKey: string }> | undefined;
  error: Error | null;
  isPending: boolean;
}>;

const fixture: {
  projectQuery: ProjectQueryFixture;
  sessions: readonly SessionCatalogSummary[];
  sessionTargets: SessionChatTarget[];
} = {
  projectQuery: {
    data: { displayName: "Kent", projectKey: "KNT" },
    error: null,
    isPending: false,
  },
  sessions: [],
  sessionTargets: [],
};

const actualAppFacade = await import("@/app-facade");
await mock.module("@/app-facade", () => ({
  ...actualAppFacade,
  useAppNavigation: () => ({
    openSessionChat: async (target: SessionChatTarget) => {
      fixture.sessionTargets.push(target);
    },
    selectHomeProject: vi.fn(),
  }),
  useSessionChatCatalogReturn: () => null,
  useOwnedSidebarRoots: () => ({ open: vi.fn() }),
}));

function render(content: ReactElement, services = createTestServices([])) {
  vi.spyOn(services.api, "getProjectEdit").mockImplementation(async () => {
    if (fixture.projectQuery.isPending) {
      return deferred<Awaited<ReturnType<typeof services.api.getProjectEdit>>>().promise;
    }
    if (fixture.projectQuery.error !== null) throw fixture.projectQuery.error;
    return { projectID: "project-1", displayName: "Kent", projectKey: "KNT" };
  });
  vi.spyOn(services.api, "listSessionPage").mockImplementation(async (_projectID, category, offset) => ({
    projectID: "project-1",
    category,
    offset,
    nextOffset: null,
    sessions: fixture.sessions,
  }));
  return renderReact(<TestAppProviders services={services}>{content}</TestAppProviders>);
}

function nativeWindowServices() {
  const bridge = createBrowserNativeBridge();
  const openWindow = vi.fn(async () => "created" as const);
  const services = createTestServices([], {
    ...bridge,
    capabilities: { ...bridge.capabilities, dialogWindows: true },
    dialogs: { ...bridge.dialogs, openWindow },
  });
  return { openWindow, services };
}

await mock.module("./ProjectTasksSurface", () => ({
  ProjectTasksSurface: ({ viewMemory }: Readonly<{ viewMemory: ProjectTasksViewMemory }>) => {
    const registerGrid = useCallback(
      (element: HTMLDivElement | null) => {
        if (element === null) return;
        const memory = viewMemory.read();
        element.scrollTop = memory.verticalOffsetPx;
        element.scrollLeft = memory.horizontalOffsetPx;
      },
      [viewMemory],
    );
    return (
      <div
        aria-label={appI18n.t("home.prototype.projectTasksGrid")}
        onScroll={(event) => {
          viewMemory.setScrollOffsets(event.currentTarget.scrollTop, event.currentTarget.scrollLeft);
        }}
        ref={registerGrid}
        role="grid"
      />
    );
  },
}));

const { HomeProjectContent } = await import("./HomeProjectContent");
const { useHomeSessionPages } = await import("./HomeProjectModel");

beforeAll(async () => initializeI18n());

beforeEach(() => {
  clearLastProjectRoute(createTestServices([]).storageNamespace, "project-1");
  fixture.projectQuery = {
    data: { displayName: "Kent", projectKey: "KNT" },
    error: null,
    isPending: false,
  };
  fixture.sessions = [];
  fixture.sessionTargets = [];
});

it("renders the Task surface while selected Project metadata is pending", () => {
  fixture.projectQuery = {
    data: undefined,
    error: null,
    isPending: true,
  };

  render(<HomeProjectContent projectID="project-1" />);

  expect(
    screen.getByRole("grid", { name: appI18n.t("home.prototype.projectTasksGrid") }),
  ).toBeInTheDocument();
});

it("restores Task-grid pixels after visiting another Project tab", () => {
  render(<HomeProjectContent projectID="project-1" />);
  const grid = screen.getByRole("grid", { name: appI18n.t("home.prototype.projectTasksGrid") });
  grid.scrollTop = 500;
  grid.scrollLeft = 0;
  fireEvent.scroll(grid);

  fireEvent.click(screen.getByRole("tab", { name: appI18n.t("home.prototype.sessions") }));
  expect(
    screen.queryByRole("grid", { name: appI18n.t("home.prototype.projectTasksGrid") }),
  ).not.toBeInTheDocument();

  fireEvent.click(screen.getByRole("tab", { name: appI18n.t("home.prototype.tasks") }));
  const restoredGrid = screen.getByRole("grid", { name: appI18n.t("home.prototype.projectTasksGrid") });
  expect(restoredGrid.scrollTop).toBe(500);
  expect(restoredGrid.scrollLeft).toBe(0);
});

it("offers Project tabs with Tasks selected initially", () => {
  render(<HomeProjectContent projectID="project-1" />);

  expect(screen.getByRole("tab", { name: appI18n.t("home.prototype.tasks") })).toBeInTheDocument();
  expect(
    screen.getByRole("grid", { name: appI18n.t("home.prototype.projectTasksGrid") }),
  ).toBeInTheDocument();
});

it.each([
  ["main", "sessions"],
  ["subagent", "subagents"],
] as const)("opens a %s catalog row through Session Chat navigation", async (category, tabLabel) => {
  const sessionName = "Review chat";
  fixture.sessions = [
    {
      firstPromptPreview: "Review the change",
      id: `${category}-session`,
      shortID: null,
      name: sessionName,
      updatedAt: 1,
      status: "idle",
    },
  ];

  render(<HomeProjectContent projectID="project-1" />);
  fireEvent.click(screen.getByRole("tab", { name: appI18n.t(`home.prototype.${tabLabel}`) }));
  fireEvent.click(await screen.findByRole("button", { name: sessionName }));

  expect(fixture.sessionTargets).toEqual([
    {
      catalogOrigin: { category },
      projectID: "project-1",
      sessionID: `${category}-session`,
    },
  ]);
});

it.each([
  ["main", "sessions"],
  ["subagent", "subagents"],
] as const)("Shift-click opens a %s catalog row natively without navigating", async (category, tabLabel) => {
  const { openWindow, services } = nativeWindowServices();
  fixture.sessions = [
    {
      firstPromptPreview: "Review the change",
      id: `${category}-session`,
      shortID: null,
      name: "Review chat",
      updatedAt: 1,
      status: "idle",
    },
  ];

  render(<HomeProjectContent projectID="project-1" />, services);
  fireEvent.click(screen.getByRole("tab", { name: appI18n.t(`home.prototype.${tabLabel}`) }));
  fireEvent.click(await screen.findByRole("button", { name: "Review chat" }), { shiftKey: true });

  await waitFor(() => {
    expect(openWindow).toHaveBeenCalledTimes(1);
  });
  expect(openWindow).toHaveBeenCalledWith(
    expect.objectContaining({
      params: { projectID: "project-1", sessionID: `${category}-session` },
    }),
  );
  expect(fixture.sessionTargets).toEqual([]);
});

it.each([
  ["main", "sessions"],
  ["subagent", "subagents"],
] as const)("opens a %s catalog row from its independent pop-out icon", async (category, tabLabel) => {
  const { openWindow, services } = nativeWindowServices();
  fixture.sessions = [
    {
      firstPromptPreview: "Review the change",
      id: `${category}-session`,
      shortID: null,
      name: "Review chat",
      updatedAt: 1,
      status: "idle",
    },
  ];

  render(<HomeProjectContent projectID="project-1" />, services);
  fireEvent.click(screen.getByRole("tab", { name: appI18n.t(`home.prototype.${tabLabel}`) }));
  fireEvent.click(await screen.findByRole("button", { name: appI18n.t("app.popOut") }));

  await waitFor(() => {
    expect(openWindow).toHaveBeenCalledTimes(1);
  });
  expect(openWindow).toHaveBeenCalledWith(
    expect.objectContaining({
      params: { projectID: "project-1", sessionID: `${category}-session` },
    }),
  );
  expect(fixture.sessionTargets).toEqual([]);
});

it.each(
  catalogStatuses.flatMap((status) =>
    (["main", "subagent"] as const).map((category) => ({ category, status })),
  ),
)(
  "presents a $status $category row through its title while describing the status",
  async ({ category, status }) => {
    const sessionID = `${category}-status-session`;
    const sessionName = "Review chat";
    fixture.sessions = [
      {
        firstPromptPreview: null,
        id: `${sessionID}-previous`,
        shortID: null,
        name: "Previous chat",
        updatedAt: 2,
        status: "idle",
      },
      {
        firstPromptPreview: "Review the change",
        id: sessionID,
        shortID: null,
        name: sessionName,
        updatedAt: 1,
        status,
      },
      {
        firstPromptPreview: null,
        id: `${sessionID}-next`,
        shortID: null,
        name: "Next chat",
        updatedAt: 1,
        status: "idle",
      },
    ];

    render(<HomeProjectContent projectID="project-1" />);
    fireEvent.click(
      screen.getByRole("tab", {
        name: appI18n.t(`home.prototype.${category === "main" ? "sessions" : "subagents"}`),
      }),
    );
    const row = await screen.findByRole("button", { name: sessionName });
    const item = screen.getAllByRole("listitem")[1];
    if (!item) throw new Error("missing middle Session row");
    const user = userEvent.setup({ delay: null });

    expect(within(item).getAllByRole("button")).toEqual([row]);
    expect(row).toHaveAccessibleName(sessionName);
    expect(within(item).getByText("Review the change")).toBeVisible();
    expect(within(item).getByText(formatRelativeTime(1))).toBeVisible();

    const target = { catalogOrigin: { category }, projectID: "project-1", sessionID };
    fireEvent.click(row);
    act(() => {
      row.focus();
    });
    await user.keyboard("{Enter}");
    expect(fixture.sessionTargets).toEqual([target, target]);

    act(() => {
      screen.getByRole("button", { name: "Previous chat" }).focus();
    });
    await user.tab();
    expect(row).toHaveFocus();
    expect(
      await screen.findByRole("tooltip", { name: appI18n.t(`home.prototype.sessionStatus.${status}`) }),
    ).toBeVisible();
    await user.tab();
    expect(screen.getByRole("button", { name: "Next chat" })).toHaveFocus();
    act(() => {
      row.focus();
    });
    await user.tab({ shift: true });
    expect(screen.getByRole("button", { name: "Previous chat" })).toHaveFocus();

    expect(row).toHaveAccessibleDescription();
  },
);

it("keeps the existing read-error boundary when the Session catalog has no rows", async () => {
  const services = createTestServices(startupRoutes);
  vi.spyOn(services.api, "getProjectEdit").mockResolvedValue({
    projectID: "project-1",
    displayName: "Kent",
    projectKey: "KNT",
  });
  const list = vi.spyOn(services.api, "listSessionPage").mockRejectedValue(new Error("catalog read failed"));
  renderReact(
    <TestAppProviders services={services}>
      <HomeProjectContent projectID="project-1" />
    </TestAppProviders>,
  );
  fireEvent.click(screen.getByRole("tab", { name: appI18n.t("home.prototype.sessions") }));

  expect(await screen.findByRole("alert")).toHaveTextContent("catalog read failed");

  const recoveredSession = {
    id: "recovered-session",
    shortID: null,
    name: "Review chat",
    firstPromptPreview: "Review the change",
    updatedAt: 1,
    status: "idle" as const,
  };
  list.mockResolvedValue({
    projectID: "project-1",
    category: "main",
    sessions: [recoveredSession],
    nextOffset: null,
  });
  fireEvent.click(screen.getByRole("button", { name: appI18n.t("app.retry") }));
  const recoveredRow = await screen.findByRole("button", { name: "Review chat" });
  expect(recoveredRow).toHaveAccessibleDescription();
  await waitFor(() => {
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });
  expect(list).toHaveBeenCalled();
});

it("reports a failed background read alongside the retained Sessions and retries only the read", async () => {
  const services = createTestServices(startupRoutes);
  const events = projectEventsFixture(services.transport);
  const row: SessionCatalogSummary = {
    id: "retained-session",
    shortID: null,
    name: "Review chat",
    firstPromptPreview: null,
    updatedAt: 1,
    status: "working",
  };
  fixture.sessions = [row];
  render(<HomeProjectContent projectID="project-1" />, services);
  fireEvent.click(screen.getByRole("tab", { name: appI18n.t("home.prototype.sessions") }));
  await screen.findByRole("button", { name: "Review chat" });
  await waitFor(() => {
    expect(events.activeCount).toBe(1);
  });
  const starts = events.startCount;
  vi.spyOn(services.api, "listSessionPage").mockRejectedValueOnce(new Error("catalog refresh failed"));
  await act(async () => {
    events.emit({
      action: "updated",
      resource: "session_catalog",
      projectID: "project-1",
      entityID: "project-1",
    });
  });
  expect(await screen.findByRole("alert")).toHaveTextContent("catalog refresh failed");
  expect(screen.getByRole("button", { name: "Review chat" })).toHaveAccessibleDescription(
    appI18n.t("home.prototype.sessionStatus.working"),
  );

  // Only the status changes, so a stale row cannot pass via a title change.
  fixture.sessions = [{ ...row, status: "idle" }];
  fireEvent.click(screen.getByRole("button", { name: appI18n.t("app.retry") }));
  expect(
    await screen.findByRole("button", {
      name: "Review chat",
      description: appI18n.t("home.prototype.sessionStatus.idle"),
    }),
  ).toBeVisible();
  expect(screen.queryByRole("alert")).toBeNull();
  expect(events.startCount).toBe(starts);
});

it("retains loaded Sessions and retries only the failed continuation", async () => {
  const services = createTestServices(startupRoutes);
  const rows = Array.from({ length: 51 }, (_, index): SessionCatalogSummary => ({
    id: String(index),
    shortID: null,
    name: "Chat " + String(index),
    firstPromptPreview: null,
    updatedAt: 51 - index,
    status: "idle",
  }));
  const geometry = installVirtualizedScrollGeometry(600);
  let view: ReturnType<typeof render> | undefined;
  try {
    view = render(<HomeProjectContent projectID="project-1" />, services);
    const offsets: number[] = [];
    let fail = true;
    vi.spyOn(services.api, "listSessionPage").mockImplementation(async (projectID, category, offset) => {
      offsets.push(offset);
      if (offset === 50 && fail) throw new Error("next page unavailable");
      return {
        projectID,
        category,
        sessions: rows.slice(offset, offset + 50),
        nextOffset: offset === 0 ? 50 : null,
      };
    });
    fireEvent.click(screen.getByRole("tab", { name: appI18n.t("home.prototype.sessions") }));
    await screen.findByRole("button", { name: "Chat 0" });
    const list = screen.getByRole("list");
    list.scrollTop = list.scrollHeight - list.clientHeight;
    fireEvent.scroll(list);

    expect(await within(list).findByRole("alert")).toHaveTextContent("next page unavailable");
    expect(within(list).getByRole("button", { name: "Chat 49" })).toBeVisible();
    fireEvent.scroll(list);
    expect(offsets).toEqual([0, 50]);
    fail = false;
    fireEvent.click(within(list).getByRole("button", { name: appI18n.t("app.retry") }));
    expect(await within(list).findByRole("button", { name: "Chat 50" })).toBeVisible();
    expect(within(list).queryByRole("alert")).toBeNull();
    expect(offsets).toEqual([0, 50, 50]);
  } finally {
    view?.unmount();
    geometry.restore();
  }
});

it("recovers the catalog through the visible Retry after live observation fails", async () => {
  const services = createTestServices(startupRoutes);
  vi.spyOn(services.api, "getProjectEdit").mockResolvedValue({
    projectID: "project-1",
    displayName: "Kent",
    projectKey: "KNT",
  });
  const recoveredSession = {
    id: "observation-recovered-session",
    shortID: null,
    name: "Review chat",
    firstPromptPreview: "Review the change",
    updatedAt: 1,
    status: "stopped" as const,
  };
  const list = vi
    .spyOn(services.api, "listSessionPage")
    .mockResolvedValueOnce({
      projectID: "project-1",
      category: "main",
      sessions: [],
      nextOffset: null,
    })
    .mockResolvedValue({
      projectID: "project-1",
      category: "main",
      sessions: [recoveredSession],
      nextOffset: null,
    });
  const events = projectEventsFixture(services.transport);
  renderReact(
    <TestAppProviders services={services}>
      <HomeProjectContent projectID="project-1" />
    </TestAppProviders>,
  );
  fireEvent.click(screen.getByRole("tab", { name: appI18n.t("home.prototype.sessions") }));
  await waitFor(() => {
    expect(events.activeCount).toBe(1);
  });
  await act(async () => {
    events.fail(new Error("catalog observation failed"));
  });
  const startsBeforeRetry = events.startCount;

  expect(await screen.findByRole("alert")).toHaveTextContent("catalog observation failed");
  expect(events.startCount).toBe(startsBeforeRetry);

  fireEvent.click(screen.getByRole("button", { name: appI18n.t("app.retry") }));
  const recoveredRow = await screen.findByRole("button", { name: "Review chat" });
  expect(recoveredRow).toHaveAccessibleDescription();
  expect(list).toHaveBeenCalled();
  expect(events.startCount).toBeGreaterThan(startsBeforeRetry);
});

it.each(["main", "subagent"] as const)(
  "uses a distinct status description for each %s row",
  async (category) => {
    const descriptions: (string | null)[] = [];
    const sessionID = `${category}-status-session`;
    const sessionName = "Review chat";
    for (const status of catalogStatuses) {
      fixture.sessions = [
        {
          firstPromptPreview: "Review the change",
          id: sessionID,
          shortID: null,
          name: sessionName,
          updatedAt: 1,
          status,
        },
      ];
      const view = render(<HomeProjectContent projectID="project-1" />);
      fireEvent.click(
        screen.getByRole("tab", {
          name: appI18n.t(`home.prototype.${category === "main" ? "sessions" : "subagents"}`),
        }),
      );
      await screen.findByRole("button", { name: sessionName });
      expect(screen.getByRole("button", { name: sessionName })).toHaveAccessibleName(sessionName);
      const key = `home.prototype.sessionStatus.${status}`;
      const description = accessibleDescription(sessionName);
      // Assert the mapping, not the wording of the English resource.
      expect(appI18n.exists(key)).toBe(true);
      expect(description).toBe(appI18n.t(key));
      descriptions.push(description);
      view.unmount();
    }

    expect(descriptions.every((description) => description !== null && description.trim().length > 0)).toBe(
      true,
    );
    expect(new Set(descriptions).size).toBe(catalogStatuses.length);
  },
);

it.each([
  ["main", "sessions"],
  ["subagent", "subagents"],
] as const)(
  "uses the %s list context for an unnamed row and shows its preview only once",
  async (category, tabLabel) => {
    const session = {
      firstPromptPreview: "A supplied preview",
      id: "unnamed-session",
      shortID: 73n,
      name: null,
      updatedAt: 1,
      status: "idle" as const,
    };
    fixture.sessions = [session];
    render(<HomeProjectContent projectID="project-1" />);
    fireEvent.click(screen.getByRole("tab", { name: appI18n.t(`home.prototype.${tabLabel}`) }));
    const title = category === "subagent" ? appI18n.t("home.subagentTitle", { id: "73" }) : "73";
    expect(await screen.findByRole("button", { name: title })).toBeVisible();
    expect(screen.getAllByText(session.firstPromptPreview)).toHaveLength(1);
  },
);
