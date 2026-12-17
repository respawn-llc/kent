import { act, waitFor } from "@testing-library/react";
import { useAtomMount, useAtomSet, useAtomSuspense, useAtomValue } from "@effect/atom-react";
import { expect, it, vi } from "bun:test";
import * as Effect from "effect/Effect";
import * as Queue from "effect/Queue";
import * as Stream from "effect/Stream";
import { openNativeChat, useSidebarShell, type DesktopSettings } from "@/app-facade";
import { createTestServices, TestAppProviders } from "@/test-support/app-services";
import { appI18n } from "@/i18n";
import { attentionNotificationIDKey } from "./attentionNotificationSurfaces";
import { renderAttentionViewModel, withBasicNotifications } from "./attentionViewModel.testFixtures";
import {
  attentionSubscriptionRoute,
  emitAttentionPending,
  emitAttentionResolved,
  emitQuestionBatchRevision,
  emitSessionTurnEnd,
  questionAttentionID,
  sessionApprovalNotification,
  sessionQuestionNotification,
  workflowTaskApprovalNotification,
  workflowTaskInterruptedNotification,
  workflowTaskQuestionNotification,
} from "@/test-support/api";
import {
  createBrowserNativeBridge,
  type NativeNotification,
  type NativeNotificationActivation,
} from "@/test-support/native-bridge";

type DeliveryFixtureOptions = Readonly<{
  picker?: Readonly<{ projectID: string; sessionID: string }> | null;
  platform?: NonNullable<Parameters<typeof createBrowserNativeBridge>[0]>["platform"];
}>;

async function deliveryFixture(
  initial: DesktopSettings["notifications"],
  initialFocus: boolean,
  options: DeliveryFixtureOptions = {},
) {
  const browser = createBrowserNativeBridge({ platform: options.platform ?? "browser" });
  let activationHandler: ((activation: NativeNotificationActivation) => void) | undefined;
  const activationStream = Stream.callback<NativeNotificationActivation>((queue) =>
    Effect.sync(() => {
      activationHandler = (activation) => {
        Queue.offerUnsafe(queue, activation);
      };
    }),
  );
  const bridge = withBasicNotifications(browser, {
    ...browser.notifications,
    activations: () => activationStream,
  });
  const picker = options.picker ?? null;
  let focused = initialFocus;
  let saved = await bridge.settings.change({ field: "notifications", value: initial });
  const services = createTestServices([attentionSubscriptionRoute()], bridge);
  const notify = vi.spyOn(bridge.notifications, "notify").mockResolvedValue();
  const removeActive = vi.spyOn(bridge.notifications, "removeActive").mockResolvedValue();
  const focusMain = vi.spyOn(bridge.window, "focusMain").mockResolvedValue();
  const openWindow = vi.spyOn(bridge.dialogs, "openWindow").mockResolvedValue("created");
  const { view, status, openSessionChat } = renderAttentionViewModel(
    TestAppProviders,
    { services, inputs: () => ({ focused, picker, delivery: saved.notifications }) },
    (model) => {
      useAtomMount(model.surfaces);
      useAtomSuspense(model.deliver);
      useAtomSuspense(model.activate);
      useAtomSuspense(model.remove);
      useAtomSuspense(model.refresh);
      useAtomSuspense(model.inbox);
      useAtomSuspense(model.activation);
      return {
        surfaces: useAtomValue(model.surfaces),
        activate: useAtomSet(model.activate),
        focusChanged: useAtomSet(model.focusChanged),
        shell: useSidebarShell(),
      };
    },
  );
  await act(async () => undefined);
  await waitFor(() => {
    expect(activationHandler).toBeDefined();
  });
  const emit = async (revision: number) => {
    await act(async () => {
      emitQuestionBatchRevision(services.transport, revision);
    });
  };
  const emitPending = async (notification: Parameters<typeof emitAttentionPending>[1], sequence = 1n) => {
    await act(async () => {
      emitAttentionPending(services.transport, notification, sequence);
    });
  };
  const emitResolved = async (id: Parameters<typeof emitAttentionResolved>[1], sequence: bigint) => {
    await act(async () => {
      emitAttentionResolved(services.transport, id, sequence);
    });
  };
  const emitTurnEnd = async (value: Readonly<{ projectID: string; sessionID: string; sequence: bigint }>) => {
    await act(async () => {
      emitSessionTurnEnd(services.transport, { ...value, sessionName: "Shared name" });
    });
  };
  const activateFromBridge = async (notification: NativeNotification) => {
    await act(async () => {
      if (activationHandler === undefined) throw new Error("Activation stream is not registered.");
      activationHandler({ id: notification.id, target: notification.target });
    });
  };
  return {
    view,
    bridge,
    emit,
    emitPending,
    emitResolved,
    emitTurnEnd,
    activateFromBridge,
    notify,
    removeActive,
    focusMain,
    openWindow,
    status,
    openSessionChat,
    setFocus: async (focus: boolean) => {
      await act(async () => {
        focused = focus;
        view.result.current.focusChanged(undefined);
      });
    },
    save: async (delivery: DesktopSettings["notifications"]) => {
      await act(async () => {
        saved = await bridge.settings.change({ field: "notifications", value: delivery });
      });
    },
  };
}

