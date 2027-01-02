import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeAll, expect, it, vi } from "bun:test";
import { deferred } from "@/test-support/chat-runtime";
import { appI18n, initializeI18n } from "@/i18n";
import {
  active,
  attention,
  catalogFixture,
  groups,
  inactive,
  main,
  nextPublisherID,
  session,
  sessions,
  subagent,
  type Category,
  type Group,
  createCatalogView,
  installCatalogNavigationMock,
  findGroupHeader,
  groupHeader,
  queryGroupHeader,
  selectCategory,
  sessionTargets,
} from "@/test-support/session-catalog";

await installCatalogNavigationMock();
const { HomeRoute } = await import("@/features/home");
const renderCatalog = createCatalogView(HomeRoute);

beforeAll(async () => initializeI18n());

function row(name: string) {
  return screen.getByRole("button", { name });
}

function missingRow(name: string) {
  expect(screen.queryByRole("button", { name })).not.toBeInTheDocument();
}

async function expectMembership(destination: Group, name: string) {
  const collapsed = groups.filter(
    (group) => queryGroupHeader(group)?.getAttribute("aria-expanded") === "false",
  );
  for (const group of collapsed) fireEvent.click(groupHeader(group));
  await waitFor(() => {
    expect(screen.getAllByRole("button", { name })).toHaveLength(1);
  });
  fireEvent.click(groupHeader(destination));
  await waitFor(() => {
    expect(screen.queryByRole("button", { name })).toBeNull();
  });
  fireEvent.click(groupHeader(destination));
  await waitFor(() => {
    expect(screen.getAllByRole("button", { name })).toHaveLength(1);
  });
  for (const group of collapsed) fireEvent.click(groupHeader(group));
}

async function pageRetry() {
  const name = appI18n.t("app.retry");
  const retry = await screen.findByRole("button", { name });
  for (const list of screen.queryAllByRole("list")) {
    expect(within(list).queryByRole("button", { name })).toBeNull();
  }
  return retry;
}

async function expectExpanded(group: Group, expanded: boolean) {
  await waitFor(() => expect(groupHeader(group)).toHaveAttribute("aria-expanded", String(expanded)));
}

async function settled(fixture: ReturnType<typeof catalogFixture>) {
  await waitFor(() => {
    expect(fixture.queryClient.isFetching()).toBe(0);
  });
}

function expectSamePageWindows(fixture: ReturnType<typeof catalogFixture>, version: bigint) {
  for (const group of groups) {
    const [before, after] = fixture.requests.filter((call) => call.request.group === group);
    if (before?.response.outcome.case !== "success" || after?.response.outcome.case !== "success") {
      throw new Error("Expected successful Page snapshots.");
    }
    const initial = before.response.outcome.value;
    const latest = after.response.outcome.value;
    expect(latest.sessions).toEqual(initial.sessions);
    expect(latest.nextOffset).toEqual(initial.nextOffset);
    if (initial.groupInfo === undefined || latest.groupInfo === undefined) {
      throw new Error("Expected group metadata in both snapshots.");
    }
    expect(latest.groupInfo.hasSessions).toBe(initial.groupInfo.hasSessions);
    if (group === attention) {
      expect(latest.groupInfo.entryVersion).toMatchObject({
        entries: version,
        publisherId: initial.groupInfo.entryVersion?.publisherId,
      });
    }
  }
}

function seed(fixture: ReturnType<typeof catalogFixture>, category: Category = main) {
  const waiting = session("Waiting session", 1, category);
  const running = session("Running session", 2, category);
  const idle = session("Idle session", 3, category);
  fixture.setGroup(attention, [waiting], "project-1", category);
  fixture.setGroup(active, [running], "project-1", category);
  fixture.setGroup(inactive, [idle], "project-1", category);
  return { waiting, running, idle };
}

