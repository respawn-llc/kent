import { afterEach, expect, it, onTestFinished, vi } from "bun:test";
import { useAtomMount, useAtomSuspense } from "@effect/atom-react";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createMemoryHistory, createRootRoute, createRouter, RouterProvider } from "@tanstack/react-router";
import * as Effect from "effect/Effect";
import * as Stream from "effect/Stream";

import { pendingWorkItemIDFromProto, type ChatApi, type ChatTranscriptPage, type PendingPrompt } from "@/api";
import { removeBrowserStorage } from "@/app-facade";
import { appI18n } from "@/i18n";
import {
  createTestServices,
  startupRoutes,
  TestAppProviders,
  type TestAppServices,
} from "@/test-support/app-services";
import {
  attentionSubscriptionRoute,
  emitAttentionPending,
  emitSessionTurnEnd,
  sessionApprovalNotification,
  sessionQuestionNotification,
  sessionSettingsSubscriptionRoute,
  worktreeBrowserFixtureRoute,
  type FakeRoute,
} from "@/test-support/api";
import { catalog, opening, sessionSettingsRead, sessionWithPrompts } from "@/test-support/chat-destination";
import { globalAttentionPage, globalAttentionRoute } from "@/test-support/attention";
import { approval, question } from "@/test-support/chat-prompts";
import {
  deferred,
  hydration,
  mainViewRead,
  target,
  transcriptPage,
  transcriptSource,
  type ChatTranscriptHandler,
} from "@/test-support/chat-runtime";
import { createBrowserNativeBridge } from "@/test-support/native-bridge";
import { installVirtualizedScrollGeometry } from "@/test-support/resize-observer";
import { page, row } from "@/test-support/transcript-window";
import {
  createTauriNativeNotifications,
  nativeObservation,
  type NativeMainNavigation,
  type NativeNotificationActivation,
  type NativeNotificationBridge,
  type NativeNotificationTarget,
} from "@app/native-bridge";
import { renderAttentionViewModel, withBasicNotifications } from "./attentionViewModel.testFixtures";
import { AppRoot } from "./AppRoot";
import { AppProviders } from "./AppProviders";
import { createNativeDialogRoutes } from "./nativeDialogRoutes";
import { RootRoute } from "./routeComponents";

afterEach(() => {
  vi.restoreAllMocks();
  window.history.replaceState(null, "", "/");
});

type SentNotification = Readonly<{
  id: string;
  title: string;
  body?: string;
  target: NativeNotificationTarget;
}>;

type HostNotifications = Readonly<{
  bridge: NativeNotificationBridge;
  sent: SentNotification[];
  received: NativeNotificationActivation[];
  receiverCount(): number;
  activate(notification: SentNotification): Promise<void>;
}>;

// The fixture delivers to a registered listener. Pre-listener delivery is
// exercised in the native host with the controlled document-loading gate.
function hostNotifications(): HostNotifications {
  let receiver: ((activation: NativeNotificationActivation) => void) | null = null;
  let activeReceivers = 0;
  const sent: SentNotification[] = [];
  const received: NativeNotificationActivation[] = [];
  const bridge = createTauriNativeNotifications({
    platform: "macos",
    backend: {
      async isPermissionGranted() {
        return true;
      },
      async requestPermission() {
        return "granted" as const;
      },
      async send(notification: SentNotification) {
        sent.push(notification);
      },
      async onActivated(handler) {
        receiver = handler;
        activeReceivers += 1;
        return () => {
          if (receiver === handler) receiver = null;
          activeReceivers -= 1;
        };
      },
      async removeActive() {
        return undefined;
      },
    },
  });
  const activations = bridge.activations;
  vi.spyOn(bridge, "activations").mockImplementation((reportOverflow) =>
    activations(reportOverflow).pipe(
      Stream.tap((activation) =>
        Effect.sync(() => {
          received.push(activation);
        }),
      ),
    ),
  );
  return {
    bridge,
    sent,
    received,
    receiverCount: () => activeReceivers,
    async activate(notification) {
      await waitFor(() => {
        expect(activeReceivers).toBe(1);
      });
      if (receiver === null) throw new Error("Activation listener is not registered.");
      const before = received.length;
      receiver({ id: notification.id, target: notification.target });
      await waitFor(() => {
        expect(received).toHaveLength(before + 1);
        expect(received[before]?.id).toBe(notification.id);
      });
    },
  };
}

async function captureNativeNotification(
  notifications: HostNotifications,
  pending: Parameters<typeof emitAttentionPending>[1],
): Promise<SentNotification> {
  const bridge = withBasicNotifications(
    createBrowserNativeBridge({ platform: "macos" }),
    notifications.bridge,
  );
  const services = createTestServices([attentionSubscriptionRoute()], bridge);
  const sentCount = notifications.sent.length;
  const { view } = renderAttentionViewModel(
    TestAppProviders,
    { services, inputs: () => ({ focused: false, picker: null, delivery: "native" }) },
    (model) => {
      useAtomMount(model.surfaces);
      useAtomSuspense(model.deliver);
      useAtomSuspense(model.inbox);
      return null;
    },
  );
  try {
    await waitFor(() => {
      expect(services.transport.descriptorSubscriptionStarts).toHaveLength(1);
    });
    await act(async () => {
      emitAttentionPending(services.transport, pending);
    });
    await waitFor(() => {
      expect(notifications.sent).toHaveLength(sentCount + 1);
    });
  } finally {
    view.unmount();
  }
  const delivered = notifications.sent[sentCount];
  if (delivered === undefined) throw new Error("Expected the host to receive a notification.");
  return delivered;
}

