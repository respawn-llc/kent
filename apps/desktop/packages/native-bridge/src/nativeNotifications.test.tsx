import { afterEach, describe, expect, it, vi } from "bun:test";
import { clearMocks, mockIPC, mockWindows } from "@tauri-apps/api/mocks";
import { emit } from "@tauri-apps/api/event";
import * as Context from "effect/Context";
import * as Scheduler from "effect/Scheduler";
import * as Stream from "effect/Stream";
import { z } from "zod";

import {
  createBrowserNativeNotifications,
  createTauriNativeNotifications,
  NativeNotificationIDMapper,
  type NativeNotification,
  type NativeNotificationActivation,
  type NativeNotificationTarget,
} from "./index";
import { openNativeDialogWindow } from "./dialogs";

type RecordedRequest = Readonly<{
  backendId: number;
  id: string;
  title: string;
  body?: string;
  target: NativeNotificationTarget;
}>;

function registrationSignal<Value>() {
  let signal!: (value: Value) => void;
  const registered = new Promise<Value>((resolve) => {
    signal = resolve;
  });
  return { registered, signal };
}

function notificationsBackend() {
  const activationRegistration = registrationSignal<undefined>();
  let granted = true;
  let permission: NotificationPermission = "granted";
  let handler: ((activation: NativeNotificationActivation) => void) | undefined;
  let registrationError: Error | undefined;
  let unlistenCount = 0;
  let sendError: Error | undefined;
  const requests: RecordedRequest[] = [];
  const removed: number[] = [];
  return {
    backend: {
      async isPermissionGranted(): Promise<boolean> {
        return granted;
      },
      async requestPermission(): Promise<NotificationPermission> {
        return permission;
      },
      async send(request: RecordedRequest): Promise<void> {
        if (sendError !== undefined) throw sendError;
        requests.push(request);
      },
      async onActivated(next: (activation: NativeNotificationActivation) => void): Promise<() => void> {
        if (registrationError !== undefined) throw registrationError;
        handler = next;
        activationRegistration.signal(undefined);
        return () => {
          unlistenCount += 1;
        };
      },
      async removeActive(backendID: number): Promise<void> {
        removed.push(backendID);
      },
    },
    requests,
    removed,
    setGranted(value: boolean) {
      granted = value;
    },
    setPermission(value: NotificationPermission) {
      permission = value;
    },
    setSendError(value: Error | undefined) {
      sendError = value;
    },
    setRegistrationError(value: Error | undefined) {
      registrationError = value;
    },
    registered: activationRegistration.registered,
    hasListener: () => handler !== undefined,
    unlistenCount: () => unlistenCount,
    emit(activation: NativeNotificationActivation) {
      if (handler === undefined) throw new Error("Activation listener is not registered.");
      handler(activation);
    },
  };
}

function notification(id: string, target: NativeNotificationTarget, body?: string): NativeNotification {
  return {
    id,
    title: "Shared title",
    target,
    ...(body === undefined ? {} : { body }),
  };
}

const sessionA = {
  kind: "session_prompt",
  projectID: "project-1",
  sessionID: "session-a",
  action: { kind: "latest" },
} as const;
const sessionB = {
  kind: "session_prompt",
  projectID: "project-1",
  sessionID: "session-b",
  action: { kind: "latest" },
} as const;

async function rejection(promise: Promise<unknown>): Promise<unknown> {
  return promise.then(
    () => null,
    (error: unknown) => error,
  );
}

function streamCollector<A>(stream: Stream.Stream<A, Error>, count: number, scheduler?: Scheduler.Scheduler) {
  const received: A[] = [];
  const iterable =
    scheduler === undefined
      ? Stream.toAsyncIterable(stream)
      : Stream.toAsyncIterableWith(stream, Context.make(Scheduler.Scheduler, scheduler));
  const iterator = iterable[Symbol.asyncIterator]();
  const consumed = (async () => {
    try {
      while (received.length < count) {
        const result = await iterator.next();
        if (result.done) break;
        received.push(result.value);
      }
    } finally {
      await iterator.return?.();
    }
    return received;
  })();
  return { iterator, received, consumed };
}