it.each([main, subagent] as const)(
  "groups category %s before paging and exposes independent ordered disclosures",
  async (category) => {
    const fixture = catalogFixture();
    const waiting = session("Old waiting", 1, category);
    const running = session("Old running", 2, category);
    fixture.setGroup(attention, [waiting], "project-1", category);
    fixture.setGroup(active, [running], "project-1", category);
    fixture.setGroup(inactive, sessions("Newer idle", 100, 200, category), "project-1", category);
    renderCatalog(fixture, category);

    await expectExpanded(attention, true);
    await expectExpanded(active, true);
    await expectExpanded(inactive, false);
    expect(await screen.findByRole("button", { name: "Old waiting" })).toBeVisible();
    expect(row("Old running")).toBeVisible();
    missingRow("Newer idle 1");
    const headers = groups.map(groupHeader);
    const buttons = screen.getAllByRole("button");
    expect(buttons.filter((button) => headers.includes(button))).toEqual(headers);
    await fixture.expectFirstPass(0, category);
    expect(fixture.peakPages).toBeLessThanOrEqual(10);
  },
);

it.each([
  [inactive, "Only idle"],
  [active, "Only running"],
  [attention, "Only waiting"],
] as const)("expands the sole populated group %s", async (group, name) => {
  const fixture = catalogFixture();
  fixture.setGroup(group, [session(name, 1)]);
  renderCatalog(fixture);
  expect(await screen.findByRole("button", { name })).toBeVisible();
  await expectExpanded(group, true);
  for (const other of groups.filter((candidate) => candidate !== group)) {
    expect(queryGroupHeader(other)).toBeNull();
  }
  await fixture.expectFirstPass();
});

it("shows the catalog empty state after all three groups report absence", async () => {
  const fixture = catalogFixture();
  renderCatalog(fixture);
  expect(await screen.findByText(appI18n.t("home.prototype.noSessionsTitle"))).toBeVisible();
  for (const group of groups) expect(queryGroupHeader(group)).toBeNull();
  await fixture.expectFirstPass();
});

it.each([main, subagent] as const)(
  "retains the initialized collapsed Inactive choice when the initially empty category %s gains its first Session",
  async (category) => {
    const fixture = catalogFixture();
    renderCatalog(fixture, category);
    await fixture.expectFirstPass(0, category);
    await fixture.open();
    await fixture.expectFirstPass(3, category);
    expect(await screen.findByText(appI18n.t("home.prototype.noSessionsTitle"))).toBeVisible();
    await settled(fixture);

    const first = session("First inactive", 1, category);
    fixture.setGroup(inactive, [first], "project-1", category);
    await fixture.emit(first, inactive);
    await fixture.expectFirstPass(6, category);
    await expectExpanded(inactive, false);
    missingRow("First inactive");
    fireEvent.click(groupHeader(inactive));
    expect(await screen.findByRole("button", { name: "First inactive" })).toBeVisible();
  },
);

it("hides only the empty group when Needs Attention and Active are populated", async () => {
  const fixture = catalogFixture();
  fixture.setGroup(attention, [session("Waiting session", 1)]);
  fixture.setGroup(active, [session("Running session", 2)]);
  renderCatalog(fixture);
  await fixture.expectFirstPass();
  await expectExpanded(attention, true);
  await expectExpanded(active, true);
  expect(queryGroupHeader(inactive)).toBeNull();
  expect(row("Waiting session")).toBeVisible();
  expect(row("Running session")).toBeVisible();
});

it("shows loading while populated pages wait for native disclosure", async () => {
  const fixture = catalogFixture();
  seed(fixture);
  const loaded = deferred<null>();
  vi.spyOn(fixture.services.nativeBridge.sessionGroupDisclosure, "read").mockImplementation(
    async () => loaded.promise,
  );
  renderCatalog(fixture);
  await fixture.expectFirstPass();
  await settled(fixture);
  expect(queryGroupHeader(active)).toBeNull();
  expect(screen.getByRole("status")).toBeVisible();
  await act(async () => {
    loaded.resolve(null);
  });
  expect(await findGroupHeader(active)).toBeVisible();
});