function heldReadinessRoutes(
  startup: Readonly<{ release: Promise<undefined>; onRequest(): void }>,
): readonly FakeRoute[] {
  return startupRoutes.map((route) => {
    if ("subscriptionDescriptor" in route) return route;
    const result = route.result;
    if (result === undefined) throw new Error("Startup fixture has no unary result.");
    return {
      descriptor: route.descriptor,
      resultFactory: async () => {
        startup.onRequest();
        await startup.release;
        return result;
      },
    };
  });
}

function renderChat(
  notifications: NativeNotificationBridge,
  {
    pages = [transcriptPage(null)],
    readTranscriptPage,
    startup = startupRoutes,
    mainPath,
    isolatedPopOutSessionID,
    transcriptPrompts,
    configure,
  }: Readonly<{
    pages?: readonly ChatTranscriptPage[];
    readTranscriptPage?: ChatApi["getTranscriptPage"];
    startup?: readonly FakeRoute[];
    mainPath?: string;
    isolatedPopOutSessionID?: string;
    transcriptPrompts?: (sessionID: string) => readonly PendingPrompt[] | null;
    configure?(services: TestAppServices): void;
  }> = {},
) {
  const bridge = withBasicNotifications(createBrowserNativeBridge({ platform: "macos" }), notifications);
  if (mainPath !== undefined) {
    vi.spyOn(bridge.window, "isFocused").mockResolvedValue(false);
    vi.spyOn(bridge.window, "focusMain").mockResolvedValue(undefined);
  }
  const testServices = createTestServices(
    [
      ...startup,
      worktreeBrowserFixtureRoute(),
      sessionSettingsSubscriptionRoute(),
      ...(mainPath === undefined ? [] : [globalAttentionRoute(() => globalAttentionPage([]))]),
    ],
    bridge,
  );
  const base = testServices.initialSettings;
  const initialSettings = { ...base, saved: { ...base.saved, reducedMotion: true } };
  vi.spyOn(bridge.settings, "read").mockResolvedValue(initialSettings);
  const services = { ...testServices, initialSettings };
  vi.spyOn(services.api.chat, "getSettings").mockImplementation(async (selected) => {
    if (selected.kind === "new_chat") return catalog;
    const settings = sessionSettingsRead();
    return { ...settings, session: { ...settings.session, sessionID: selected.sessionID } };
  });
  vi.spyOn(services.api.chat, "getCommandCatalog").mockResolvedValue([]);
  vi.spyOn(services.api.chat, "getDraft").mockResolvedValue({ input: "", protectedInput: null });
  vi.spyOn(services.api.chat, "persistDraft").mockResolvedValue();
  vi.spyOn(services.api.chat, "getMainView").mockImplementation(async ({ sessionID }) => {
    const read = mainViewRead();
    return { ...read, mainView: { ...read.mainView, sessionID } };
  });
  const pageQueue = [...pages];
  const pageRead = vi.spyOn(services.api.chat, "getTranscriptPage").mockImplementation(
    readTranscriptPage ??
      (async () => {
        const page = pageQueue.shift();
        if (page === undefined) throw new Error("Unexpected transcript page request.");
        return page;
      }),
  );
  const answer = vi.spyOn(services.api.chat, "answerPromptBatch").mockResolvedValue({ results: [] });
  vi.spyOn(services.api.chat, "listPendingWork").mockResolvedValue({ items: [] });
  const handlers: ChatTranscriptHandler[] = [];
  vi.spyOn(services.api.chat, "subscribeTranscript").mockImplementation(({ sessionID }) =>
    transcriptSource((handler) => {
      handlers.push(handler);
      const prompts = transcriptPrompts?.(sessionID) ?? null;
      if (prompts !== null) handler.onEvent(promptHydration(prompts, sessionID));
      return { close: vi.fn() };
    }),
  );
  configure?.(services);
  const view = renderChatWindow(services, mainPath, isolatedPopOutSessionID);
  return { ...view, services, handlers, pageRead, answer };
}

function renderChatWindow(
  services: TestAppServices,
  mainPath: string | undefined,
  isolatedPopOutSessionID: string | undefined,
) {
  const popOutPath = `/native-dialog/chat?projectID=${target.projectID}&sessionID=${isolatedPopOutSessionID ?? target.sessionID}`;
  if (isolatedPopOutSessionID === undefined) {
    removeBrowserStorage("local", "desktop.lastProjectRoute");
    removeBrowserStorage("session", "desktop.routeRestoreChecked");
    window.history.replaceState(null, "", mainPath ?? popOutPath);
  }
  if (mainPath !== undefined) {
    return render(<AppRoot services={services} />);
  }
  // RootRoute reads the document URL, which belongs to main in the two-window fixture.
  const root = createRootRoute(isolatedPopOutSessionID === undefined ? { component: RootRoute } : {});
  const router = createRouter({
    ...(isolatedPopOutSessionID === undefined
      ? {}
      : { history: createMemoryHistory({ initialEntries: [popOutPath] }) }),
    routeTree: root.addChildren(createNativeDialogRoutes(root)),
  });
  return render(
    <AppProviders services={services}>
      <RouterProvider router={router} />
    </AppProviders>,
  );
}