describe("native notification bridge", () => {
  it.each(["browser", "unknown"] as const)(
    "keeps %s shells without a native notification backend",
    async (platform) => {
      const fixture = notificationsBackend();
      const notifications = createTauriNativeNotifications({ platform, backend: fixture.backend });

      expect(await notifications.permissionState()).toBe("unsupported");
      expect(await rejection(notifications.notify(notification("session-a", sessionA)))).toBeInstanceOf(
        Error,
      );
      await notifications.removeActive("session-a");

      expect(fixture.requests).toEqual([]);
      expect(fixture.removed).toEqual([]);
      expect(fixture.hasListener()).toBe(false);
    },
  );

  it.each(["macos", "windows", "linux"] as const)("uses the platform backend on %s", async (platform) => {
    const fixture = notificationsBackend();
    const notifications = createTauriNativeNotifications({ platform, backend: fixture.backend });

    expect(await notifications.permissionState()).toBe("granted");
    fixture.setGranted(false);
    expect(await notifications.permissionState()).toBe("prompt");
  });

  it("maps native permission responses without inventing access", async () => {
    const fixture = notificationsBackend();
    const notifications = createTauriNativeNotifications({ platform: "macos", backend: fixture.backend });

    fixture.setPermission("denied");
    expect(await notifications.requestPermission()).toBe("denied");
    fixture.setPermission("granted");
    expect(await notifications.requestPermission()).toBe("granted");
    fixture.setPermission("default");
    expect(await notifications.requestPermission()).toBe("prompt");
  });

  it("sends each notification with its full address and stable backend identity", async () => {
    const fixture = notificationsBackend();
    const notifications = createTauriNativeNotifications({ platform: "macos", backend: fixture.backend });

    await notifications.notify(notification("session-a", sessionA, "body"));
    await notifications.notify(notification("session-b", sessionB));

    expect(fixture.requests).toMatchObject([
      { id: "session-a", target: sessionA, body: "body" },
      { id: "session-b", target: sessionB },
    ]);
    expect(fixture.requests[0]?.title).toBe(fixture.requests[1]?.title);
    expect(fixture.requests[0]?.backendId).not.toBe(fixture.requests[1]?.backendId);
    expect(Object.hasOwn(fixture.requests[1] ?? {}, "body")).toBe(false);

    const backendID = fixture.requests[0]?.backendId;
    if (backendID === undefined) throw new Error("Missing recorded notification.");
    await notifications.notify(notification("session-a", sessionA));
    expect(fixture.requests[2]?.backendId).toBe(backendID);
    await notifications.removeActive("session-a");
    expect(fixture.removed).toEqual([backendID]);
  });

  it("reports permission and backend send failures without recording delivery", async () => {
    const fixture = notificationsBackend();
    const notifications = createTauriNativeNotifications({ platform: "macos", backend: fixture.backend });

    fixture.setGranted(false);
    expect(await rejection(notifications.notify(notification("session-a", sessionA)))).toBeInstanceOf(Error);
    expect(fixture.requests).toEqual([]);

    fixture.setGranted(true);
    fixture.setSendError(new Error("send failed"));
    expect(await rejection(notifications.notify(notification("session-a", sessionA)))).toBeInstanceOf(Error);
    expect(fixture.requests).toEqual([]);
  });

  it.each(["windows", "linux"] as const)("%s sends, activates and removes native cards", async (platform) => {
    const fixture = notificationsBackend();
    const notifications = createTauriNativeNotifications({ platform, backend: fixture.backend });
    const targetA = {
      kind: "task_detail",
      taskID: "task-a",
      focus: { kind: "question", askIDs: ["ask-2", "ask-1"] },
    } as const;
    const targetB = {
      kind: "task_detail",
      taskID: "task-b",
      focus: { kind: "interrupted_current_node" },
    } as const;

    await notifications.notify(notification("task-a", targetA));
    await notifications.notify(notification("task-b", targetB));
    expect(fixture.requests).toMatchObject([{ target: targetA }, { target: targetB }]);

    const collector = streamCollector(
      notifications.activations(async () => undefined),
      2,
    );
    await fixture.registered;
    fixture.emit({ id: "task-a", target: targetA });
    fixture.emit({ id: "task-b", target: targetB });
    expect(await collector.consumed).toMatchObject([
      { id: "task-a", target: targetA },
      { id: "task-b", target: targetB },
    ]);

    const backendID = fixture.requests[0]?.backendId;
    if (backendID === undefined) throw new Error("Missing recorded notification.");
    await notifications.removeActive("task-a");
    expect(fixture.removed).toEqual([backendID]);
  });

  it("delivers Session and Task activation addresses unchanged and unlistens on teardown", async () => {
    const fixture = notificationsBackend();
    const notifications = createTauriNativeNotifications({ platform: "macos", backend: fixture.backend });
    const collector = streamCollector(
      notifications.activations(async () => undefined),
      3,
    );
    await fixture.registered;

    fixture.emit({
      id: "task-a",
      target: {
        kind: "task_detail",
        taskID: "task-a",
        focus: { kind: "question", askIDs: ["ask-2", "ask-1"] },
      },
    });
    fixture.emit({
      id: "task-b",
      target: {
        kind: "task_detail",
        taskID: "task-b",
        focus: { kind: "approval", approvalID: "approval-b" },
      },
    });
    fixture.emit({ id: "session-a", target: sessionA });

    expect(await collector.consumed).toMatchObject([
      {
        id: "task-a",
        target: {
          kind: "task_detail",
          taskID: "task-a",
          focus: { kind: "question", askIDs: ["ask-2", "ask-1"] },
        },
      },
      {
        id: "task-b",
        target: {
          kind: "task_detail",
          taskID: "task-b",
          focus: { kind: "approval", approvalID: "approval-b" },
        },
      },
      { id: "session-a", target: sessionA },
    ]);
    expect(fixture.unlistenCount()).toBe(1);
  });

  it("fails the activation stream when the host listener cannot register", async () => {
    const fixture = notificationsBackend();
    fixture.setRegistrationError(new Error("listen failed"));
    const notifications = createTauriNativeNotifications({ platform: "macos", backend: fixture.backend });

    const iterator = Stream.toAsyncIterable(notifications.activations(async () => undefined))[
      Symbol.asyncIterator
    ]();
    expect(await rejection(iterator.next())).toBeInstanceOf(Error);
    await iterator.return?.();
  });

  it("keeps backend notification IDs deterministic and reversible", () => {
    const mapper = new NativeNotificationIDMapper();
    const sessionAID = mapper.resolveBackendID("session-a");
    const sessionBID = mapper.resolveBackendID("session-b");

    expect(sessionAID).not.toBe(sessionBID);
    expect(mapper.resolveBackendID("session-a")).toBe(sessionAID);
    expect(mapper.resolveStringID(sessionAID)).toBe("session-a");
    expect(mapper.resolveStringID(sessionBID)).toBe("session-b");
    expect(() => mapper.resolveBackendID("")).toThrow();
  });
});