it("delivers Native attention while focused", async () => {
  const fixture = await deliveryFixture("native", true);
  await fixture.emit(1);
  await waitFor(() => {
    expect(fixture.notify).toHaveBeenCalledTimes(1);
  });
  expect(fixture.status.push).not.toHaveBeenCalled();
  fixture.view.unmount();
});

it("delivers In-app attention while unfocused", async () => {
  const fixture = await deliveryFixture("inApp", false);
  await fixture.emit(1);
  await waitFor(() => {
    expect(fixture.status.push).toHaveBeenCalledTimes(1);
  });
  expect(fixture.notify).not.toHaveBeenCalled();
  fixture.view.unmount();
});

it.each([true, false])("keeps Automatic focus-dependent delivery (focused=%s)", async (focused) => {
  const fixture = await deliveryFixture("automatic", focused);
  await fixture.emit(1);
  await waitFor(() => {
    expect(focused ? fixture.status.push : fixture.notify).toHaveBeenCalledTimes(1);
  });
  expect(focused ? fixture.notify : fixture.status.push).not.toHaveBeenCalled();
  fixture.view.unmount();
});

it("uses the newly saved delivery for a newer batch revision without replaying on save", async () => {
  const fixture = await deliveryFixture("inApp", true);
  await fixture.emit(1);
  await waitFor(() => {
    expect(fixture.status.push).toHaveBeenCalledTimes(1);
  });
  const notice = fixture.status.push.mock.calls[0]?.[0];
  await fixture.save("native");
  expect(fixture.notify).not.toHaveBeenCalled();
  expect(fixture.status.dismiss).not.toHaveBeenCalled();
  await fixture.emit(2);
  await waitFor(() => {
    expect(fixture.notify).toHaveBeenCalledTimes(1);
  });
  expect(fixture.status.dismiss).toHaveBeenCalledWith(notice?.id);
  expect(fixture.status.push).toHaveBeenCalledTimes(1);
  fixture.view.unmount();
});

it("applies Native delivery to a newer revision after activation failed", async () => {
  const fixture = await deliveryFixture("inApp", true);
  fixture.openSessionChat.mockRejectedValue(new Error("open failed"));
  await fixture.emit(1);
  await waitFor(() => {
    expect(fixture.status.push).toHaveBeenCalledTimes(1);
  });
  const record = [...fixture.view.result.current.surfaces.values()][0];
  if (record === undefined) throw new Error("Missing delivered attention");
  await act(async () => {
    fixture.view.result.current.activate({
      target: record.notification.target,
      notification: record.notification,
    });
  });
  await waitFor(() => {
    expect([...fixture.view.result.current.surfaces.values()][0]?.state).toBe("activation_failed");
  });
  await fixture.save("native");
  expect(fixture.notify).not.toHaveBeenCalled();
  await fixture.emit(2);
  await waitFor(() => {
    expect(fixture.notify).toHaveBeenCalledTimes(1);
  });
  expect(fixture.status.push).toHaveBeenCalledTimes(1);
  fixture.view.unmount();
});
import { validateNativeNotification } from "@app/native-bridge";
import { turnCompletionPresentation } from "./turnCompletionPresentation";