const batch = { toolCallIDs: ["Q1", "Q2"], unmaterializedCount: 0 };
const twoQuestions: readonly PendingPrompt[] = [
  question("Q1", { question: "Q1 choose?", suggestions: ["Q1 one", "Q1 two"], batch }),
  question("Q2", { question: "Q2 choose?", suggestions: ["Q2 one", "Q2 two"], batch }),
];

function promptHydration(prompts: readonly PendingPrompt[], sessionID = target.sessionID) {
  const base = hydration();
  return {
    sequence: 1,
    kind: "hydration",
    payload: {
      ...base,
      SessionIdentity: { ...base.SessionIdentity, SessionID: sessionID },
      PendingPrompts: prompts.map((prompt) => ({ state: "pending" as const, prompt })),
    },
  } as const;
}

async function hydratePrompts(handlers: readonly ChatTranscriptHandler[], prompts: readonly PendingPrompt[]) {
  await act(async () => {
    handlers[0]?.onEvent(promptHydration(prompts));
  });
}

async function mountChat(notifications: HostNotifications, options?: Parameters<typeof renderChat>[1]) {
  const view = renderChat(notifications.bridge, options);
  onTestFinished(() => {
    view.unmount();
  });
  await waitFor(() => {
    expect(view.handlers).toHaveLength(1);
  });
  return view;
}

async function questionCard(notifications: HostNotifications, toolCallID: string, address = target) {
  return captureNativeNotification(
    notifications,
    sessionQuestionNotification({ uuid: toolCallID, ...address, revision: 1n }),
  );
}

async function submitDeliveringSession(
  view: ReturnType<typeof renderChat>,
  input: string,
  sessionID: string,
) {
  const steer = vi.spyOn(view.services.api.chat, "steer").mockResolvedValueOnce({
    sessionID,
    outcome: {
      kind: "accepted",
      disposition: "started_turn",
      queueItemID: pendingWorkItemIDFromProto("99999999-9999-4999-8999-999999999999"),
      diagnostic: null,
    },
  });
  const user = userEvent.setup({ delay: null });
  await user.click(await screen.findByRole("textbox"));
  await user.paste(input);
  const send = () => screen.getByRole<HTMLButtonElement>("button", { name: appI18n.t("chatComposer.send") });
  await waitFor(() => {
    expect(send().disabled).toBe(false);
  });
  await user.click(send());
  return steer;
}

async function fillQuestionDrafts() {
  const user = userEvent.setup({ delay: null });
  expect(await screen.findByText("Q1 choose?")).toBeInTheDocument();
  await user.type(screen.getByRole("textbox", { name: appI18n.t("task.commentary") }), "first draft");
  await user.click(screen.getByRole("button", { name: appI18n.t("chat.picker.next") }));
  expect(await screen.findByText("Q2 choose?")).toBeInTheDocument();
  await user.type(screen.getByRole("textbox", { name: appI18n.t("task.commentary") }), "second draft");
}

async function expectQuestionDraftsAfterSelectingFirst() {
  expect(await screen.findByText("Q1 choose?")).toBeInTheDocument();
  expect(screen.getByDisplayValue("first draft")).toBeInTheDocument();
  await userEvent
    .setup({ delay: null })
    .click(screen.getByRole("button", { name: appI18n.t("chat.picker.next") }));
  expect(await screen.findByText("Q2 choose?")).toBeInTheDocument();
  expect(screen.getByDisplayValue("second draft")).toBeInTheDocument();
}

const sessionPath = `/projects/${target.projectID}/sessions/${target.sessionID}`;
const movedSession = { ...target, projectID: "project-2" };

async function compactionCard(notifications: HostNotifications): Promise<SentNotification> {
  const sender = sessionWithPrompts((services) => {
    const bridge = withBasicNotifications(
      createBrowserNativeBridge({ platform: "macos" }),
      notifications.bridge,
    );
    vi.spyOn(bridge.window, "isFocused").mockResolvedValue(false);
    Object.assign(services, { nativeBridge: bridge });
  });
  await waitFor(() => {
    expect(sender.handlers).toHaveLength(1);
  });
  const base = hydration();
  await act(async () => {
    sender.handlers[0]?.onEvent({
      sequence: 1,
      kind: "hydration",
      payload: {
        ...base,
        SessionStatus: { ...base.SessionStatus, CompactionCount: 2 },
        RuntimeReadModelUpdate: {
          ...base.RuntimeReadModelUpdate,
          Activity: {
            ...base.RuntimeReadModelUpdate.Activity,
            ActiveStep: { StepID: "compact-step", ActiveKind: "compaction" },
          },
        },
      },
    });
  });
  await act(async () => {
    sender.handlers[0]?.onEvent({
      sequence: 2,
      kind: "compaction_status",
      payload: { StepID: "compact-step", Mode: "manual", State: "completed", Count: 3 },
    });
  });
  await waitFor(() => {
    expect(sender.handlers.length).toBeGreaterThan(1);
  });
  const reconnected = sender.handlers.at(-1);
  await act(async () => {
    reconnected?.onOpen?.();
    reconnected?.onEvent({
      sequence: 1,
      kind: "hydration",
      payload: {
        ...base,
        SessionStatus: { ...base.SessionStatus, CompactionCount: 3 },
        RuntimeReadModelUpdate: {
          Version: { Epoch: "epoch-1", Generation: 1, Sequence: 3 },
          Activity: { ...base.RuntimeReadModelUpdate.Activity, State: "registered_idle", ActiveStep: null },
        },
        TailSegment: { Entries: [row(1)], OlderCursor: null, HasMoreAbove: false },
      },
    });
  });
  try {
    await waitFor(() => {
      expect(notifications.sent.length).toBeGreaterThan(0);
    });
  } finally {
    sender.unmount();
  }
  const delivered = notifications.sent.at(-1);
  if (delivered === undefined) throw new Error("Expected a compaction notification.");
  return delivered;
}

