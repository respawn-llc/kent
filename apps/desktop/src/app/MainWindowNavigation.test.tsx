import { createMemoryHistory, Outlet, RouterProvider } from "@tanstack/react-router";
import { afterEach, expect, it, mock, vi } from "bun:test";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import * as Atom from "effect/reactivity/Atom";
import * as Stream from "effect/Stream";

import {
  ChatPromptPresenceProvider,
  SessionChatCatalogReturnProvider,
  SidebarRootContext,
  SidebarShellContext,
  useAppServices,
  useSessionLinkAction,
  type AppServices,
} from "@/app-facade";
import { StatusContext } from "@/app-facade";
import type { StartupViewModel } from "@/features/startup";
import { sessionSettingsRead } from "@/test-support/chat-destination";
import {
  sessionLinkRpcOperationNames,
  sessionLinkWorkStartingOperationNames,
  subagentSessionReadFixture,
  sessionSettingsSubscriptionRoute,
  worktreeBrowserFixtureRoute,
  workspaceWorktreeBrowserFixtureRoute,
} from "@/test-support/api";
import { transcriptPage } from "@/test-support/chat-runtime";
import { TestAppProviders, createTestServices } from "@/test-support/app-services";
import { createTestSidebarController, createTestSidebarShell } from "@/test-support/sidebar";
import { StaticMarkdown } from "@/ui/markdown";
import type { StatusNotice } from "@/ui";
import { MainWindowNavigation } from "./MainWindowNavigation";

const sessionID = "123e4567-e89b-42d3-a456-426614174000";
const sidebarRoots = createTestSidebarController();
const sidebarShell = createTestSidebarShell();
let currentMarkdown = "";
let currentStartup: StartupViewModel | undefined;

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

it.each([`kent://session/${sessionID}`, `KENT://session/${sessionID}`, `KeNt://session/${sessionID}`])(
  "opens a dormant Subagent Session in another Project from Chat Markdown: %s",
  async (destination) => {
    const linkedSession = subagentSessionReadFixture(sessionID);
    const services = createTestServices(chatReadRoutes(linkedSession.route));
    configureChat(services);
    const resolveSessionLink = vi.spyOn(services.api, "resolveSessionLink").mockResolvedValue({
      kind: "resolved",
      projectID: "linked-project",
      sessionID,
    });
    const attachment = vi.spyOn(services.transport, "attachSession");
    const { router } = await renderLinkedProject(services, `[Open linked Session](${destination})`);

    fireEvent.click(screen.getByText("Open linked Session"));
    expect(await screen.findByTestId("chat-shell")).toBeInTheDocument();
    expect(linkedSession.hasMainViewRead(services.transport.attachedSessionCalls)).toBe(true);
    expect(router.state.location.pathname).toBe(`/projects/linked-project/sessions/${sessionID}`);
    expect(resolveSessionLink).toHaveBeenCalledWith(sessionID);
    expect(attachment).not.toHaveBeenCalled();
    const rpcOperations = sessionLinkRpcOperationNames(services.transport);
    const workStartingOperations = sessionLinkWorkStartingOperationNames();
    expect(rpcOperations.filter((operation) => workStartingOperations.includes(operation))).toEqual([]);
  },
);

it.each([`kent://project/${sessionID}`, "kent://session/not-a-uuid", `kent://session:bad/${sessionID}`])(
  "rejects a malformed Chat Markdown Session destination without attachment: %s",
  async (destination) => {
    const services = createTestServices([]);
    const resolveSessionLink = vi.spyOn(services.api, "resolveSessionLink");
    const attachment = vi.spyOn(services.transport, "attachSession");
    const { notices, router } = await renderLinkedProject(services, `[Open linked Session](${destination})`);

    fireEvent.click(screen.getByText("Open linked Session"));

    await waitFor(() => {
      expect(notices).toHaveLength(1);
    });
    expect(notices[0]?.tone).toBe("danger");
    expect(router.state.location.pathname).toBe("/projects/project-a");
    expect(resolveSessionLink).not.toHaveBeenCalled();
    expect(attachment).not.toHaveBeenCalled();
  },
);

it("reports malformed Session links while startup is unavailable", async () => {
  const services = createTestServices([]);
  const resolveSessionLink = vi.spyOn(services.api, "resolveSessionLink");
  const startup: StartupViewModel = {
    state: Atom.make(() => ({
      kind: "error" as const,
      titleKey: "startup.errorTitle",
      body: "Startup failed.",
      details: null,
    })),
    retry: vi.fn(),
  };
  const { notices, router } = await renderLinkedProject(
    services,
    "[Open linked Session](kent://session/not-a-uuid)",
    startup,
  );

  fireEvent.click(screen.getByText("Open linked Session"));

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
  startup?: StartupViewModel,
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
  vi.spyOn(services.nativeBridge.window, "mainNavigationRequests").mockReturnValue(Stream.never);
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
  const openSessionLink = useSessionLinkAction();
  return (
    <main data-testid="project-a">
      <StaticMarkdown onSessionLink={openSessionLink} value={markdown} />
    </main>
  );
}

function readyStartup(services: Pick<AppServices, "protocolVersion">): StartupViewModel {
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
    retry: vi.fn(),
  };
}