it.each([
  { focused: true, title: "Session" },
  { focused: false, title: "Session" },
  { focused: true, title: "🙂".repeat(90) },
  { focused: false, title: "🙂".repeat(90) },
])("routes global turn-end feedback and opens its Session", async ({ focused, title }) => {
  const services = createTestServices([]);
  const target = { kind: "session_prompt", projectID: "project-1", sessionID: "session-1" } as const;
  vi.spyOn(services.api, "subscribeAttentionNotifications").mockReturnValue(
    Stream.make({
      kind: "event",
      event: {
        type: "session_turn_end",
        sequence: 1,
        shortID: null,
        sessionName: title,
        assistantContent: "Completed work",
        completedAt: 1,
        target,
      },
    }),
  );
  const bridge = services.nativeBridge;
  const configured = {
    ...services,
    nativeBridge: withBasicNotifications(bridge),
  };
  vi.spyOn(bridge.notifications, "permissionState").mockResolvedValue("granted");
  const notify = vi.spyOn(bridge.notifications, "notify").mockImplementation(async (notification) => {
    validateNativeNotification(notification);
  });
  const activationFocus = vi.spyOn(bridge.window, "focusMain").mockResolvedValue();
  const inputs = () => ({
    focused,
    picker: { projectID: target.projectID, sessionID: target.sessionID },
    delivery: "automatic" as const,
  });
  const { view, status, openSessionChat } = renderAttentionViewModel(
    TestAppProviders,
    { services: configured, inputs },
    (model) => {
      useAtomMount(model.inbox);
      useAtomSuspense(model.activate);
      return useAtomSet(model.activate);
    },
  );
  await waitFor(() => {
    expect(focused ? status.push : notify).toHaveBeenCalledTimes(1);
  });
  expect(focused ? notify : status.push).not.toHaveBeenCalled();
  const presentation = focused ? status.push.mock.calls[0]?.[0] : notify.mock.calls[0]?.[0];
  expect(presentation).toMatchObject(
    turnCompletionPresentation({
      title: appI18n.t("app.attention.sessionEnded", { name: title }),
      body: "Completed work",
    }),
  );
  await act(async () => {
    if (focused) status.push.mock.calls[0]?.[0].onClick?.();
    else {
      const delivered = notify.mock.calls[0]?.[0];
      if (delivered === undefined) throw new Error("Missing native delivery");
      view.result.current({ target: delivered.target, notification: null });
    }
  });
  await waitFor(() => {
    expect(openSessionChat).toHaveBeenCalledWith({
      projectID: target.projectID,
      sessionID: target.sessionID,
    });
    expect(activationFocus).toHaveBeenCalled();
  });
  view.unmount();
});