it("registers one notification receiver for the life of the chat WebView", async () => {
  const notifications = hostNotifications();
  const view = await mountChat(notifications);
  await waitFor(() => {
    expect(notifications.receiverCount()).toBe(1);
  });
  view.unmount();
  await waitFor(() => {
    expect(notifications.receiverCount()).toBe(0);
  });
});

it.each([
  { scenario: "selects Q1 after held startup and chat hydration without a click", click: false, current: 1 },
  { scenario: "holds a delivered Q2 click through startup and chat hydration", click: true, current: 2 },
])("$scenario", async ({ click, current }) => {
  const notifications = hostNotifications();
  const card = await questionCard(notifications, "Q2");
  const requested = deferred<undefined>();
  const release = deferred<undefined>();
  const view = renderChat(notifications.bridge, {
    startup: heldReadinessRoutes({
      release: release.promise,
      onRequest: () => {
        requested.resolve(undefined);
      },
    }),
  });
  onTestFinished(() => {
    view.unmount();
    release.resolve(undefined);
  });
  await requested.promise;
  expect(view.handlers).toHaveLength(0);
  if (click) {
    await act(async () => {
      await notifications.activate(card);
    });
    expect(view.handlers).toHaveLength(0);
  }
  await act(async () => {
    release.resolve(undefined);
  });
  await waitFor(() => {
    expect(view.handlers).toHaveLength(1);
  });
  await hydratePrompts(view.handlers, twoQuestions);
  expect(await screen.findByRole("radio", { name: `Q${String(current)} one` })).toBeInTheDocument();
  expect(
    screen.queryByRole("radio", { name: `Q${String(current === 1 ? 2 : 1)} one` }),
  ).not.toBeInTheDocument();
  expect(screen.getByText(appI18n.t("chat.picker.position", { current, count: 2 }))).toBeInTheDocument();
  expect(screen.queryByTestId("error-state")).not.toBeInTheDocument();
});

it("opens the addressed question from the main window Inbox and applies it after chat hydration", async () => {
  const notifications = hostNotifications();
  const view = renderChat(notifications.bridge, { mainPath: "/" });
  onTestFinished(() => {
    view.unmount();
  });
  await waitFor(() => {
    expect(screen.getByTestId("home-route-root")).toBeInTheDocument();
    expect(notifications.receiverCount()).toBe(1);
  });
  await act(async () => {
    emitAttentionPending(
      view.services.transport,
      sessionQuestionNotification({ uuid: "Q2", ...target, revision: 1n }),
    );
  });
  await waitFor(() => {
    expect(notifications.sent).toHaveLength(1);
  });
  const clicked = notifications.sent[0];
  if (clicked === undefined) throw new Error("Missing native card.");
  await act(async () => {
    await notifications.activate(clicked);
  });
  await waitFor(() => {
    expect(view.handlers).toHaveLength(1);
  });
  await hydratePrompts(view.handlers, twoQuestions);
  expect(await screen.findByText("Q2 choose?")).toBeInTheDocument();
  expect(screen.getByText(appI18n.t("chat.picker.position", { current: 2, count: 2 }))).toBeInTheDocument();
  expect(view.answer).not.toHaveBeenCalled();
});

it("selects the addressed question in an already open main-window Session", async () => {
  const notifications = hostNotifications();
  const view = renderChat(notifications.bridge, {
    mainPath: `/projects/${target.projectID}/sessions/${target.sessionID}`,
  });
  onTestFinished(() => {
    view.unmount();
  });
  await waitFor(() => {
    expect(view.handlers).toHaveLength(1);
    expect(notifications.receiverCount()).toBe(1);
  });
  await hydratePrompts(view.handlers, twoQuestions);
  expect(await screen.findByText("Q1 choose?")).toBeInTheDocument();
  const user = userEvent.setup({ delay: null });
  await user.click(screen.getByRole("button", { name: appI18n.t("chat.picker.next") }));
  expect(await screen.findByText("Q2 choose?")).toBeInTheDocument();
  await act(async () => {
    emitAttentionPending(
      view.services.transport,
      sessionQuestionNotification({ uuid: "Q1", ...target, revision: 1n }),
    );
  });
  await waitFor(() => {
    expect(notifications.sent).toHaveLength(1);
  });
  const clicked = notifications.sent[0];
  if (clicked === undefined) throw new Error("Missing native card.");
  await act(async () => {
    await notifications.activate(clicked);
  });
  expect(await screen.findByText("Q1 choose?")).toBeInTheDocument();
  expect(screen.getByText(appI18n.t("chat.picker.position", { current: 1, count: 2 }))).toBeInTheDocument();
  expect(view.answer).not.toHaveBeenCalled();
});