it("retries a failed collapse on the next click on the same heading", async () => {
  const fixture = catalogFixture();
  seed(fixture);
  renderCatalog(fixture);
  await findGroupHeader(active);
  await settled(fixture);
  const bridge = fixture.services.nativeBridge.sessionGroupDisclosure;
  vi.spyOn(bridge, "write").mockImplementationOnce(async () => {
    throw new Error("Cannot save disclosure");
  });
  fireEvent.click(groupHeader(active));
  await pageRetry();
  await expectExpanded(active, true);
  fireEvent.click(groupHeader(active));
  await expectExpanded(active, false);
  missingRow("Running session");
});

it("replays the failed intent when the operator chooses Retry", async () => {
  const fixture = catalogFixture();
  seed(fixture);
  renderCatalog(fixture);
  await findGroupHeader(active);
  await settled(fixture);
  const bridge = fixture.services.nativeBridge.sessionGroupDisclosure;
  vi.spyOn(bridge, "write").mockImplementationOnce(() => {
    throw new Error("Cannot save disclosure");
  });
  fireEvent.click(groupHeader(active));
  fireEvent.click(await pageRetry());
  await expectExpanded(active, false);
  missingRow("Running session");
});

it("keeps a newer expansion intent when an earlier collapse fails", async () => {
  const fixture = catalogFixture();
  seed(fixture);
  renderCatalog(fixture);
  await findGroupHeader(active);
  await settled(fixture);
  const bridge = fixture.services.nativeBridge.sessionGroupDisclosure;
  const first = deferred<undefined>();
  const second = deferred<undefined>();
  const write = vi
    .spyOn(bridge, "write")
    .mockImplementationOnce(async () => first.promise)
    .mockImplementationOnce(async () => second.promise);
  fireEvent.click(groupHeader(active));
  fireEvent.click(groupHeader(active));
  await act(async () => {
    first.reject(new Error("Earlier write failed"));
  });
  expect(write.mock.calls.map((call) => call[1].active)).toEqual([false, true]);
  await act(async () => {
    second.resolve(undefined);
  });
  await expectExpanded(active, true);
  expect(screen.queryByRole("button", { name: appI18n.t("app.retry") })).toBeNull();
  fireEvent.click(groupHeader(active));
  await expectExpanded(active, false);
});

it("retries a failed initial group read and preserves data from successful groups", async () => {
  const fixture = catalogFixture();
  seed(fixture);
  fixture.holdPages(true);
  renderCatalog(fixture);
  await fixture.expectFirstPass();
  await act(async () => {
    for (const call of fixture.requests) {
      if (call.request.group === attention) call.reject();
      else call.release();
    }
  });
  expect(await screen.findByRole("button", { name: "Running session" })).toBeVisible();
  expect(screen.queryByText(appI18n.t("home.prototype.noSessionsTitle"))).toBeNull();
  fixture.holdPages(false);
  fireEvent.click(await pageRetry());
  expect(await screen.findByRole("button", { name: "Waiting session" })).toBeVisible();
});

it("retains rows when a refresh fails and manually retries the failed read against current membership", async () => {
  const fixture = catalogFixture();
  const { idle } = seed(fixture);
  renderCatalog(fixture);
  await fixture.expectFirstPass();
  await fixture.open();
  await fixture.expectFirstPass(3);
  await settled(fixture);
  fixture.holdPages(true);
  await fixture.emit(idle);
  await fixture.expectFirstPass(6);
  await act(async () => {
    for (const call of fixture.requests.slice(6)) {
      if (call.request.group === active) call.reject();
      else call.release();
    }
  });
  expect(await screen.findByRole("button", { name: "Running session" })).toBeVisible();
  const retry = await pageRetry();
  fixture.move(idle, active);
  fixture.holdPages(false);
  fireEvent.click(retry);
  expect(await screen.findByRole("button", { name: "Idle session" })).toBeVisible();
  expect(row("Waiting session")).toBeVisible();
});

