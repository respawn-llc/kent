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
  type NativeNotification,
  type NativeNotificationActivation,
  type NativeNotificationTarget,
} from "./index";
import { openNativeDialogWindow } from "./dialogs";

const originalNotification = Object.getOwnPropertyDescriptor(window, "Notification");

afterEach(() => {
  clearMocks();
  if (originalNotification) {
    Object.defineProperty(window, "Notification", originalNotification);
  } else {
    Reflect.deleteProperty(window, "Notification");
  }
});

describe("desktop notification authorization", () => {
  it("reads the actual macOS authorization and requests permission when undetermined", async () => {
    Object.defineProperty(window, "Notification", {
      configurable: true,
      value: { permission: "granted" },
    });
    let permission = "prompt";
    mockIPC((command) => {
      if (command === "attention_notification_permission_state") return permission;
      if (command === "request_attention_notification_permission") {
        permission = "granted";
        return permission;
      }
      throw new Error(`Unexpected command: ${command}`);
    });
    const notifications = createTauriNativeNotifications({ platform: "macos" });

    expect(await notifications.permissionState()).toBe("prompt");
    expect(await notifications.requestPermission()).toBe("granted");
    expect(await notifications.permissionState()).toBe("granted");
  });

  it("reports denied authorization from the platform", async () => {
    mockIPC((command) => {
      if (command === "attention_notification_permission_state") return "denied";
      throw new Error(`Unexpected command: ${command}`);
    });
    const notifications = createTauriNativeNotifications({ platform: "macos" });

    expect(await notifications.permissionState()).toBe("denied");
  });
});