it("keeps the delivered New Chat Session and both question drafts when its card is clicked", async () => {
  const notifications = hostNotifications();
  const newChatPath = `/projects/${target.projectID}/chat`;
  const view = renderChat(notifications.bridge, {
    mainPath: newChatPath,
    pages: [transcriptPage(null), transcriptPage(null)],
    transcriptPrompts: (sessionID) => (sessionID === target.sessionID ? twoQuestions : null),
  });
  onTestFinished(view.unmount);
  vi.spyOn(view.services.api, "listWorkspaces").mockResolvedValue({
    projectID: target.projectID,
    offset: 0,
    workspaces: [opening.workspace],
    nextOffset: null,
  });
  const send = await submitDeliveringSession(view, "Start a Session", target.sessionID);
  expect(send.mock.calls[0]?.slice(0, 2)).toEqual([
    expect.objectContaining({ kind: "new_chat", projectID: target.projectID }),
    { kind: "text", text: "Start a Session" },
  ]);
  await waitFor(() => {
    expect(view.handlers).toHaveLength(1);
  });
  expect(window.location.pathname).toBe(newChatPath);
  await fillQuestionDrafts();
  const clicked = await questionCard(notifications, "Q1");
  await act(async () => {
    await notifications.activate(clicked);
  });
  await expectQuestionDraftsAfterSelectingFirst();
  expect(window.location.pathname).toBe(newChatPath);
  expect(view.answer).not.toHaveBeenCalled();
});

it.each([
  { origin: "the parent Session opened from the catalog", sameSession: true },
  { origin: "a different Session", sameSession: false },
])("opens Parent Chat from a pop-out while main shows $origin", async ({ sameSession }) => {
  const parentName = "Catalog parent";
  const childID = "22222222-2222-4222-8222-222222222222";
  const childPath = `/projects/${target.projectID}/sessions/${childID}`;
  const readTranscriptPage: ChatApi["getTranscriptPage"] = async ({ sessionID }) => ({
    ...transcriptPage(null),
    sessionID,
    entries: sessionID === childID ? [row(22)] : [],
  });
  const receiver = deferred<(destination: NativeMainNavigation) => void>();
  const releaseFocus = deferred<undefined>();
  const view = renderChat(hostNotifications().bridge, {
    mainPath: sameSession ? `/?projectId=${target.projectID}` : childPath,
    readTranscriptPage,
    transcriptPrompts: (sessionID) => (sessionID === target.sessionID ? twoQuestions : null),
    configure({ api, nativeBridge }) {
      vi.spyOn(nativeBridge.window, "mainNavigationRequests").mockImplementation((reportOverflow) =>
        nativeObservation<NativeMainNavigation>(async (emit) => {
          receiver.resolve(emit);
          return () => undefined;
        }, reportOverflow),
      );
      vi.spyOn(nativeBridge.window, "focusMain").mockReturnValue(releaseFocus.promise);
      vi.spyOn(api, "getProjectEdit").mockResolvedValue({
        projectID: target.projectID,
        displayName: "Kent",
        projectKey: "KNT",
      });
      vi.spyOn(api, "listSessionPage").mockImplementation(async (projectID, category, offset) => ({
        projectID,
        category,
        offset,
        nextOffset: null,
        sessions: [
          {
            id: target.sessionID,
            category,
            name: parentName,
            shortID: null,
            firstPromptPreview: null,
            updatedAt: 1,
          },
        ],
      }));
    },
  });
  onTestFinished(() => {
    view.unmount();
    releaseFocus.resolve(undefined);
  });
  const mainWindow = within(view.container);
  const user = userEvent.setup({ delay: null });
  if (sameSession) {
    await user.click(await mainWindow.findByRole("tab", { name: appI18n.t("home.prototype.sessions") }));
    await user.click(await mainWindow.findByRole("button", { name: parentName }));
    await fillQuestionDrafts();
    expect(mainWindow.getByDisplayValue("second draft")).toBeInTheDocument();
  } else {
    expect(await mainWindow.findByText("Message 22")).toBeInTheDocument();
  }
  const { container: childContainer, unmount: unmountChild } = renderChat(hostNotifications().bridge, {
    isolatedPopOutSessionID: childID,
    readTranscriptPage,
    configure({ api, nativeBridge }) {
      const settings = sessionSettingsRead();
      vi.spyOn(api.chat, "getSettings").mockResolvedValue({
        ...settings,
        session: { ...settings.session, sessionID: childID, previousSessionID: target.sessionID },
      });
      vi.spyOn(nativeBridge.window, "requestMainNavigation").mockImplementation(async (destination) => {
        const emit = await receiver.promise;
        emit(destination);
      });
    },
  });
  onTestFinished(unmountChild);
  const childWindow = within(childContainer);
  expect(await childWindow.findByText("Message 22")).toBeInTheDocument();
  await user.hover(childWindow.getByRole("button", { name: appI18n.t("chatSettings.open") }));
  await user.click(await screen.findByRole("button", { name: appI18n.t("chatSettings.toParentChat") }));
  await waitFor(() => {
    expect(view.services.nativeBridge.window.focusMain).toHaveBeenCalledTimes(1);
  });
  await act(async () => {
    releaseFocus.resolve(undefined);
  });

  expect(window.location.pathname).toBe(sessionPath);
  if (sameSession) {
    expect(mainWindow.getByRole("textbox", { name: appI18n.t("task.commentary") })).toHaveValue(
      "second draft",
    );
    expect(mainWindow.getByText("Q2 choose?")).toBeInTheDocument();
    await user.click(mainWindow.getByRole("button", { name: appI18n.t("chat.picker.previous") }));
    await expectQuestionDraftsAfterSelectingFirst();
  } else {
    expect(await mainWindow.findByText("Q1 choose?")).toBeInTheDocument();
  }
  expect(mainWindow.queryByText("Message 22")).not.toBeInTheDocument();
  expect(view.answer).not.toHaveBeenCalled();
});