it("keeps keyboard and pointer disclosure choices separately across Project, category and Chat visits", async () => {
  const fixture = catalogFixture();
  const { idle } = seed(fixture);
  fixture.setGroup(attention, [session("Other project's waiting", 4)], "project-2");
  fixture.setGroup(active, [session("Other project's running", 5)], "project-2");
  fixture.setGroup(attention, [session("Subagent waiting", 6, subagent)], "project-1", subagent);
  const view = renderCatalog(fixture);
  const user = userEvent.setup();

  const waitingHeader = await findGroupHeader(attention);
  waitingHeader.focus();
  await user.keyboard("{Enter}");
  await expectExpanded(attention, false);
  expect(waitingHeader).toHaveFocus();
  missingRow("Waiting session");
  await user.tab();
  expect(groupHeader(active)).toHaveFocus();
  await user.keyboard(" ");
  await expectExpanded(active, false);
  missingRow("Running session");
  fireEvent.click(groupHeader(inactive));
  expect(await screen.findByRole("button", { name: "Idle session" })).toBeVisible();
  await expectExpanded(inactive, true);

  selectCategory(subagent);
  expect(await screen.findByRole("button", { name: "Subagent waiting" })).toBeVisible();
  fireEvent.click(groupHeader(attention));
  selectCategory(main);
  await expectExpanded(attention, false);
  await expectExpanded(active, false);
  await expectExpanded(inactive, true);

  view.showProject("project-2");
  selectCategory(main);
  expect(await screen.findByRole("button", { name: "Other project's waiting" })).toBeVisible();
  view.showProject("project-1");
  selectCategory(main);
  await expectExpanded(attention, false);
  await expectExpanded(active, false);
  expect(await screen.findByRole("button", { name: "Idle session" })).toBeVisible();

  fireEvent.click(row("Idle session"));
  expect(sessionTargets).toEqual([
    { projectID: "project-1", sessionID: idle.sessionId, catalogOrigin: { category: "main" } },
  ]);
  view.showProject(null);
  view.returnFromChat();
  await expectExpanded(inactive, true);
  await expectExpanded(attention, false);
  selectCategory(subagent);
  await expectExpanded(attention, false);
});

it("refreshes membership on a category revisit without applying another category's entry version", async () => {
  const fixture = catalogFixture();
  const { waiting, idle } = seed(fixture);
  fixture.setGroup(attention, [session("Subagent waiting", 4, subagent)], "project-1", subagent);
  renderCatalog(fixture);
  await fixture.expectFirstPass();
  fireEvent.click(await findGroupHeader(attention));
  selectCategory(subagent);
  expect(await screen.findByRole("button", { name: "Subagent waiting" })).toBeVisible();
  await fixture.open();
  fixture.move(idle, active);
  await fixture.emit(idle, active);
  fixture.move(waiting, attention);
  fixture.version(99n, subagent);
  await fixture.emit(session("Subagent waiting", 4, subagent), attention, 99n);
  selectCategory(main);
  await expectExpanded(active, true);
  expect(await screen.findByRole("button", { name: "Idle session" })).toBeVisible();
  await expectExpanded(attention, false);
  missingRow("Waiting session");
});