it("keeps the replacement sidebar when the original notification activation finishes", async () => {
  const services = createTestServices([]);
  const focus = vi.spyOn(services.nativeBridge.window, "focusMain").mockResolvedValue();
  const { view } = renderAttentionViewModel(
    TestAppProviders,
    { services, inputs: () => ({ focused: true, picker: null, delivery: "automatic" }) },
    (model) => {
      useAtomMount(model.surfaces);
      useAtomSuspense(model.activate);
      return { activate: useAtomSet(model.activate), shell: useSidebarShell() };
    },
  );
  await act(async () => {
    view.result.current.activate({
      target: { kind: "task_detail", taskID: "task-a", focus: { kind: "interrupted_current_node" } },
      notification: null,
    });
  });
  await waitFor(() => {
    expect(view.result.current.shell.activeDestination).toMatchObject({ taskID: "task-a" });
  });
  await act(async () => {
    view.result.current.activate({
      target: { kind: "task_detail", taskID: "task-b", focus: { kind: "interrupted_current_node" } },
      notification: null,
    });
  });
  await waitFor(() => {
    expect(view.result.current.shell.activeDestination).toMatchObject({ taskID: "task-b" });
  });
  expect(focus).toHaveBeenCalledTimes(2);
  view.unmount();
});

const sessionA = "11111111-1111-4111-8111-111111111111";
const sessionB = "22222222-2222-4222-8222-222222222222";
const workflowID = "33333333-3333-4333-8333-333333333333";

function deliveredNotification(
  fixture: Awaited<ReturnType<typeof deliveryFixture>>,
  index: number,
): NativeNotification {
  const notification = fixture.notify.mock.calls[index]?.[0];
  if (notification === undefined) throw new Error(`Missing delivered notification ${String(index)}.`);
  return notification;
}

function deliveredSessionTarget(notification: NativeNotification) {
  if (notification.target.kind !== "session_prompt") {
    throw new Error("Expected a delivered Session target.");
  }
  return notification.target;
}

function deliveredTaskTarget(notification: NativeNotification) {
  if (notification.target.kind !== "task_detail") {
    throw new Error("Expected a delivered Task target.");
  }
  return notification.target;
}

it("keeps equal-named Session notifications addressed to their own Session", async () => {
  const fixture = await deliveryFixture("native", false);
  vi.spyOn(fixture.bridge.notifications, "permissionState").mockResolvedValue("granted");
  const sessionChatA = { projectID: "project-a", sessionID: sessionA } as const;
  const sessionChatB = { projectID: "project-b", sessionID: sessionB } as const;
  await fixture.emitTurnEnd({ ...sessionChatA, sequence: 1n });
  await fixture.emitTurnEnd({ ...sessionChatB, sequence: 2n });
  await waitFor(() => {
    expect(fixture.notify).toHaveBeenCalledTimes(2);
  });
  const deliveredA = deliveredNotification(fixture, 0);
  const deliveredB = deliveredNotification(fixture, 1);
  const targetA = deliveredSessionTarget(deliveredA);
  const targetB = deliveredSessionTarget(deliveredB);
  expect(deliveredA.title).toBe(deliveredB.title);
  expect(targetA).toMatchObject({ kind: "session_prompt", ...sessionChatA });
  expect(targetB).toMatchObject({ kind: "session_prompt", ...sessionChatB });

  await act(async () => {
    await openNativeChat(fixture.bridge, sessionChatA);
    await openNativeChat(fixture.bridge, sessionChatB);
  });
  const dialogs = fixture.openWindow.mock.calls.map(([options]) => options);
  expect(dialogs).toMatchObject([
    { label: `chat-${sessionA}`, params: sessionChatA },
    { label: `chat-${sessionB}`, params: sessionChatB },
  ]);

  await fixture.activateFromBridge(deliveredA);
  await waitFor(() => {
    expect(fixture.openSessionChat.mock.lastCall?.[0]).toMatchObject(sessionChatA);
  });
  await fixture.activateFromBridge(deliveredB);
  await waitFor(() => {
    expect(fixture.openSessionChat.mock.lastCall?.[0]).toMatchObject(sessionChatB);
  });
  expect(fixture.openSessionChat).toHaveBeenCalledTimes(2);
});

