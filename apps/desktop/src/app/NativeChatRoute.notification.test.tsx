import { afterEach, expect, it, onTestFinished, vi } from "bun:test";
import { useAtomMount, useAtomSuspense } from "@effect/atom-react";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createRootRoute, createRouter, RouterProvider } from "@tanstack/react-router";
import * as Effect from "effect/Effect";
import * as Stream from "effect/Stream";

import type { ChatTranscriptPage, PendingPrompt } from "@/api";
import { removeBrowserStorage } from "@/app-facade";
import { appI18n } from "@/i18n";
import { createTestServices, startupRoutes, TestAppProviders } from "@/test-support/app-services";
import {
  attentionSubscriptionRoute,
  emitAttentionPending,
  sessionApprovalNotification,
  sessionQuestionNotification,
  sessionSettingsSubscriptionRoute,
  worktreeBrowserFixtureRoute,
  type FakeRoute,
} from "@/test-support/api";
import { sessionSettingsRead, sessionWithPrompts } from "@/test-support/chat-destination";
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
    startup = startupRoutes,
    mainPath,
  }: Readonly<{
    pages?: readonly ChatTranscriptPage[];
    startup?: readonly FakeRoute[];
    mainPath?: string;
  }> = {},
) {
  const bridge = withBasicNotifications(createBrowserNativeBridge({ platform: "macos" }), notifications);
  if (mainPath !== undefined) {
    vi.spyOn(bridge.window, "isFocused").mockResolvedValue(false);
    vi.spyOn(bridge.window, "focusMain").mockResolvedValue(undefined);
  }
  const services = createTestServices(
    [
      ...startup,
      worktreeBrowserFixtureRoute(),
      sessionSettingsSubscriptionRoute(),
      ...(mainPath === undefined ? [] : [globalAttentionRoute(() => globalAttentionPage([]))]),
    ],
    bridge,
  );
  vi.spyOn(services.api.chat, "getSettings").mockResolvedValue(sessionSettingsRead());
  vi.spyOn(services.api.chat, "getDraft").mockResolvedValue({ input: "", protectedInput: null });
  vi.spyOn(services.api.chat, "persistDraft").mockResolvedValue();
  vi.spyOn(services.api.chat, "getMainView").mockResolvedValue(mainViewRead());
  const pageQueue = [...pages];
  const pageRead = vi.spyOn(services.api.chat, "getTranscriptPage").mockImplementation(async () => {
    const page = pageQueue.shift();
    if (page === undefined) throw new Error("Unexpected transcript page request.");
    return page;
  });
  const answer = vi.spyOn(services.api.chat, "answerPromptBatch").mockResolvedValue({ results: [] });
  vi.spyOn(services.api.chat, "listPendingWork").mockResolvedValue({ items: [] });
  const handlers: ChatTranscriptHandler[] = [];
  vi.spyOn(services.api.chat, "subscribeTranscript").mockImplementation(() =>
    transcriptSource((handler) => {
      handlers.push(handler);
      return { close: vi.fn() };
    }),
  );
  removeBrowserStorage("local", "desktop.lastProjectRoute");
  removeBrowserStorage("session", "desktop.routeRestoreChecked");
  window.history.replaceState(
    null,
    "",
    mainPath ?? `/native-dialog/chat?projectID=${target.projectID}&sessionID=${target.sessionID}`,
  );
  if (mainPath !== undefined) {
    const view = render(<AppRoot services={services} />);
    return { ...view, services, handlers, pageRead, answer };
  }
  const root = createRootRoute({ component: RootRoute });
  const router = createRouter({ routeTree: root.addChildren(createNativeDialogRoutes(root)) });
  const view = render(
    <AppProviders services={services}>
      <RouterProvider router={router} />
    </AppProviders>,
  );
  return { ...view, services, handlers, pageRead, answer };
}

const batch = { toolCallIDs: ["Q1", "Q2"], unmaterializedCount: 0 };
const twoQuestions: readonly PendingPrompt[] = [
  question("Q1", { question: "Q1 choose?", suggestions: ["Q1 one", "Q1 two"], batch }),
  question("Q2", { question: "Q2 choose?", suggestions: ["Q2 one", "Q2 two"], batch }),
];

async function hydratePrompts(handlers: readonly ChatTranscriptHandler[], prompts: readonly PendingPrompt[]) {
  await act(async () => {
    handlers[0]?.onEvent({
      sequence: 1,
      kind: "hydration",
      payload: { ...hydration(), PendingPrompts: prompts.map((prompt) => ({ state: "pending", prompt })) },
    });
  });
}

