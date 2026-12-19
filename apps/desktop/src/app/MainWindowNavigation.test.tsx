import { createMemoryHistory, Outlet, RouterProvider } from "@tanstack/react-router";
import { afterEach, expect, it, mock, vi } from "bun:test";
import { act, render, screen, waitFor } from "@testing-library/react";
import * as Atom from "effect/reactivity/Atom";
import * as Stream from "effect/Stream";

import {
  ChatPromptPresenceProvider,
  SessionChatCatalogReturnProvider,
  SidebarRootContext,
  SidebarShellContext,
  useAppServices,
  type AppServices,
} from "@/app-facade";
import { StatusContext } from "@/app-facade";
import type { StartupViewModel } from "@/features/startup";
import type { NativeMainNavigation } from "@app/native-bridge";
import { sessionSettingsRead } from "@/test-support/chat-destination";
import {
  sessionLinkRpcOperationNames,
  sessionLinkWorkStartingOperationNames,
  subagentSessionReadFixture,
  sessionSettingsSubscriptionRoute,
  worktreeBrowserFixtureRoute,
  workspaceWorktreeBrowserFixtureRoute,
} from "@/test-support/api";
import { deferred, transcriptPage } from "@/test-support/chat-runtime";
import { TestAppProviders, createTestServices } from "@/test-support/app-services";
import { createTestSidebarController, createTestSidebarShell } from "@/test-support/sidebar";
import { StaticMarkdown } from "@/ui/markdown";
import type { StatusNotice } from "@/ui";
import { MainWindowNavigation } from "./MainWindowNavigation";

const sessionID = "123e4567-e89b-42d3-a456-426614174000";
const sidebarRoots = createTestSidebarController();
const sidebarShell = createTestSidebarShell();
let currentMarkdown = "";
let currentStartup: Pick<StartupViewModel, "state" | "target"> | undefined;

const actualRouteComponents = await import("./routeComponents");
await mock.module("./routeComponents", () => ({
  ...actualRouteComponents,
  RootRoute: () => {
    const services = useAppServices();
    return (
      <SidebarRootContext.Provider value={sidebarRoots}>
        <SidebarShellContext.Provider value={sidebarShell}>
          <SessionChatCatalogReturnProvider>
            <ChatPromptPresenceProvider>
              <MainWindowNavigation startup={currentStartup ?? readyStartup(services)}>
                <Outlet />
              </MainWindowNavigation>
            </ChatPromptPresenceProvider>
          </SessionChatCatalogReturnProvider>
        </SidebarShellContext.Provider>
      </SidebarRootContext.Provider>
    );
  },
  ProjectRoute: () => <TestProjectDestination markdown={currentMarkdown} />,
}));
const { createAppRouter } = await import("./routes");

afterEach(() => {
  currentStartup = undefined;
  vi.restoreAllMocks();
});

it("opens a dormant Subagent Session in another Project from native Session-link delivery", async () => {
  const linkedSession = subagentSessionReadFixture(sessionID);
  const services = createTestServices(chatReadRoutes(linkedSession.route));
  configureChat(services);
  const resolveSessionLink = vi.spyOn(services.api, "resolveSessionLink").mockResolvedValue({
    kind: "resolved",
    projectID: "linked-project",
    sessionID,
  });
  const attachment = vi.spyOn(services.transport, "attachSession");
  const { router } = await renderLinkedProject(services, "", undefined, [
    { kind: "sessionLink", url: `kent://session/${sessionID}` },
  ]);

  expect(await screen.findByTestId("chat-shell")).toBeInTheDocument();
  expect(linkedSession.hasMainViewRead(services.transport.attachedSessionCalls)).toBe(true);
  expect(router.state.location.pathname).toBe(`/projects/linked-project/sessions/${sessionID}`);
  expect(resolveSessionLink).toHaveBeenCalledWith(sessionID);
  expect(attachment).not.toHaveBeenCalled();
  const rpcOperations = sessionLinkRpcOperationNames(services.transport);
  const workStartingOperations = sessionLinkWorkStartingOperationNames();
  expect(rpcOperations.filter((operation) => workStartingOperations.includes(operation))).toEqual([]);
});

it("does not let a late earlier Session link replace a later opened choice", async () => {
  const earlierSessionID = "123e4567-e89b-42d3-a456-426614174001";
  const earlierLookup = deferred<Awaited<ReturnType<AppServices["api"]["resolveSessionLink"]>>>();
  const linkedSession = subagentSessionReadFixture(sessionID);
  const services = createTestServices(chatReadRoutes(linkedSession.route));
  configureChat(services);
  const resolveSessionLink = vi
    .spyOn(services.api, "resolveSessionLink")
    .mockImplementation(async (linkedSessionID) =>
      linkedSessionID === earlierSessionID
        ? earlierLookup.promise
        : Promise.resolve({ kind: "resolved", projectID: "linked-project", sessionID }),
    );
  const { router } = await renderLinkedProject(services, "", undefined, [
    { kind: "sessionLink", url: `kent://session/${earlierSessionID}` },
    { kind: "sessionLink", url: `kent://session/${sessionID}` },
  ]);

  expect(await screen.findByTestId("chat-shell")).toBeInTheDocument();
  expect(router.state.location.pathname).toBe(`/projects/linked-project/sessions/${sessionID}`);
  await waitFor(() => {
    expect(resolveSessionLink).toHaveBeenCalledTimes(2);
  });

  await act(async () => {
    earlierLookup.resolve({
      kind: "resolved",
      projectID: "earlier-project",
      sessionID: earlierSessionID,
    });
    await earlierLookup.promise;
    await new Promise((resolve) => setTimeout(resolve, 0));
  });

  expect(router.state.location.pathname).toBe(`/projects/linked-project/sessions/${sessionID}`);
});