it.each([main, subagent] as const)(
  "moves a session in category %s throughout its lifecycle with Chat closed",
  async (category) => {
    const fixture = catalogFixture();
    const { waiting, running, idle } = seed(fixture, category);
    renderCatalog(fixture, category);
    await fixture.expectFirstPass(0, category);
    await fixture.open();
    await fixture.expectFirstPass(3, category);
    await settled(fixture);
    fireEvent.click(await findGroupHeader(inactive));
    expect(await screen.findByRole("button", { name: "Idle session" })).toBeVisible();
    fixture.move(idle, active);
    fixture.move(running, inactive);
    await fixture.emit(idle, active);
    await fixture.expectFirstPass(6, category);
    await settled(fixture);
    await expectExpanded(active, true);
    await expectMembership(active, "Idle session");
    await expectMembership(inactive, "Running session");

    fixture.move(idle, attention);
    fixture.move(waiting, active);
    fixture.version(1n, category);
    fireEvent.click(groupHeader(attention));
    await fixture.emit(idle, attention, 1n);
    await fixture.expectFirstPass(9, category);
    await settled(fixture);
    await expectExpanded(attention, true);
    await expectMembership(attention, "Idle session");
    await expectMembership(active, "Waiting session");

    fixture.move(idle, active);
    await fixture.emit(idle, active);
    await fixture.expectFirstPass(12, category);
    await waitFor(() => {
      expect(queryGroupHeader(attention)).toBeNull();
    });
    await expectMembership(active, "Idle session");
    fixture.move(idle, inactive);
    await fixture.emit(idle, inactive);
    await fixture.expectFirstPass(15, category);
    await settled(fixture);
    await expectMembership(inactive, "Idle session");
  },
);

it("repairs a missed pre-registration transition using only open and keeps row actions usable before it", async () => {
  const fixture = catalogFixture();
  const { idle } = seed(fixture);
  renderCatalog(fixture);
  await fixture.subscriptionStarted();
  await fixture.expectFirstPass();
  fireEvent.click(await findGroupHeader(inactive));
  fireEvent.click(await screen.findByRole("button", { name: "Idle session" }));
  expect(sessionTargets.at(-1)).toEqual({
    projectID: "project-1",
    sessionID: idle.sessionId,
    catalogOrigin: { category: "main" },
  });
  fixture.move(idle, active);
  await fixture.emit(idle, active);
  expect(fixture.requests).toHaveLength(3);
  expect(row("Idle session")).toBeVisible();
  await fixture.open();
  await fixture.expectFirstPass(3);
  await settled(fixture);
  await waitFor(() => {
    expect(queryGroupHeader(inactive)).toBeNull();
  });
  await expectMembership(active, "Idle session");
  expect(fixture.observation.startCount).toBe(1);
});

it.each([active, attention] as const)(
  "accepts a single entry into %s while the open refresh is pending",
  async (destination) => {
    const fixture = catalogFixture();
    const { idle } = seed(fixture);
    renderCatalog(fixture);
    await fixture.expectFirstPass();
    fireEvent.click(await findGroupHeader(inactive));
    fireEvent.click(groupHeader(attention));
    await expectExpanded(attention, false);
    fixture.holdPages(true);
    await fixture.open();
    await fixture.expectFirstPass(3);
    fixture.move(idle, destination);
    if (destination === attention) fixture.version(1n);
    await fixture.emit(idle, destination, destination === attention ? 1n : undefined);
    // All currently requested pages captured the old membership at their invocation.
    fixture.holdPages(false);
    await fixture.release(3);
    await fixture.expectFirstPass(6);
    await settled(fixture);
    await waitFor(() => {
      expect(queryGroupHeader(inactive)).toBeNull();
    });
    await expectExpanded(destination, true);
    await expectMembership(destination, "Idle session");
  },
);