it("opens the parent and focuses its addressed question while a delivered child is displayed", async () => {
  const notifications = hostNotifications();
  const childID = "22222222-2222-4222-8222-222222222222";
  const parentPage = { ...transcriptPage(null), entries: [row(11)] };
  let parentPrompts: readonly PendingPrompt[] | null = null;
  const view = renderChat(notifications.bridge, {
    mainPath: sessionPath,
    pages: [parentPage, { ...transcriptPage(null), sessionID: childID, entries: [row(22)] }, parentPage],
    transcriptPrompts: (sessionID) => (sessionID === target.sessionID ? parentPrompts : null),
  });
  onTestFinished(view.unmount);
  expect(await screen.findByText("Message 11")).toBeInTheDocument();
  const send = await submitDeliveringSession(view, "/review check changes", childID);
  expect(send.mock.calls[0]?.slice(0, 2)).toEqual([
    { kind: "session", ...target },
    expect.objectContaining({ kind: "command", catalogIdentity: "prompt:review" }),
  ]);
  expect(await screen.findByText("Message 22")).toBeInTheDocument();
  expect(window.location.pathname).toBe(sessionPath);
  parentPrompts = twoQuestions;
  const clicked = await questionCard(notifications, "Q2");
  await act(async () => {
    await notifications.activate(clicked);
  });
  expect(await screen.findByText("Q2 choose?")).toBeInTheDocument();
  expect(screen.queryByText("Message 22")).not.toBeInTheDocument();
  expect(view.answer).not.toHaveBeenCalled();
});

it("focuses a question in the open Session after its card reports a different Project", async () => {
  const notifications = hostNotifications();
  const view = renderChat(notifications.bridge, {
    mainPath: sessionPath,
    pages: [transcriptPage(null), transcriptPage(null)],
    transcriptPrompts: (sessionID) => (sessionID === target.sessionID ? twoQuestions : null),
  });
  onTestFinished(view.unmount);
  await waitFor(() => {
    expect(view.handlers).toHaveLength(1);
  });
  expect(await screen.findByText("Q1 choose?")).toBeInTheDocument();
  const clicked = await questionCard(notifications, "Q2", movedSession);
  expect(clicked.target).toMatchObject(movedSession);
  await act(async () => {
    await notifications.activate(clicked);
  });
  expect(await screen.findByText("Q2 choose?")).toBeInTheDocument();
  expect(window.location.pathname).toBe(sessionPath);
  expect(view.answer).not.toHaveBeenCalled();
});

it.each([
  { kind: "Question", toolCallID: "Q2", card: sessionQuestionNotification, visible: "Q2 choose?" },
  { kind: "Approval", toolCallID: "A2", card: sessionApprovalNotification, visible: "Allow second?" },
])("sends and applies the exact $kind ToolCallID", async ({ toolCallID, card, visible }) => {
  const notifications = hostNotifications();
  const view = renderChat(notifications.bridge, {
    mainPath: `/projects/${target.projectID}/sessions/${target.sessionID}`,
  });
  onTestFinished(() => {
    view.unmount();
  });
  await waitFor(() => {
    expect(view.handlers).toHaveLength(1);
    expect(notifications.receiverCount()).toBe(1);
  });
  await hydratePrompts(view.handlers, [
    ...twoQuestions,
    { ...approval("A1"), question: "Allow first?" },
    { ...approval("A2"), question: "Allow second?" },
  ]);
  expect(await screen.findByText("Q1 choose?")).toBeInTheDocument();
  await act(async () => {
    emitAttentionPending(view.services.transport, card({ uuid: toolCallID, ...target, revision: 1n }));
  });
  await waitFor(() => {
    expect(notifications.sent).toHaveLength(1);
  });
  const clicked = notifications.sent[0];
  if (clicked === undefined) throw new Error("Expected a card from the native sender.");
  expect(clicked.target).toMatchObject({
    kind: "session_prompt",
    ...target,
    action: { kind: "focus_prompt", toolCallID },
  });
  await act(async () => {
    await notifications.activate(clicked);
  });
  expect(notifications.received[0]?.target).toMatchObject({
    kind: "session_prompt",
    ...target,
    action: { kind: "focus_prompt", toolCallID },
  });
  expect(await screen.findByText(visible)).toBeInTheDocument();
  expect(view.answer).not.toHaveBeenCalled();
});