it("reports a malformed Session link delivered by the native ingress", async () => {
  const services = createTestServices([]);
  const resolveSessionLink = vi.spyOn(services.api, "resolveSessionLink");
  const attachment = vi.spyOn(services.transport, "attachSession");
  const { notices, router } = await renderLinkedProject(services, "", undefined, [
    { kind: "sessionLink", url: "kent://session/not-a-uuid" },
  ]);

  await waitFor(() => {
    expect(notices).toHaveLength(1);
  });
  expect(notices[0]?.tone).toBe("danger");
  expect(router.state.location.pathname).toBe("/projects/project-a");
  expect(resolveSessionLink).not.toHaveBeenCalled();
  expect(attachment).not.toHaveBeenCalled();
});

it("reports malformed Session links while startup is unavailable", async () => {
  const services = createTestServices([]);
  const resolveSessionLink = vi.spyOn(services.api, "resolveSessionLink");
  const startup: Pick<StartupViewModel, "state" | "target"> = {
    state: Atom.make(() => ({
      kind: "error" as const,
      titleKey: "startup.errorTitle",
      body: "Startup failed.",
      details: null,
      action: "retry" as const,
    })),
    target: () => services,
  };
  const { notices, router } = await renderLinkedProject(services, "", startup, [
    { kind: "sessionLink", url: "kent://session/not-a-uuid" },
  ]);

  await waitFor(() => {
    expect(notices).toHaveLength(1);
  });
  expect(notices[0]?.tone).toBe("danger");
  expect(router.state.location.pathname).toBe("/projects/project-a");
  expect(resolveSessionLink).not.toHaveBeenCalled();
});

function chatReadRoutes(mainViewRoute: ReturnType<typeof subagentSessionReadFixture>["route"]) {
  return [
    worktreeBrowserFixtureRoute(),
    workspaceWorktreeBrowserFixtureRoute(),
    sessionSettingsSubscriptionRoute(),
    mainViewRoute,
  ] as const;
}

function configureChat(services: ReturnType<typeof createTestServices>): void {
  vi.spyOn(services.api.chat, "getSettings").mockResolvedValue(sessionSettingsRead());
  vi.spyOn(services.api.chat, "getDraft").mockResolvedValue({ input: "", protectedInput: null });
  vi.spyOn(services.api.chat, "persistDraft").mockResolvedValue();
  vi.spyOn(services.api.chat, "getTranscriptPage").mockResolvedValue(transcriptPage(null));
  vi.spyOn(services.api.chat, "listPendingWork").mockResolvedValue({ items: [] });
  vi.spyOn(services.api.chat, "getCommandCatalog").mockResolvedValue([]);
  vi.spyOn(services.api.chat, "subscribeTranscript").mockReturnValue(Stream.never);
}

async function renderLinkedProject(
  services: ReturnType<typeof createTestServices>,
  markdown: string,
  startup?: Pick<StartupViewModel, "state" | "target">,
  nativeNavigation: readonly NativeMainNavigation[] = [],
): Promise<Readonly<{ notices: StatusNotice[]; router: ReturnType<typeof createAppRouter> }>> {
  const notices: StatusNotice[] = [];
  const status = {
    push(notice: StatusNotice) {
      notices.push(notice);
    },
    dismiss: vi.fn(),
  };
  currentMarkdown = markdown;
  currentStartup = startup;
  const router = createAppRouter();
  router.update({
    history: createMemoryHistory({ initialEntries: ["/projects/project-a"] }),
  });
  vi.spyOn(services.nativeBridge.window, "mainNavigationRequests").mockReturnValue(
    nativeNavigation.length === 0 ? Stream.never : Stream.fromIterable(nativeNavigation),
  );
  render(
    <TestAppProviders services={services} skipAnimations>
      <StatusContext.Provider value={status}>
        <RouterProvider router={router} />
      </StatusContext.Provider>
    </TestAppProviders>,
  );
  await screen.findByTestId("project-a");
  return { notices, router };
}

function TestProjectDestination({ markdown }: Readonly<{ markdown: string }>) {
  return (
    <main data-testid="project-a">
      <StaticMarkdown value={markdown} />
    </main>
  );
}

function readyStartup(services: AppServices): Pick<StartupViewModel, "state" | "target"> {
  return {
    state: Atom.make(() => ({
      kind: "ready" as const,
      readiness: {
        globalConfigPath: null,
        ready: true,
        protocolVersion: services.protocolVersion,
        subagentRoles: [],
        causes: [],
      },
    })),
    target: () => services,
  };
}