it.each([false, true])(
  "reconciles same visible windows across delayed open (off-window entry: %s)",
  async (entered) => {
    const fixture = catalogFixture();
    const oldWaiting = session("Old waiting outside page", 1);
    const oldIdle = session("Old idle outside page", 2);
    fixture.setGroup(attention, [...sessions("New waiting", 500, 50), oldWaiting]);
    fixture.setGroup(active, [session("Running visible", 3)]);
    fixture.setGroup(inactive, [...sessions("New idle", 100, 200), oldIdle]);
    fixture.version(7n);
    renderCatalog(fixture);
    await fixture.subscriptionStarted();
    await fixture.expectFirstPass();
    fireEvent.click(await screen.findByRole("button", { name: "New waiting 1" }));
    expect(sessionTargets).toHaveLength(1);
    const header = await findGroupHeader(attention);
    header.focus();
    await userEvent.setup().keyboard("{Enter}");
    await expectExpanded(attention, false);
    missingRow("New waiting 1");
    if (entered) {
      fixture.move(oldWaiting, inactive);
      fixture.move(oldIdle, attention);
      fixture.version(8n);
      await fixture.emit(oldIdle, attention, 8n);
      expect(fixture.requests).toHaveLength(3);
    }
    await fixture.open();
    await fixture.expectFirstPass(3);
    await settled(fixture);
    expectSamePageWindows(fixture, entered ? 8n : 7n);
    await expectExpanded(attention, entered);
    if (entered) expect(await screen.findByRole("button", { name: "New waiting 1" })).toBeVisible();
    else missingRow("New waiting 1");
    expect(fixture.requests).toHaveLength(6);
    expect(fixture.peakPages).toBeLessThanOrEqual(10);
  },
);

it("keeps a manual collapse after a live entry, older Page, equal Page, duplicate event and unrelated events", async () => {
  const fixture = catalogFixture();
  const { waiting, idle } = seed(fixture);
  fixture.version(4n);
  renderCatalog(fixture);
  await fixture.expectFirstPass();
  fireEvent.click(await findGroupHeader(attention));
  fixture.holdPages(true);
  await fixture.open();
  await fixture.expectFirstPass(3);
  fixture.move(idle, attention);
  fixture.version(5n);
  await fixture.emit(idle, attention, 5n);
  await expectExpanded(attention, true);
  fireEvent.click(groupHeader(attention));
  await expectExpanded(attention, false);
  await fixture.release(3);
  await fixture.expectFirstPass(6);
  fixture.holdPages(false);
  await fixture.release(6);
  await settled(fixture);
  await expectExpanded(attention, false);
  await fixture.emit(idle, attention, 5n);
  await fixture.expectFirstPass(9);
  await settled(fixture);
  await expectExpanded(attention, false);
  await fixture.emit(waiting); // ordinary settings update of a waiting session
  await fixture.expectFirstPass(12);
  await settled(fixture);
  await expectExpanded(attention, false);
  fixture.move(idle, active);
  await fixture.emit(idle, active);
  await fixture.expectFirstPass(15);
  await settled(fixture);
  await expectExpanded(attention, false);
  await fixture.emit(session("Other category", 4, subagent), attention, 100n);
  await fixture.expectFirstPass(18);
  await settled(fixture);
  await expectExpanded(attention, false);
  await fixture.emit(session("Other project", 5), attention, 1000n, "project-2");
  expect(fixture.requests).toHaveLength(21);
  await expectExpanded(attention, false);
  fixture.move(idle, attention);
  fixture.version(6n);
  await fixture.emit(idle, attention, 6n);
  await expectExpanded(attention, true);
});

it("keeps the live entry version received before the first Page of a revisit", async () => {
  const fixture = catalogFixture();
  const { idle } = seed(fixture);
  fixture.version(4n);
  const view = renderCatalog(fixture);
  await fixture.expectFirstPass();
  await fixture.open();
  await fixture.expectFirstPass(3);
  await settled(fixture);
  fireEvent.click(await findGroupHeader(attention));
  await expectExpanded(attention, false);

  view.showProject(null);
  await waitFor(() => {
    expect(fixture.observation.activeCount).toBe(0);
  });
  fixture.holdPages(true);
  view.showProject("project-1");
  selectCategory(main);
  await fixture.expectFirstPass(6);
  await fixture.open();
  fixture.move(idle, attention);
  fixture.version(5n);
  await fixture.emit(idle, attention, 5n);
  await fixture.release(6);
  await fixture.expectFirstPass(9);
  // The newer Page is still held. Only the live entry can have reopened this group.
  await expectExpanded(attention, true);
  fireEvent.click(groupHeader(attention));
  await expectExpanded(attention, false);
  fixture.holdPages(false);
  await fixture.release(9);
  await settled(fixture);
  await expectExpanded(attention, false);
  await fixture.emit(idle, attention, 5n);
  await fixture.expectFirstPass(12);
  await settled(fixture);
  await expectExpanded(attention, false);
});