it.each([
  { project: "the pop-out's Project", address: target },
  { project: "the Session's new Project", address: movedSession },
])("selects the pop-out question and keeps both drafts for a card from $project", async ({ address }) => {
  const notifications = hostNotifications();
  const view = await mountChat(notifications);
  await hydratePrompts(view.handlers, twoQuestions);
  await fillQuestionDrafts();
  const clicked = await questionCard(notifications, "Q1", address);
  expect(clicked.target).toMatchObject(address);
  await act(async () => {
    await notifications.activate(clicked);
  });
  await expectQuestionDraftsAfterSelectingFirst();
  expect(view.answer).not.toHaveBeenCalled();
});

it("selects the clicked approval by ToolCallID inside a mixed batch", async () => {
  const notifications = hostNotifications();
  const view = await mountChat(notifications);
  const firstApproval = { ...approval("A1"), question: "Allow first?" };
  const secondApproval = { ...approval("A2"), question: "Allow second?" };
  await hydratePrompts(view.handlers, [...twoQuestions, firstApproval, secondApproval]);
  expect(await screen.findByText("Q1 choose?")).toBeInTheDocument();
  const clicked = await captureNativeNotification(
    notifications,
    sessionApprovalNotification({
      uuid: "A2",
      projectID: target.projectID,
      sessionID: target.sessionID,
      revision: 1n,
    }),
  );
  await act(async () => {
    await notifications.activate(clicked);
  });
  expect(await screen.findByText("Allow second?")).toBeInTheDocument();
  expect(screen.queryByText("Allow first?")).not.toBeInTheDocument();
  expect(view.answer).not.toHaveBeenCalled();
});

it("keeps the current question when the clicked question resolved before delivery", async () => {
  const notifications = hostNotifications();
  const view = await mountChat(notifications);
  await hydratePrompts(view.handlers, twoQuestions);
  const user = userEvent.setup({ delay: null });
  await user.click(await screen.findByRole("button", { name: appI18n.t("chat.picker.next") }));
  await user.type(screen.getByRole("textbox", { name: appI18n.t("task.commentary") }), "second draft");
  const clicked = await questionCard(notifications, "Q1");
  await act(async () => {
    view.handlers[0]?.onEvent({
      sequence: 2,
      kind: "prompt",
      payload: { state: "resolved", toolCallID: "Q1" },
    });
  });
  await waitFor(() => {
    expect(screen.queryByText("Q1 choose?")).not.toBeInTheDocument();
  });
  await act(async () => {
    await notifications.activate(clicked);
  });
  expect(await screen.findByText("Q2 choose?")).toBeInTheDocument();
  expect(screen.getByDisplayValue("second draft")).toBeInTheDocument();
  expect(screen.queryByText("Q1 choose?")).not.toBeInTheDocument();
  expect(view.answer).not.toHaveBeenCalled();
});

it("shows an empty picker when every question resolved before the click arrives", async () => {
  const notifications = hostNotifications();
  const view = await mountChat(notifications);
  await hydratePrompts(view.handlers, twoQuestions);
  expect(await screen.findByText("Q1 choose?")).toBeInTheDocument();
  const clicked = await questionCard(notifications, "Q1");
  await act(async () => {
    view.handlers[0]?.onEvent({
      sequence: 2,
      kind: "prompt",
      payload: { state: "resolved", toolCallID: "Q1" },
    });
    view.handlers[0]?.onEvent({
      sequence: 3,
      kind: "prompt",
      payload: { state: "resolved", toolCallID: "Q2" },
    });
  });
  await waitFor(() => {
    expect(screen.queryByRole("radiogroup")).not.toBeInTheDocument();
  });
  await act(async () => {
    await notifications.activate(clicked);
  });
  await waitFor(() => {
    expect(screen.queryByRole("radiogroup")).not.toBeInTheDocument();
  });
  expect(view.answer).not.toHaveBeenCalled();
});