it("carries each sent Task address into the addressed Task Detail focus", async () => {
  const fixture = await deliveryFixture("native", true);
  const task = (
    value: Readonly<{
      uuid: string;
      projectID: string;
      taskID: string;
      sessionID: string;
      currentNodeID: string;
      askIDs?: readonly string[];
    }>,
  ) =>
    workflowTaskQuestionNotification({
      ...value,
      workflowID,
      taskShortID: "KT-1",
      taskTitle: "Same Task",
      revision: 1n,
    });
  await fixture.emitPending(
    task({
      uuid: "batch-a",
      projectID: "project-a",
      taskID: "task-a",
      sessionID: sessionA,
      currentNodeID: "node-a",
      askIDs: ["ask-2", "ask-1"],
    }),
  );
  await fixture.emitPending(
    task({
      uuid: "batch-b",
      projectID: "project-b",
      taskID: "task-b",
      sessionID: sessionB,
      currentNodeID: "node-b",
      askIDs: ["ask-3", "ask-4"],
    }),
  );
  await waitFor(() => {
    expect(fixture.notify).toHaveBeenCalledTimes(2);
  });
  const deliveredA = deliveredNotification(fixture, 0);
  const deliveredB = deliveredNotification(fixture, 1);
  const targetA = deliveredTaskTarget(deliveredA);
  const targetB = deliveredTaskTarget(deliveredB);
  expect(deliveredA.title).toBe(deliveredB.title);
  expect(targetA).toMatchObject({
    kind: "task_detail",
    taskID: "task-a",
    focus: { kind: "question", askIDs: ["ask-2", "ask-1"] },
  });
  expect(targetB).toMatchObject({
    kind: "task_detail",
    taskID: "task-b",
    focus: { kind: "question", askIDs: ["ask-3", "ask-4"] },
  });

  await fixture.activateFromBridge(deliveredA);
  await waitFor(() => {
    expect(fixture.view.result.current.shell.activeDestination).toMatchObject({
      kind: "taskDetail",
      taskID: "task-a",
      initialFocus: { kind: "question", askIDs: ["ask-2", "ask-1"] },
      inboxNav: true,
    });
  });
  await fixture.activateFromBridge(deliveredB);
  await waitFor(() => {
    expect(fixture.view.result.current.shell.activeDestination).toMatchObject({
      kind: "taskDetail",
      taskID: "task-b",
      initialFocus: { kind: "question", askIDs: ["ask-3", "ask-4"] },
    });
  });

  await fixture.emitPending(
    workflowTaskApprovalNotification({
      uuid: "approval-card",
      approvalID: "approval-a",
      projectID: "project-a",
      workflowID,
      taskID: "task-a",
      taskShortID: "KT-1",
      taskTitle: "Same Task",
      sessionID: sessionA,
      currentNodeID: "node-a",
      revision: 1n,
    }),
  );
  await waitFor(() => {
    expect(fixture.notify).toHaveBeenCalledTimes(3);
  });
  const approval = deliveredNotification(fixture, 2);
  const approvalTarget = deliveredTaskTarget(approval);
  expect(approvalTarget).toMatchObject({
    taskID: "task-a",
    focus: { kind: "approval", approvalID: "approval-a" },
  });
  await fixture.activateFromBridge(approval);
  await waitFor(() => {
    expect(fixture.view.result.current.shell.activeDestination).toMatchObject({
      kind: "taskDetail",
      taskID: "task-a",
      initialFocus: { kind: "approval", approvalID: "approval-a" },
    });
  });

  await fixture.emitPending(
    workflowTaskInterruptedNotification({
      uuid: "interrupted-card",
      reason: "workflow_runtime_failed",
      projectID: "project-b",
      workflowID,
      taskID: "task-b",
      taskShortID: "KT-1",
      taskTitle: "Same Task",
      sessionID: sessionB,
      currentNodeID: "node-b",
      revision: 1n,
    }),
  );
  await waitFor(() => {
    expect(fixture.notify).toHaveBeenCalledTimes(4);
  });
  const interrupted = deliveredNotification(fixture, 3);
  const interruptedTarget = deliveredTaskTarget(interrupted);
  expect(interruptedTarget).toMatchObject({ taskID: "task-b", focus: { kind: "interrupted_current_node" } });
  await fixture.activateFromBridge(interrupted);
  await waitFor(() => {
    expect(fixture.view.result.current.shell.activeDestination).toMatchObject({
      kind: "taskDetail",
      taskID: "task-b",
      initialFocus: { kind: "interrupted_current_node" },
    });
  });
});