it.each([false, true])(
  "preserves the same-publisher baseline across observation Retry (missed entry: %s)",
  async (entered) => {
    const fixture = catalogFixture();
    const { waiting, idle } = seed(fixture);
    fixture.version(4n);
    renderCatalog(fixture);
    await fixture.expectFirstPass();
    await fixture.open();
    await fixture.expectFirstPass(3);
    await settled(fixture);
    fireEvent.click(await findGroupHeader(attention));
    await expectExpanded(attention, false);
    await fixture.failObservation();
    const retry = await pageRetry();
    if (entered) {
      fixture.move(waiting, active);
      fixture.move(idle, attention);
      fixture.version(5n);
      await fixture.emit(idle, attention, 5n);
    }
    expect(fixture.requests).toHaveLength(6);
    fireEvent.click(retry);
    await waitFor(() => {
      expect(fixture.observation.startCount).toBe(2);
    });
    await fixture.open();
    await settled(fixture);
    await expectExpanded(attention, entered);
    if (entered) await expectMembership(attention, "Idle session");
    else missingRow("Waiting session");
  },
);

it.each(["zero-then-entry", "page", "live"] as const)(
  "uses a new publisher's entry count independently of the old count (%s)",
  async (mode) => {
    const fixture = catalogFixture();
    const { waiting, idle } = seed(fixture);
    fixture.version(100n);
    renderCatalog(fixture);
    await fixture.expectFirstPass();
    await fixture.open();
    await fixture.expectFirstPass(3);
    await settled(fixture);
    fireEvent.click(await findGroupHeader(attention));
    await expectExpanded(attention, false);
    fixture.replacePublisher(nextPublisherID);
    if (mode === "zero-then-entry") {
      await fixture.emit(waiting);
      await fixture.expectFirstPass(6);
      await settled(fixture);
      await expectExpanded(attention, false);
    }

    const start = fixture.requests.length;
    fixture.move(idle, attention);
    fixture.version(1n);
    if (mode === "live") await fixture.emit(idle, attention, 1n);
    else await fixture.emit(waiting); // Only the newer Page contains the entry version.
    await fixture.expectFirstPass(start);
    await settled(fixture);
    await expectExpanded(attention, true);
    await expectMembership(attention, "Idle session");
    fireEvent.click(groupHeader(attention));
    await fixture.emit(idle, attention, 1n);
    await fixture.expectFirstPass(start + 3);
    await settled(fixture);
    await expectExpanded(attention, false);
  },
);

it("retains disclosure across empty Active/Inactive and reopens Attention after becoming empty", async () => {
  const fixture = catalogFixture();
  const { waiting, running, idle } = seed(fixture);
  renderCatalog(fixture);
  await fixture.expectFirstPass();
  await fixture.open();
  await fixture.expectFirstPass(3);
  await settled(fixture);
  fireEvent.click(await findGroupHeader(active));
  fireEvent.click(groupHeader(attention));
  fixture.move(waiting, inactive);
  fixture.move(running, inactive);
  await fixture.emit(waiting, inactive);
  await fixture.expectFirstPass(6);
  await waitFor(() => {
    expect(queryGroupHeader(active)).toBeNull();
    expect(queryGroupHeader(attention)).toBeNull();
  });
  fixture.move(running, active);
  await fixture.emit(running, active);
  await fixture.expectFirstPass(9);
  await settled(fixture);
  await expectExpanded(active, false);
  await expectExpanded(inactive, false);
  fixture.move(idle, attention);
  fixture.version(1n);
  await fixture.emit(idle, attention, 1n);
  await fixture.expectFirstPass(12);
  await settled(fixture);
  await expectExpanded(attention, true);
  expect(await screen.findByRole("button", { name: "Idle session" })).toBeVisible();

  fireEvent.click(groupHeader(inactive));
  await expectExpanded(inactive, true);
  fixture.move(waiting, active);
  await fixture.emit(waiting, active);
  await waitFor(() => {
    expect(queryGroupHeader(inactive)).toBeNull();
  });
  await settled(fixture);
  fixture.move(waiting, inactive);
  await fixture.emit(waiting, inactive);
  await expectExpanded(inactive, true);
  expect(await screen.findByRole("button", { name: "Waiting session" })).toBeVisible();
});