it.each([
  { input: "jump button", kind: "jump" },
  { input: "compaction card", kind: "compaction" },
  { input: "turn-end card with the Session's new Project", kind: "moved" },
])("loads the newest segment on bounded history via the $input", async ({ kind }) => {
  const notifications = hostNotifications();
  let card = kind === "compaction" ? await compactionCard(notifications) : null;
  const geometry = installVirtualizedScrollGeometry(600);
  onTestFinished(geometry.restore);
  const historyPage = (start: number, older: number | null, newer: number | null): ChatTranscriptPage => ({
    ...page(
      Array.from({ length: 100 }, (_, index) => row(start + index)),
      older,
      newer,
    ),
    sessionID: target.sessionID,
  });
  const initial = historyPage(301, 300, null);
  const middle = historyPage(201, 200, 300);
  const oldest = historyPage(101, null, 200);
  const latest = { ...transcriptPage(null), entries: [row(900)] };
  const background = deferred<undefined>();
  let actionStarted = false;
  const readTranscriptPage: ChatApi["getTranscriptPage"] = async (_selected, cursor) => {
    if (cursor === undefined) return actionStarted ? latest : initial;
    if (cursor.direction === "older") {
      if (cursor.value === 300) return middle;
      if (cursor.value === 200) return oldest;
    } else {
      // Keep the older window rendered when virtualization prefetches forward.
      if (cursor.value === 300 || cursor.value === 200) {
        await background.promise;
        return cursor.value === 300 ? initial : middle;
      }
    }
    throw new Error("Unexpected transcript page cursor.");
  };
  const view = await mountChat(notifications, {
    readTranscriptPage,
    ...(kind === "moved" ? { mainPath: sessionPath } : {}),
  });
  onTestFinished(() => {
    background.resolve(undefined);
  });
  expect(await screen.findByText("Message 400")).toBeInTheDocument();
  const list = screen.getByRole("list");
  list.scrollTop = 0;
  fireEvent.scroll(list);
  await waitFor(() => {
    expect(view.pageRead.mock.calls.filter(([, cursor]) => cursor?.direction !== "newer")).toEqual([
      [target],
      [target, { direction: "older", value: 300 }],
      [target, { direction: "older", value: 200 }],
    ]);
  });
  list.scrollTop = 0;
  fireEvent.scroll(list);
  await waitFor(() => {
    expect(screen.getByText("Message 101")).toBeInTheDocument();
    expect(screen.queryByText("Message 400")).not.toBeInTheDocument();
  });
  expect(screen.queryByTestId("error-state")).not.toBeInTheDocument();
  if (kind === "moved") {
    await waitFor(() => {
      expect(notifications.receiverCount()).toBe(1);
    });
    await act(async () => {
      emitSessionTurnEnd(view.services.transport, { ...movedSession, sessionName: "Moved Session" });
    });
    await waitFor(() => {
      expect(notifications.sent).toHaveLength(1);
    });
    const clicked = notifications.sent[0];
    if (clicked === undefined) throw new Error("Missing turn-end card.");
    expect(clicked.target).toMatchObject({ ...movedSession, action: { kind: "latest" } });
    card = clicked;
  }
  const readsBeforeAction = view.pageRead.mock.calls.length;
  actionStarted = true;
  if (card === null) {
    const jump = screen.getByRole("button", { name: appI18n.t("chat.tail.jump") });
    await userEvent.setup({ delay: null }).click(jump);
  } else {
    const clicked = card;
    await act(async () => {
      await notifications.activate(clicked);
    });
  }
  if (kind === "moved") expect(window.location.pathname).toBe(sessionPath);
  await waitFor(() => {
    expect(view.pageRead.mock.calls.slice(readsBeforeAction)).toContainEqual([target]);
  });
  expect(await screen.findByText("Message 900")).toBeInTheDocument();
  if (kind === "moved") expect(window.location.pathname).toBe(sessionPath);
});

it.each(["jump button", "compaction card"] as const)(
  "returns the pop-out viewport to its loaded tail via the %s",
  async (input) => {
    const notifications = hostNotifications();
    const card = input === "compaction card" ? await compactionCard(notifications) : null;
    const geometry = installVirtualizedScrollGeometry(600, { settleSmoothScroll: true });
    onTestFinished(geometry.restore);
    const tailRows = Array.from({ length: 60 }, (_, index) => row(index + 1));
    const view = await mountChat(notifications, {
      pages: [{ ...transcriptPage(null), entries: tailRows }],
    });
    const lastMessage = "Message 60";
    await screen.findByText(lastMessage);
    const list = screen.getByRole("list");
    const distanceToEnd = () => list.scrollHeight - list.clientHeight - list.scrollTop;
    await waitFor(() => {
      expect(list.scrollTop).toBeGreaterThan(2 * list.clientHeight);
      expect(distanceToEnd()).toBeLessThanOrEqual(1);
    });

    fireEvent.wheel(list, { deltaY: -2 * list.clientHeight });
    list.scrollTop -= 2 * list.clientHeight;
    fireEvent.scroll(list);
    const jump = await screen.findByRole("button", { name: appI18n.t("chat.tail.jump") });
    expect(distanceToEnd()).toBeGreaterThan(list.clientHeight);

    if (card === null) {
      await userEvent.setup({ delay: null }).click(jump);
    } else {
      expect(card.target).toMatchObject({ ...target, action: { kind: "latest" } });
      await act(async () => {
        await notifications.activate(card);
      });
    }

    await waitFor(() => {
      expect(distanceToEnd()).toBeLessThanOrEqual(1);
    });
    expect(within(list).getByText(lastMessage)).toBeInTheDocument();
    expect(view.pageRead.mock.calls).toEqual([[target]]);
  },
);

it("ignores a notification activation addressed to another Session", async () => {
  const notifications = hostNotifications();
  const view = await mountChat(notifications);
  await hydratePrompts(view.handlers, twoQuestions);
  expect(await screen.findByText("Q1 choose?")).toBeInTheDocument();
  const user = userEvent.setup({ delay: null });
  await user.type(screen.getByRole("textbox", { name: appI18n.t("task.commentary") }), "local draft");
  const clicked = await questionCard(notifications, "Q2", {
    ...target,
    sessionID: "22222222-2222-4222-8222-222222222222",
  });
  await act(async () => {
    await notifications.activate(clicked);
  });
  expect(screen.getByText("Q1 choose?")).toBeInTheDocument();
  expect(screen.queryByText("Q2 choose?")).not.toBeInTheDocument();
  expect(screen.getByDisplayValue("local draft")).toBeInTheDocument();
  expect(view.answer).not.toHaveBeenCalled();
});