it("keeps the addressed Session question and approval identity through send", async () => {
  const fixture = await deliveryFixture("native", true);
  const toolCallID = "tool-call-q1";
  await fixture.emitPending(
    sessionQuestionNotification({
      uuid: toolCallID,
      projectID: "project-a",
      sessionID: sessionA,
      revision: 1n,
    }),
  );
  await waitFor(() => {
    expect(fixture.notify).toHaveBeenCalledTimes(1);
  });
  const question = deliveredNotification(fixture, 0);
  expect(question.id).toBe(attentionNotificationIDKey({ kind: "question", uuid: toolCallID }));
  await fixture.activateFromBridge(question);
  await waitFor(() => {
    expect(fixture.openSessionChat.mock.lastCall?.[0]).toMatchObject({
      projectID: "project-a",
      sessionID: sessionA,
    });
  });

  await fixture.emitPending(
    sessionApprovalNotification({
      uuid: "approval-q1",
      projectID: "project-b",
      sessionID: sessionB,
      revision: 1n,
    }),
  );
  await waitFor(() => {
    expect(fixture.notify).toHaveBeenCalledTimes(2);
  });
  const approval = deliveredNotification(fixture, 1);
  expect(approval.id).toBe(attentionNotificationIDKey({ kind: "approval", uuid: "approval-q1" }));
  await fixture.activateFromBridge(approval);
  await waitFor(() => {
    expect(fixture.openSessionChat.mock.lastCall?.[0]).toMatchObject({
      projectID: "project-b",
      sessionID: sessionB,
    });
  });
  expect(fixture.openSessionChat).toHaveBeenCalledTimes(2);
});

it("dismisses a resolved attention without navigating", async () => {
  const fixture = await deliveryFixture("inApp", true);
  await fixture.emitPending(
    sessionQuestionNotification({
      uuid: "batch-resolved",
      projectID: "project-a",
      sessionID: sessionA,
      revision: 1n,
    }),
  );
  await waitFor(() => {
    expect(fixture.status.push).toHaveBeenCalledTimes(1);
  });
  const toastID = fixture.status.push.mock.calls[0]?.[0]?.id;
  if (toastID === undefined) throw new Error("Missing delivered toast.");
  await fixture.emitResolved(questionAttentionID("batch-resolved"), 2n);
  await waitFor(() => {
    expect([...fixture.view.result.current.surfaces.values()]).toEqual([]);
  });
  expect(fixture.status.dismiss).toHaveBeenCalledWith(toastID);
  expect(fixture.removeActive).toHaveBeenCalledWith(
    attentionNotificationIDKey({ kind: "question", uuid: "batch-resolved" }),
  );
  expect(fixture.focusMain).not.toHaveBeenCalled();
  expect(fixture.openSessionChat).not.toHaveBeenCalled();
});

it("keeps a Session card silent while its focused picker already owns it", async () => {
  const picker = { projectID: "project-a", sessionID: sessionA };
  const fixture = await deliveryFixture("automatic", true, { picker });
  await fixture.emitPending(
    sessionQuestionNotification({
      uuid: "batch-suppressed",
      projectID: picker.projectID,
      sessionID: picker.sessionID,
      revision: 1n,
    }),
  );
  await waitFor(() => {
    expect([...fixture.view.result.current.surfaces.values()][0]?.state).toBe("dismissed");
  });
  expect(fixture.status.push).not.toHaveBeenCalled();
  expect(fixture.notify).not.toHaveBeenCalled();
  expect(fixture.focusMain).not.toHaveBeenCalled();
});