function registrationSignal<Value>() {
  let signal!: (value: Value) => void;
  const registered = new Promise<Value>((resolve) => {
    signal = resolve;
  });
  return { registered, signal };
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
} as const;
const sessionB = {
  kind: "session_prompt",
  projectID: "project-1",
  sessionID: "session-b",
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
  it.each(["plugin:event|listen", "main_window_ready"] as const)(
    "fails the activation stream and releases any registered listener when %s fails",
    async (failure) => {
      const error = new Error("Host registration failed");
      const unlistened: unknown[] = [];
      const eventId = 42;
      mockIPC((command, payload) => {
        if (command === failure) throw error;
        if (command === "plugin:event|listen") return eventId;
        if (command === "plugin:event|unlisten") {
          unlistened.push(payload);
          return null;
        }
        throw new Error(`Unexpected command: ${command}`);
      });
      mockWindows("main");
      const notifications = createTauriNativeNotifications({ platform: "macos" });
      const collector = streamCollector(
        notifications.activations(async () => undefined),
        1,
      );
      expect(await rejection(collector.consumed)).toBe(error);
      expect(unlistened).toEqual(
        failure === "main_window_ready" ? [{ event: attentionActivationEvent, eventId }] : [],
      );
    },
  );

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

  it("reports the latest displayed Session when the receiver finishes registering", async () => {
    const registering = registrationSignal<unknown>();
    const release = registrationSignal<undefined>();
    const updated = registrationSignal<undefined>();
    const calls: unknown[] = [];
    const cleanupFailure = vi.fn(async () => undefined);
    mockIPC(
      async (command, payload) => {
        if (command === "register_attention_receiver") {
          registering.signal(payload);
          await release.registered;
        } else if (command === "attention_chat_display") {
          calls.push(payload);
          updated.signal(undefined);
        } else if (command === "unregister_attention_receiver") {
          calls.push(payload);
        } else {
          throw new Error(`Unexpected command: ${command}`);
        }
        return null;
      },
      { shouldMockEvents: true },
    );
    mockWindows("native-dialog-new-chat-123");
    const bridge = createTauriNativeNotifications({ platform: "macos" });
    const first = { chat: { projectID: "project", sessionID: "first" }, pickerVisible: false };
    const next = { chat: { projectID: "project", sessionID: "next" }, pickerVisible: true };
    const away = { chat: null, pickerVisible: false };
    await bridge.reportChatDisplay(first);
    const iterator = Stream.toAsyncIterable(bridge.observe(async () => undefined, cleanupFailure))[
      Symbol.asyncIterator
    ]();
    const pending = iterator.next();
    const initial = await registering.registered;
    try {
      await bridge.reportChatDisplay(next);
      expect(calls).toEqual([]);
      release.signal(undefined);
      await updated.registered;
      await bridge.reportChatDisplay(away);
    } finally {
      release.signal(undefined);
      await iterator.return?.();
      await pending;
    }
    const { key } = z.object({ key: z.uuid() }).parse(initial);
    expect(initial).toEqual({ key, display: first });
    await bridge.reportChatDisplay(first);
    expect(calls).toEqual([{ key, display: next }, { key, display: away }, { key }]);
    expect(cleanupFailure).not.toHaveBeenCalled();
  });

  it("finishes withdrawal and unlistens before closing the activation stream", async () => {
    const ready = registrationSignal<undefined>();
    const withdrawing = registrationSignal<undefined>();
    const release = registrationSignal<undefined>();
    let removed = false;
    mockIPC(async (command, payload) => {
      if (command === "plugin:event|listen") {
        const request = listenRequest(payload);
        if (request === null) throw new Error("Missing listener");
        return request.handler;
      }
      if (command === "main_window_ready") {
        if (z.object({ ready: z.boolean() }).parse(payload).ready) {
          ready.signal(undefined);
        } else {
          withdrawing.signal(undefined);
          await release.registered;
        }
        return null;
      }
      if (command === "plugin:event|unlisten") {
        removed = true;
        return null;
      }
      throw new Error(`Unexpected command: ${command}`);
    });
    mockWindows("main");
    const notifications = createTauriNativeNotifications({ platform: "macos" });
    const iterator = Stream.toAsyncIterable(notifications.activations(async () => undefined))[
      Symbol.asyncIterator
    ]();
    const pending = iterator.next();
    await ready.registered;
    const closed = iterator.return?.().then(() => removed);
    await withdrawing.registered;
    try {
      expect(removed).toBe(false);
      // Let a premature stream close settle while the host still holds the withdrawal.
      await new Promise<void>((resolve) => setTimeout(resolve, 0));
    } finally {
      release.signal(undefined);
    }
    expect(await closed).toBe(true);
    await pending;
  });

  it("withdraws only the old activation listener after an overlapping registration", async () => {
    const first = registrationSignal<string>();
    const second = registrationSignal<string>();
    const release = registrationSignal<undefined>();
    const active = new Set<string>();
    const registration = z.object({ channel: z.object({ notification: z.uuid() }), ready: z.boolean() });
    mockIPC(
      async (command, payload) => {
        if (command !== "main_window_ready") throw new Error(`Unexpected command: ${command}`);
        const { channel, ready } = registration.parse(payload);
        const key = channel.notification;
        if (!ready) {
          active.delete(key);
        } else if (active.size === 0) {
          active.add(key);
          first.signal(key);
          await release.registered;
        } else {
          active.add(key);
          second.signal(key);
        }
        return null;
      },
      { shouldMockEvents: true },
    );
    mockWindows("native-dialog-new-chat-123");
    const bridge = createTauriNativeNotifications({ platform: "macos" });
    const observe = () =>
      Stream.toAsyncIterable(bridge.activations(async () => undefined))[Symbol.asyncIterator]();
    const previous = observe();
    const before = previous.next();
    const oldKey = await first.registered;
    const closing = previous.return?.();
    const current = observe();
    const after = current.next();
    try {
      const currentKey = await second.registered;
      release.signal(undefined);
      await closing;
      await before;
      expect(oldKey).not.toBe(currentKey);
      expect([...active]).toEqual([currentKey]);
    } finally {
      release.signal(undefined);
      await current.return?.();
      await after;
    }
    expect(active.size).toBe(0);
  });

  it("preserves host activation targets and withdraws readiness on teardown", async () => {
    const ready = registrationSignal<undefined>();
    const readiness: unknown[] = [];
    mockIPC(
      (command, payload) => {
        if (command === "main_window_ready") {
          readiness.push(payload);
          ready.signal(undefined);
          return null;
        }
        throw new Error(`Unexpected command: ${command}`);
      },
      { shouldMockEvents: true },
    );
    mockWindows("main");
    const notifications = createTauriNativeNotifications({ platform: "macos" });
    const activations: NativeNotificationActivation[] = [
      { id: "toast", target: sessionA },
      { id: "turn", target: { ...sessionA, action: { kind: "latest" } } },
      { id: "question", target: { ...sessionB, action: { kind: "focus_prompt", toolCallID: "Q2" } } },
      { id: "approval", target: { ...sessionA, action: { kind: "focus_prompt", toolCallID: "A2" } } },
      {
        id: "task-a",
        target: {
          kind: "task_detail",
          taskID: "task-a",
          focus: { kind: "question", askIDs: ["ask-2", "ask-1"] },
        },
      },
    ];
    const collector = streamCollector(
      notifications.activations(async () => undefined),
      activations.length,
    );
    await ready.registered;
    const { channel } = z.object({ channel: z.object({ notification: z.uuid() }) }).parse(readiness[0]);
    expect(readiness).toEqual([{ channel, ready: true }]);
    for (const activation of activations) await emit(attentionActivationEvent, activation);
    expect(await collector.consumed).toEqual(activations);
    expect(readiness).toEqual([
      { channel, ready: true },
      { channel, ready: false },
    ]);
  });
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

  it("uses the host-provided label to create and reuse each Session's window", async () => {
    const dialogSessionA = "11111111-1111-4111-8111-111111111111";
    const dialogSessionB = "22222222-2222-4222-8222-222222222222";
    const createdLabels: string[] = [];
    let windows: string[] = [];
    const labels = new Map([
      [dialogSessionA, "host-label-a"],
      [dialogSessionB, "host-label-b"],
    ]);
    mockIPC(
      async (command, payload) => {
        switch (command) {
          case "native_chat_window_label": {
            const { sessionId } = z.object({ sessionId: z.string() }).parse(payload);
            const label = labels.get(sessionId);
            if (!label) throw new Error("Unexpected Session for chat window");
            return label;
          }
          case "plugin:window|get_all_windows":
            return windows;
          case "plugin:window|scale_factor":
            return 1;
          case "plugin:window|outer_position":
            return { x: 0, y: 0 };
          case "plugin:window|outer_size":
            return { width: 900, height: 700 };
          case "dialog_window_defaults":
            return { transparent: false, minWidth: 420, minHeight: 350 };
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
      chatSessionID: sessionID,
      title: "Shared title",
      route: "/native-dialog/chat",
      params: { projectID: "project-a", sessionID },
    });
    expect(await openNativeDialogWindow(options(dialogSessionA), "macos")).toBe("created");
    expect(createdLabels).toEqual(["host-label-a"]);
    expect(await openNativeDialogWindow(options(dialogSessionA), "macos")).toBe("reused");
    expect(createdLabels).toHaveLength(1);
    expect(await openNativeDialogWindow(options(dialogSessionB), "macos")).toBe("created");
    expect(createdLabels).toEqual([...labels.values()]);
  });
});