it("continues to show readable pages after registration failure, retries observation explicitly and refreshes current membership", async () => {
  const fixture = catalogFixture();
  const { idle } = seed(fixture);
  fixture.holdPages(true);
  renderCatalog(fixture);
  await fixture.subscriptionStarted();
  await fixture.failObservation();
  await fixture.expectFirstPass();
  fixture.holdPages(false);
  await fixture.release(0);
  expect(await screen.findByRole("button", { name: "Running session" })).toBeVisible();
  fireEvent.click(await findGroupHeader(inactive));
  expect(await screen.findByRole("button", { name: "Idle session" })).toBeVisible();
  const retry = await pageRetry();
  expect(fixture.observation.startCount).toBe(1);
  fixture.move(idle, active);
  fireEvent.click(retry);
  await waitFor(() => {
    expect(fixture.observation.startCount).toBe(2);
  });
  await fixture.open();
  await waitFor(() => {
    expect(queryGroupHeader(inactive)).toBeNull();
  });
  expect(await screen.findByRole("button", { name: "Idle session" })).toBeVisible();
  expect(fixture.observation.startCount).toBe(2);
});

it("allows normal Chat navigation from a catalog with failed observation", async () => {
  const fixture = catalogFixture();
  const { running } = seed(fixture);
  renderCatalog(fixture);
  await fixture.subscriptionStarted();
  await fixture.failObservation();
  expect(await pageRetry()).toBeVisible();
  fireEvent.click(await screen.findByRole("button", { name: "Running session" }));
  expect(sessionTargets).toEqual([
    { projectID: "project-1", sessionID: running.sessionId, catalogOrigin: { category: "main" } },
  ]);
  expect(fixture.observation.startCount).toBe(1);
});

it.each(["open", "shift", "pop-out"] as const)("uses %s on the same moved Session ID", async (action) => {
  const fixture = catalogFixture(action !== "open");
  const moved = session("Moved session", 1);
  fixture.setGroup(inactive, [moved]);
  renderCatalog(fixture);
  await fixture.expectFirstPass();
  await fixture.open();
  await fixture.expectFirstPass(3);
  await settled(fixture);
  fixture.move(moved, active);
  await fixture.emit(moved, active);
  await fixture.expectFirstPass(6);
  await waitFor(() => {
    expect(queryGroupHeader(inactive)).toBeNull();
  });
  // Active's default is expanded even when the only initial group was Inactive.
  await expectExpanded(active, true);
  const button = await screen.findByRole("button", { name: "Moved session" });
  if (action === "pop-out") fireEvent.click(screen.getByRole("button", { name: appI18n.t("app.popOut") }));
  else fireEvent.click(button, { shiftKey: action === "shift" });
  if (action === "open") {
    expect(sessionTargets).toEqual([
      { projectID: "project-1", sessionID: moved.sessionId, catalogOrigin: { category: "main" } },
    ]);
  } else {
    await waitFor(() => {
      expect(fixture.openWindow).toHaveBeenCalledTimes(1);
    });
    expect(fixture.openWindow).toHaveBeenCalledWith(
      expect.objectContaining({
        params: { projectID: "project-1", sessionID: moved.sessionId },
      }),
    );
    expect(sessionTargets).toEqual([]);
  }
});