async function mountChat(notifications: HostNotifications, pages?: readonly ChatTranscriptPage[]) {
  const view = renderChat(notifications.bridge, pages === undefined ? {} : { pages });
  onTestFinished(() => {
    view.unmount();
  });
  await waitFor(() => {
    expect(view.handlers).toHaveLength(1);
  });
  return view;
}

async function questionCard(
  notifications: HostNotifications,
  toolCallID: string,
  sessionID = target.sessionID,
) {
  return captureNativeNotification(
    notifications,
    sessionQuestionNotification({ uuid: toolCallID, projectID: target.projectID, sessionID, revision: 1n }),
  );
}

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

it("focuses the clicked question and preserves both picker drafts", async () => {
  const notifications = hostNotifications();
  const view = await mountChat(notifications);
  await hydratePrompts(view.handlers, twoQuestions);
  const user = userEvent.setup({ delay: null });
  expect(await screen.findByText("Q1 choose?")).toBeInTheDocument();
  await user.type(screen.getByRole("textbox", { name: appI18n.t("task.commentary") }), "first draft");
  await user.click(screen.getByRole("button", { name: appI18n.t("chat.picker.next") }));
  expect(await screen.findByText("Q2 choose?")).toBeInTheDocument();
  await user.type(screen.getByRole("textbox", { name: appI18n.t("task.commentary") }), "second draft");
  const clicked = await questionCard(notifications, "Q1");
  await act(async () => {
    await notifications.activate(clicked);
  });
  expect(await screen.findByText("Q1 choose?")).toBeInTheDocument();
  expect(screen.getByDisplayValue("first draft")).toBeInTheDocument();
  await user.click(screen.getByRole("button", { name: appI18n.t("chat.picker.next") }));
  expect(await screen.findByText("Q2 choose?")).toBeInTheDocument();
  expect(screen.getByDisplayValue("second draft")).toBeInTheDocument();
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
  { input: "jump button", native: false },
  { input: "compaction card", native: true },
])("loads the newest segment on bounded history via the $input", async ({ native }) => {
  const notifications = hostNotifications();
  const card = native ? await compactionCard(notifications) : null;
  const geometry = installVirtualizedScrollGeometry(600);
  onTestFinished(geometry.restore);
  const pages = [
    { start: 301, older: 300, newer: null },
    { start: 201, older: 200, newer: 300 },
    { start: 101, older: null, newer: 200 },
  ].map(({ start, older, newer }): ChatTranscriptPage => ({
    ...page(
      Array.from({ length: 100 }, (_, index) => row(start + index)),
      older,
      newer,
    ),
    sessionID: target.sessionID,
  }));
  const view = await mountChat(notifications, [...pages, { ...transcriptPage(null), entries: [row(900)] }]);
  expect(await screen.findByText("Message 400")).toBeInTheDocument();
  const list = screen.getByRole("list");
  list.scrollTop = 0;
  fireEvent.scroll(list);
  await waitFor(() => {
    expect(view.pageRead.mock.calls).toEqual([
      [target],
      [target, { direction: "older", value: 300 }],
      [target, { direction: "older", value: 200 }],
    ]);
  });
  list.scrollTop = 0;
  fireEvent.scroll(list);
  expect(await screen.findByText("Message 101")).toBeInTheDocument();
  expect(screen.queryByTestId("error-state")).not.toBeInTheDocument();
  expect(screen.queryByText("Message 400")).not.toBeInTheDocument();
  if (card === null) {
    const jump = screen.getByRole("button", { name: appI18n.t("chat.tail.jump") });
    await userEvent.setup({ delay: null }).click(jump);
  } else {
    await act(async () => {
      await notifications.activate(card);
    });
  }
  expect(await screen.findByText("Message 900")).toBeInTheDocument();
  expect(view.pageRead).toHaveBeenCalledTimes(4);
  expect(view.pageRead).toHaveBeenLastCalledWith(target);
});

it("ignores a notification activation addressed to another Session", async () => {
  const notifications = hostNotifications();
  const view = await mountChat(notifications);
  await hydratePrompts(view.handlers, twoQuestions);
  expect(await screen.findByText("Q1 choose?")).toBeInTheDocument();
  const user = userEvent.setup({ delay: null });
  await user.type(screen.getByRole("textbox", { name: appI18n.t("task.commentary") }), "local draft");
  const clicked = await questionCard(notifications, "Q2", "22222222-2222-4222-8222-222222222222");
  await act(async () => {
    await notifications.activate(clicked);
  });
  expect(screen.getByText("Q1 choose?")).toBeInTheDocument();
  expect(screen.queryByText("Q2 choose?")).not.toBeInTheDocument();
  expect(screen.getByDisplayValue("local draft")).toBeInTheDocument();
  expect(view.answer).not.toHaveBeenCalled();
});