const listenRequestSchema = z.object({
  event: z.string().min(1),
  target: z.unknown(),
  handler: z.number(),
});

type ListenRequest = Readonly<z.infer<typeof listenRequestSchema>>;

function listenRequest(payload: unknown): ListenRequest | null {
  const parsed = listenRequestSchema.safeParse(payload);
  return parsed.success ? parsed.data : null;
}

const attentionActivationEvent = "app://attention-notification-activated";

describe("native notification activation host boundary", () => {
  afterEach(() => {
    clearMocks();
  });

  it("forwards picker focus removal to macOS with the same backend ID as ordinary removal", async () => {
    const removals: unknown[] = [];
    mockIPC((command, payload) => {
      if (command !== "remove_attention_notification") throw new Error(`Unexpected command: ${command}`);
      removals.push(payload);
      return null;
    });
    const notifications = createTauriNativeNotifications({ platform: "macos" });
    const removeOnFocus: (id: string, reason: "focus_changed") => Promise<void> =
      notifications.removeActive;
    await removeOnFocus("session-a", "focus_changed");
    await notifications.removeActive("session-a");

    const removal = z.object({
      backendId: z.number().int().positive(),
      reason: z.string().optional(),
    });
    const [onFocus, ordinary] = z.tuple([removal, removal]).parse(removals);
    expect(onFocus).toEqual({ backendId: ordinary.backendId, reason: "focus_changed" });
    expect(ordinary.reason).not.toBe("focus_changed");
  });

  it("subscribes activations on the current WebviewWindow instead of the Any target", async () => {
    const listener = registrationSignal<ListenRequest>();
    mockIPC((command, payload) => {
      if (command === "plugin:event|listen") {
        const request = listenRequest(payload);
        if (request === null) throw new Error("Invalid event listen invocation.");
        listener.signal(request);
        return request.handler;
      }
      if (command === "plugin:event|unlisten" || command === "main_window_ready") return null;
      throw new Error(`Unexpected command: ${command}`);
    });
    mockWindows("main");
    const notifications = createTauriNativeNotifications({ platform: "macos" });
    const iterator = Stream.toAsyncIterable(notifications.activations(async () => undefined))[
      Symbol.asyncIterator
    ]();
    const pending = iterator.next();
    try {
      const request = await listener.registered;
      expect(request.event).toBe(attentionActivationEvent);
      expect(request.target).toEqual({ kind: "WebviewWindow", label: "main" });
    } finally {
      await iterator.return?.();
      await pending;
    }
  });

  it("delivers a serialized Task activation address from the host", async () => {
    const ready = registrationSignal<undefined>();
    mockIPC(
      (command) => {
        if (command === "main_window_ready") {
          ready.signal(undefined);
          return null;
        }
        throw new Error(`Unexpected command: ${command}`);
      },
      { shouldMockEvents: true },
    );
    mockWindows("main");
    const notifications = createTauriNativeNotifications({ platform: "macos" });
    const collector = streamCollector(
      notifications.activations(async () => undefined),
      1,
    );
    await ready.registered;
    await emit(attentionActivationEvent, {
      id: "task-a",
      target: {
        kind: "task_detail",
        taskID: "task-a",
        focus: { kind: "question", askIDs: ["ask-2", "ask-1"] },
      },
    });

    expect(await collector.consumed).toMatchObject([
      {
        id: "task-a",
        target: {
          kind: "task_detail",
          taskID: "task-a",
          focus: { kind: "question", askIDs: ["ask-2", "ask-1"] },
        },
      },
    ]);
  });

  it.each([
    { id: "k8_questionu2_Q2", toolCallID: "Q2" },
    { id: "k8_approvalu2_A2", toolCallID: "A2" },
  ])(
    "preserves the serialized Session prompt action for $toolCallID at the host boundary",
    async ({ id, toolCallID }) => {
      const notificationWindow = {
        kind: "session_prompt",
        projectID: "project-1",
        sessionID: "123e4567-e89b-42d3-a456-426614174000",
        action: { kind: "focus_prompt", toolCallID },
      } as const;
      const originalNotification = Object.getOwnPropertyDescriptor(window, "Notification");
      Object.defineProperty(window, "Notification", {
        configurable: true,
        value: { permission: "granted" },
      });
      const ready = registrationSignal<undefined>();
      const hostCards: unknown[] = [];
      const hostEnvelope = z.object({
        notification: z.object({ id: z.string(), target: z.record(z.string(), z.unknown()) }),
      });
      mockIPC(
        (command, payload) => {
          switch (command) {
            case "send_attention_notification":
              hostCards.push(JSON.parse(JSON.stringify(payload)));
              return null;
            case "main_window_ready":
              ready.signal(undefined);
              return null;
            default:
              throw new Error(`Unexpected notification command: ${command}`);
          }
        },
        { shouldMockEvents: true },
      );
      mockWindows("main");
      const notifications = createTauriNativeNotifications({ platform: "macos" });
      const collector = streamCollector(
        notifications.activations(async () => undefined),
        1,
      );
      try {
        await ready.registered;
        await notifications.notify(notification(id, notificationWindow));
        expect(hostCards).toHaveLength(1);
        const sent = hostEnvelope.parse(hostCards[0]).notification;
        expect(sent.target).toMatchObject(notificationWindow);
        await emit(attentionActivationEvent, sent);
        expect(await collector.consumed).toMatchObject([{ id, target: notificationWindow }]);
      } finally {
        await collector.iterator.return?.();
        if (originalNotification === undefined) Reflect.deleteProperty(window, "Notification");
        else Object.defineProperty(window, "Notification", originalNotification);
      }
    },
  );
});

