import { expect, it, mock, onTestFinished, vi } from "bun:test";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createMemoryHistory, Outlet, RouterProvider } from "@tanstack/react-router";
import * as Effect from "effect/Effect";
import * as Stream from "effect/Stream";
import type { NativeNotificationActivation } from "@app/native-bridge";
import { ChatPromptPresenceProvider, SessionChatCatalogReturnProvider, useSidebarShell } from "@/app-facade";
import { appI18n } from "@/i18n";
import {
  attentionSubscriptionRoute,
  sessionSettingsSubscriptionRoute,
  worktreeBrowserFixtureRoute,
} from "@/test-support/api";
import { createTestServices, TestAppProviders } from "@/test-support/app-services";
import { sessionSettingsRead } from "@/test-support/chat-destination";
import { question } from "@/test-support/chat-prompts";
import {
  deferred,
  hydration,
  mainViewRead,
  target,
  transcriptPage,
  transcriptSource,
  type ChatTranscriptHandler,
} from "@/test-support/chat-runtime";
import { ChatNotificationScope } from "./chatNotifications";
import { AttentionController } from "./AttentionController";
import { SidebarProvider } from "./sidebarProvider";
import { sidebarDestinationPolicy } from "./sidebarDestinationPolicy";

const actualRouteComponents = await import("./routeComponents");
await mock.module("./routeComponents", () => ({
  ...actualRouteComponents,
  RootRoute: () => (
    <SidebarProvider policy={sidebarDestinationPolicy}>
      <SessionChatCatalogReturnProvider>
        <ChatPromptPresenceProvider>
          <ChatNotificationScope>
            <AttentionController />
            <Outlet />
            <SidebarSurface />
          </ChatNotificationScope>
        </ChatPromptPresenceProvider>
      </SessionChatCatalogReturnProvider>
    </SidebarProvider>
  ),
}));
const { createAppRouter } = await import("./routes");

function SidebarSurface() {
  const { activeDestination } = useSidebarShell();
  if (activeDestination?.kind !== "worktree" || activeDestination.mode !== "overlay") return null;
  return <aside data-testid="worktree-overlay" />;
}

const activationCase = it.each(["batch", "focus_prompt", "latest"] as const);

activationCase("reveals a delivered New Chat on %s and retains both drafts", async (kind) => {
  onTestFinished(() => {
    vi.restoreAllMocks();
  });
  const services = createTestServices([
    attentionSubscriptionRoute(),
    sessionSettingsSubscriptionRoute(),
    worktreeBrowserFixtureRoute(),
  ]);
  const activation = deferred<NativeNotificationActivation>();
  vi.spyOn(services.nativeBridge.notifications, "activations").mockReturnValue(
    Stream.fromEffect(Effect.promise(async () => activation.promise)),
  );
  vi.spyOn(services.nativeBridge.window, "focusMain").mockResolvedValue();
  vi.spyOn(services.api.chat, "getSettings").mockResolvedValue(sessionSettingsRead());
  vi.spyOn(services.api.chat, "getDraft").mockResolvedValue({ input: "", protectedInput: null });
  vi.spyOn(services.api.chat, "persistDraft").mockResolvedValue();
  vi.spyOn(services.api.chat, "getMainView").mockResolvedValue(mainViewRead());
  vi.spyOn(services.api.chat, "getTranscriptPage").mockResolvedValue(transcriptPage(null));
  vi.spyOn(services.api.chat, "listPendingWork").mockResolvedValue({ items: [] });
  vi.spyOn(services.api.chat, "getCommandCatalog").mockResolvedValue([]);
  const transcript = deferred<ChatTranscriptHandler>();
  vi.spyOn(services.api.chat, "subscribeTranscript").mockImplementation(() =>
    transcriptSource((handler) => {
      transcript.resolve(handler);
      return { close: vi.fn() };
    }),
  );
  const answer = vi.spyOn(services.api.chat, "answerPromptBatch");
  const path = `/projects/${target.projectID}/chat`;
  const history = createMemoryHistory({ initialEntries: [path] });
  history.replace(path, {
    sessionChat: { projectID: target.projectID, catalogOrigin: null, deliveredSessionID: target.sessionID },
  });
  const router = createAppRouter();
  router.update({ history });
  render(
    <TestAppProviders services={services} skipAnimations>
      <RouterProvider router={router} />
    </TestAppProviders>,
  );

  const composer = await screen.findByRole("textbox");
  await waitFor(() => expect(composer).not.toHaveAttribute("readonly"));
  fireEvent.change(composer, { target: { value: "Unsent message" } });

  const uuid = "123e4567-e89b-42d3-a456-426614174009";
  const toolCallIDs = ["first", "second"];
  const pendingPrompts = toolCallIDs.map((id) => ({
    state: "pending" as const,
    prompt: question(id, {
      batch: { toolCallIDs, unmaterializedCount: 0 },
      questionBatchNotificationID: uuid,
    }),
  }));
  const handler = await transcript.promise;
  await act(async () => {
    handler.onEvent({
      sequence: 1,
      kind: "hydration",
      payload: { ...hydration(), PendingPrompts: pendingPrompts },
    });
  });
  const commentaryName = appI18n.t("task.commentary");
  fireEvent.change(await screen.findByRole("textbox", { name: commentaryName }), {
    target: { value: "Unsent commentary" },
  });
  fireEvent.click(screen.getByRole("button", { name: appI18n.t("chat.picker.next") }));
  const firstQuestion = appI18n.t("chat.picker.position", { current: 1, count: 2 });
  expect(screen.getByText(appI18n.t("chat.picker.position", { current: 2, count: 2 }))).toBeInTheDocument();
  fireEvent.click(await screen.findByRole("button", { name: "Workspace" }));
  expect(await screen.findByTestId("worktree-overlay")).toBeInTheDocument();
  const historyEntry = history.location;

  await act(async () => {
    activation.resolve({
      id: uuid,
      ...(kind === "batch" ? { questionBatchNotificationID: uuid } : {}),
      target: {
        kind: "session_prompt",
        ...target,
        action: kind === "batch" ? undefined : kind === "latest" ? { kind } : { kind, toolCallID: "first" },
      },
    });
  });

  await waitFor(() => {
    expect(screen.queryByTestId("worktree-overlay")).toBeNull();
  });
  if (kind === "latest") {
    expect(screen.getByText(appI18n.t("chat.picker.position", { current: 2, count: 2 }))).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: appI18n.t("chat.picker.next") }));
  }
  await screen.findByText(firstQuestion);
  expect(screen.getByRole("textbox", { name: commentaryName })).toHaveValue("Unsent commentary");
  expect(screen.getByDisplayValue("Unsent message")).toBe(composer);
  expect(history.location).toEqual(historyEntry);
  expect(answer).not.toHaveBeenCalled();
});