it("marks removal on picker focus only for a native notification belonging to that Session", async () => {
  const picker = { projectID: "project-a", sessionID: sessionA };
  const fixture = await deliveryFixture("native", false, { picker, platform: "macos" });
  const owned = { kind: "question", uuid: "picker-focus" } as const;
  const neighbor = { kind: "question", uuid: "other-session" } as const;

  await fixture.emitPending(sessionQuestionNotification({ uuid: owned.uuid, ...picker, revision: 1n }));
  await fixture.emitPending(
    sessionQuestionNotification({
      uuid: neighbor.uuid,
      projectID: picker.projectID,
      sessionID: sessionB,
      revision: 1n,
    }),
    2n,
  );
  await waitFor(() => {
    expect(fixture.view.result.current.surfaces.get(attentionNotificationIDKey(owned))?.state).toBe("native");
    expect(fixture.view.result.current.surfaces.get(attentionNotificationIDKey(neighbor))?.state).toBe(
      "native",
    );
  });

  await fixture.setFocus(true);
  await waitFor(() => {
    expect(fixture.removeActive).toHaveBeenCalledTimes(1);
  });
  expect(fixture.removeActive).toHaveBeenCalledWith(attentionNotificationIDKey(owned), "focus_changed");
  expect(fixture.view.result.current.surfaces.get(attentionNotificationIDKey(neighbor))?.state).toBe(
    "native",
  );

  await fixture.emitResolved(questionAttentionID(neighbor.uuid), 3n);
  await waitFor(() => {
    expect(fixture.removeActive).toHaveBeenCalledWith(attentionNotificationIDKey(neighbor));
  });
  expect(fixture.openSessionChat).not.toHaveBeenCalled();
});

it("does not open a replaced toast target and opens the latest target", async () => {
  const fixture = await deliveryFixture("inApp", true);
  await fixture.emitPending(
    sessionQuestionNotification({
      uuid: "batch-replaced",
      projectID: "project-a",
      sessionID: sessionA,
      revision: 1n,
    }),
  );
  await waitFor(() => {
    expect(fixture.status.push).toHaveBeenCalledTimes(1);
  });
  const stale = fixture.status.push.mock.calls[0]?.[0];
  await fixture.emitPending(
    sessionQuestionNotification({
      uuid: "batch-replaced",
      projectID: "project-b",
      sessionID: sessionB,
      revision: 2n,
    }),
  );
  await waitFor(() => {
    expect(fixture.status.push).toHaveBeenCalledTimes(2);
  });
  const fresh = fixture.status.push.mock.calls[1]?.[0];
  await act(async () => {
    stale?.onClick?.();
  });
  expect(fixture.focusMain).not.toHaveBeenCalled();
  expect(fixture.openSessionChat).not.toHaveBeenCalled();
  await act(async () => {
    fresh?.onClick?.();
  });
  await waitFor(() => {
    expect(fixture.openSessionChat).toHaveBeenCalledTimes(1);
  });
  expect(fixture.openSessionChat).toHaveBeenCalledWith({ projectID: "project-b", sessionID: sessionB });
  expect(fixture.focusMain).toHaveBeenCalledTimes(1);
});

it("does not navigate when the native send fails", async () => {
  const fixture = await deliveryFixture("native", true);
  fixture.notify.mockRejectedValueOnce(new Error("send failed"));
  await fixture.emitPending(
    sessionQuestionNotification({
      uuid: "batch-send-failure",
      projectID: "project-a",
      sessionID: sessionA,
      revision: 1n,
    }),
  );
  await waitFor(() => {
    expect([...fixture.view.result.current.surfaces.values()][0]?.state).toBe("dismissed");
  });
  expect(fixture.notify).toHaveBeenCalledTimes(1);
  expect(fixture.status.push).not.toHaveBeenCalled();
  expect(fixture.focusMain).not.toHaveBeenCalled();
  expect(fixture.openSessionChat).not.toHaveBeenCalled();
});