const createWindowPayloadSchema = z.object({
  options: z.object({ label: z.string().min(1) }),
});

function createdWindowLabel(payload: unknown): string | null {
  const parsed = createWindowPayloadSchema.safeParse(payload);
  return parsed.success ? parsed.data.options.label : null;
}

function browserNotificationRuntime(permission: NotificationPermission) {
  const instances: FakeBrowserNotification[] = [];
  const focusWindow = vi.fn();
  class FakeBrowserNotification {
    static permission: NotificationPermission = permission;
    static async requestPermission(): Promise<NotificationPermission> {
      return permission;
    }
    onclick: ((event: Event) => void) | null = null;
    readonly title: string;
    readonly options: NotificationOptions | undefined;
    closed = false;
    constructor(title: string, options?: NotificationOptions) {
      this.title = title;
      this.options = options;
      instances.push(this);
    }
    close(): void {
      this.closed = true;
    }
  }
  return { instances, focusWindow, runtime: { notification: FakeBrowserNotification, focusWindow } };
}

describe("desktop notification adapters", () => {
  afterEach(() => {
    clearMocks();
  });

  it("delivers and activates a browser notification for its own address", async () => {
    const fixture = browserNotificationRuntime("granted");
    const notifications = createBrowserNativeNotifications(fixture.runtime);
    const scheduled = new Set<() => void>();
    let holding = true;
    const scheduler = new Scheduler.MixedScheduler("sync", (task) => {
      if (holding) {
        scheduled.add(task);
        return () => {
          scheduled.delete(task);
        };
      }
      let cancelled = false;
      queueMicrotask(() => {
        if (!cancelled) task();
      });
      return () => {
        cancelled = true;
      };
    });
    const drain = () => {
      while (scheduled.size > 0) {
        const batch = [...scheduled];
        scheduled.clear();
        for (const task of batch) task();
      }
    };
    const collector = streamCollector(
      notifications.activations(async () => undefined),
      2,
      scheduler,
    );
    try {
      // Drive the scheduled registration work before the first input.
      drain();
      holding = false;
      await notifications.notify(notification("session-a", sessionA));
      await notifications.notify(notification("session-b", sessionB));
      await notifications.notify(notification("removed", sessionA));
      expect(fixture.instances).toHaveLength(3);
      const first = fixture.instances[0];
      const second = fixture.instances[1];
      const removed = fixture.instances[2];
      if (first?.onclick == null || second?.onclick == null || removed === undefined) {
        throw new Error("Missing browser notifications or click handlers.");
      }
      expect(removed.closed).toBe(false);
      await notifications.removeActive("removed");
      expect(removed.closed).toBe(true);
      expect(first.closed).toBe(false);
      expect(second.closed).toBe(false);

      first.onclick(new Event("click"));
      second.onclick(new Event("click"));
      expect(await collector.consumed).toEqual([
        { id: "session-a", target: sessionA },
        { id: "session-b", target: sessionB },
      ]);
      expect(fixture.focusWindow).toHaveBeenCalledTimes(2);
      expect(first.closed).toBe(true);
      expect(second.closed).toBe(true);
    } finally {
      // Restore normal task scheduling for asynchronous stream finalizers.
      drain();
      holding = false;
      await collector.iterator.return?.();
    }
  });

  it("keeps browser notification denial from creating a card", async () => {
    const fixture = browserNotificationRuntime("denied");
    const notifications = createBrowserNativeNotifications(fixture.runtime);
    expect(await notifications.permissionState()).toBe("denied");
    expect(await rejection(notifications.notify(notification("session-a", sessionA)))).toBeInstanceOf(Error);
    expect(fixture.instances).toEqual([]);
    expect(fixture.focusWindow).not.toHaveBeenCalled();
  });

  it("addresses cards to the same full labels used to create and reuse chat windows", async () => {
    const dialogSessionA = "11111111-1111-4111-8111-111111111111";
    const dialogSessionB = "22222222-2222-4222-8222-222222222222";
    const createdLabels: string[] = [];
    const wireRequests: unknown[] = [];
    let windows: string[] = [];
    const originalNotification = Object.getOwnPropertyDescriptor(window, "Notification");
    Object.defineProperty(window, "Notification", {
      configurable: true,
      value: { permission: "granted" },
    });
    try {
      mockIPC(
        async (command, payload) => {
          switch (command) {
            case "plugin:window|get_all_windows":
              return windows;
            case "plugin:window|scale_factor":
              return 1;
            case "plugin:window|outer_position":
              return { x: 0, y: 0 };
            case "plugin:window|outer_size":
              return { width: 900, height: 700 };
            case "desktop_launch_appearance":
              return { transparency: false, lowPower: false };
            case "send_attention_notification":
              wireRequests.push(payload);
              return null;
            case "plugin:webview|create_webview_window": {
              const label = createdWindowLabel(payload);
              if (label === null) throw new Error("Invalid create window invocation.");
              createdLabels.push(label);
              windows = [...windows, label];
              return new Promise((resolve) => setTimeout(resolve, 0));
            }
            default:
              return null;
          }
        },
        { shouldMockEvents: true },
      );
      mockWindows("main");

      const options = (sessionID: string) => ({
        label: `chat-${sessionID}`,
        title: "Shared title",
        route: "/native-dialog/chat",
        params: { projectID: "project-a", sessionID },
      });
      expect(await openNativeDialogWindow(options(dialogSessionA))).toBe("created");
      expect(createdLabels).toEqual([`native-dialog-chat-${dialogSessionA}`]);
      expect(await openNativeDialogWindow(options(dialogSessionA))).toBe("reused");
      expect(createdLabels).toHaveLength(1);
      expect(await openNativeDialogWindow(options(dialogSessionB))).toBe("created");
      expect(createdLabels).toEqual([
        `native-dialog-chat-${dialogSessionA}`,
        `native-dialog-chat-${dialogSessionB}`,
      ]);
      const notifications = createTauriNativeNotifications({ platform: "macos" });
      for (const sessionID of [dialogSessionA, dialogSessionB]) {
        const target = {
          kind: "session_prompt",
          projectID: "project-a",
          sessionID,
          action: { kind: "latest" },
        } as const;
        await notifications.notify(notification(sessionID, target));
      }
      const sent = z.object({
        notification: z.object({
          target: z.record(z.string(), z.unknown()),
        }),
      });
      expect(wireRequests).toHaveLength(2);
      for (const [index, sessionID] of [dialogSessionA, dialogSessionB].entries()) {
        const target = sent.parse(wireRequests[index]).notification.target;
        expect(target).toMatchObject({ kind: "session_prompt", projectID: "project-a", sessionID });
        // Compare the address at the host boundary to the label created by the dialog bridge.
        expect(Object.values(target)).toContain(createdLabels[index]);
      }
    } finally {
      if (originalNotification === undefined) {
        Reflect.deleteProperty(window, "Notification");
      } else {
        Object.defineProperty(window, "Notification", originalNotification);
      }
    }
  });
});
