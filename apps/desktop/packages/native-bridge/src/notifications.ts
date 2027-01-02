import { invoke } from "@tauri-apps/api/core";
import * as Effect from "effect/Effect";
import { getCurrentWebviewWindow } from "@tauri-apps/api/webviewWindow";
import { z } from "zod";
import * as Stream from "effect/Stream";
import { nativeObservation, type NativeOverflowReporter } from "./observation";
import { appendTauriWarning } from "./logging";

import { tauriPlatformSupportsNativeNotifications, type NativePlatform } from "./capabilities";

const nativeNotificationPermissionSchema = z.enum(["denied", "granted", "prompt", "unsupported"]);

export type NativeNotificationPermission = z.infer<typeof nativeNotificationPermissionSchema>;

export type NativeNotificationQuestionFocus = Readonly<{
  kind: "question";
  askIDs: readonly [string, ...string[]];
}>;

export type NativeNotificationApprovalFocus = Readonly<{
  kind: "approval";
  approvalID: string;
}>;

export type NativeNotificationInterruptedCurrentNodeFocus = Readonly<{
  kind: "interrupted_current_node";
}>;

export type NativeNotificationTaskDetailTarget = Readonly<{
  kind: "task_detail";
  taskID: string;
  focus:
    | NativeNotificationQuestionFocus
    | NativeNotificationApprovalFocus
    | NativeNotificationInterruptedCurrentNodeFocus;
}>;

export type NativeNotificationTarget = NativeNotificationTaskDetailTarget | NativeNotificationSessionTarget;

export type NativeNotificationSessionTarget = DisplayedChat &
  Readonly<{
    kind: "session_prompt";
    action?: SessionNotificationAction | undefined;
  }>;

export type SessionNotificationAction = z.infer<typeof sessionNotificationActionSchema>;

export type NativeNotification = NativeNotificationActivation &
  Readonly<{
    title: string;
    body?: string;
  }>;

export type NativeNotificationActivation = Readonly<{
  id: string;
  target: NativeNotificationTarget;
  questionBatchNotificationID?: string | undefined;
}>;

export type DisplayedChat = Readonly<{ projectID: string; sessionID: string }>;

type NotificationCommands = Readonly<{
  permissionState(): Promise<NativeNotificationPermission>;
  requestPermission(): Promise<NativeNotificationPermission>;
  activations(reportOverflow: NativeOverflowReporter): Stream.Stream<NativeNotificationActivation, Error>;
  notifyManualCompaction(chat: DisplayedChat, copy: Readonly<{ title: string; body: string }>): Promise<void>;
}>;

export type BrowserNotificationBridge = NotificationCommands &
  Readonly<{
    notify(message: NativeNotification): Promise<void>;
    removeActive(id: string): Promise<void>;
  }>;

export type AttentionWindowEvent = z.infer<typeof attentionWindowEventSchema>;

export type AttentionToast = NativeNotificationActivation &
  Readonly<{
    presentation: string;
    persistent: boolean;
    title: string;
    body: string | null;
    danger: boolean;
  }>;

type ChatDisplay = Readonly<{ chat: DisplayedChat | null; pickerVisible: boolean }>;

export type TauriAttentionBridge = NotificationCommands &
  Readonly<{
    observe(
      reportOverflow: NativeOverflowReporter,
      reportCleanupFailure: (cause: unknown) => Promise<void>,
    ): Stream.Stream<AttentionWindowEvent, Error>;
    reportChatDisplay(display: ChatDisplay): Promise<void>;
    retryObservation(): Promise<void>;
    closeToast(alert: AttentionToast, clicked: boolean): Promise<void>;
  }>;

export type NativeNotificationBridge = BrowserNotificationBridge | TauriAttentionBridge;

type WebNotificationInstance = Readonly<{
  close(): void;
}> & {
  onclick?: ((event: Event) => void) | null;
};

interface WebNotificationConstructor {
  permission: NotificationPermission;
  requestPermission(): Promise<NotificationPermission>;
  new (title: string, options?: NotificationOptions): WebNotificationInstance;
}

type WebNotificationRuntime = Readonly<{
  notification: WebNotificationConstructor | null;
  focusWindow(): void;
}>;

const tauriActivationEvent = "app://attention-notification-activated";

export function createBrowserNativeNotifications(
  runtime: WebNotificationRuntime = globalWebNotificationRuntime(),
): BrowserNotificationBridge {
  const handlers = new Set<(activation: NativeNotificationActivation) => void>();
  const activeNotifications = new Map<string, WebNotificationInstance>();
  async function notify(message: NativeNotification): Promise<void> {
    validateNativeNotification(message);
    if (runtime.notification === null) {
      throw new Error("Native notifications are unavailable in this shell.");
    }
    const NotificationConstructor = runtime.notification;
    const permission = readWebPermission(NotificationConstructor);
    if (permission !== "granted") {
      throw new Error(`Native notification permission is ${permission}.`);
    }
    const activation: NativeNotificationActivation = {
      id: message.id,
      target: message.target,
      ...(message.questionBatchNotificationID === undefined
        ? {}
        : { questionBatchNotificationID: message.questionBatchNotificationID }),
    };
    activeNotifications.get(message.id)?.close();
    const notification = new NotificationConstructor(message.title, {
      ...(message.body === undefined ? {} : { body: message.body }),
      data: activation,
      requireInteraction: true,
      tag: message.id,
    });
    activeNotifications.set(message.id, notification);
    notification.onclick = () => {
      runtime.focusWindow();
      activeNotifications.get(message.id)?.close();
      activeNotifications.delete(message.id);
      handlers.forEach((handler) => {
        handler(activation);
      });
    };
  }
  return {
    async permissionState(): Promise<NativeNotificationPermission> {
      return readWebPermission(runtime.notification);
    },
    async requestPermission(): Promise<NativeNotificationPermission> {
      if (runtime.notification === null) return "unsupported";
      return webPermission(await runtime.notification.requestPermission());
    },
    notify,
    notifyManualCompaction: async (chat, copy) =>
      notify({ id: `compaction:${chat.sessionID}`, ...copy, target: { kind: "session_prompt", ...chat } }),
    activations: (reportOverflow) =>
      nativeObservation(async (handler) => {
        handlers.add(handler);
        return () => {
          handlers.delete(handler);
        };
      }, reportOverflow),
    async removeActive(id: string): Promise<void> {
      activeNotifications.get(id)?.close();
      activeNotifications.delete(id);
    },
  };
}

export function validateNativeNotification(message: NativeNotification): void {
  if (message.id.length === 0) {
    throw new Error("Native notification id must be a non-empty string.");
  }
  if (message.title.length === 0) {
    throw new Error("Native notification title must be a non-empty string.");
  }
  if (message.body?.length === 0) {
    throw new Error("Native notification body must be a non-empty string.");
  }
}

export function createTauriNativeNotifications({
  platform,
}: Readonly<{ platform: NativePlatform }>): TauriAttentionBridge {
  const supported = tauriPlatformSupportsNativeNotifications(platform);
  let display: ChatDisplay | null = null;
  let receiver: string | undefined;
  return {
    async permissionState(): Promise<NativeNotificationPermission> {
      if (!supported) return "unsupported";
      return nativeNotificationPermissionSchema.parse(
        await invoke("attention_notification_permission_state"),
      );
    },
    async requestPermission(): Promise<NativeNotificationPermission> {
      if (!supported) return "unsupported";
      return nativeNotificationPermissionSchema.parse(
        await invoke("request_attention_notification_permission"),
      );
    },
    async notifyManualCompaction(chat, copy): Promise<void> {
      await invoke("notify_manual_compaction", { chat, ...copy });
    },
    activations: (reportOverflow) =>
      nativeObservation(async (handler) => {
        const current = getCurrentWebviewWindow();
        const channel = { notification: crypto.randomUUID() };
        const unlisten = await current.listen<unknown>(tauriActivationEvent, (event) => {
          handler(nativeNotificationActivationSchema.parse(event.payload));
        });
        const setReady = async (ready: boolean): Promise<void> => {
          await invoke("main_window_ready", { channel, ready });
        };
        try {
          await setReady(true);
          return async () =>
            setReady(false)
              .catch(async (error: unknown) =>
                appendTauriWarning("Clearing native notification readiness failed.", error, {
                  label: current.label,
                }),
              )
              .finally(unlisten);
        } catch (error) {
          await Promise.resolve().then(unlisten);
          throw error;
        }
      }, reportOverflow),
    observe: (reportOverflow, reportCleanupFailure) =>
      nativeObservation<unknown>(async (emit) => {
        const key = crypto.randomUUID();
        const unlisten = await getCurrentWebviewWindow().listen<unknown>(key, ({ payload }) => {
          emit(payload);
        });
        const initialDisplay = display;
        const unregister = async () => {
          if (receiver === key) receiver = undefined;
          const results = await Promise.allSettled([
            invoke("unregister_attention_receiver", { key }),
            Promise.resolve().then(unlisten),
          ]);
          for (const result of results) {
            if (result.status === "rejected") await reportCleanupFailure(result.reason);
          }
        };
        try {
          await invoke("register_attention_receiver", { key, display: initialDisplay });
          receiver = key;
          if (display !== initialDisplay) await invoke("attention_chat_display", { key, display });
          return unregister;
        } catch (error) {
          await unregister();
          throw error;
        }
      }, reportOverflow).pipe(
        Stream.mapEffect((payload) =>
          Effect.try({
            try: () => attentionWindowEventSchema.parse(payload),
            catch: () => new Error("Invalid attention window event"),
          }),
        ),
      ),
    async reportChatDisplay(current): Promise<void> {
      display = current;
      if (receiver !== undefined) await invoke("attention_chat_display", { key: receiver, display });
    },
    async retryObservation(): Promise<void> {
      await invoke("retry_attention_observation");
    },
    async closeToast({ id, target, questionBatchNotificationID, presentation }, clicked): Promise<void> {
      if (receiver === undefined) return;
      await invoke("attention_toast_closed", {
        key: receiver,
        activation: { id, target, questionBatchNotificationID },
        presentation,
        clicked,
      });
    },
  };
}

const nonEmptyID = z.string().min(1);

const sessionNotificationActionSchema = z.discriminatedUnion("kind", [
  z.object({ kind: z.literal("latest") }),
  z.object({ kind: z.literal("focus_prompt"), toolCallID: nonEmptyID }),
]);

const nativeNotificationActivationSchema = z.object({
  id: nonEmptyID,
  questionBatchNotificationID: z.uuidv4().optional(),
  target: z.discriminatedUnion("kind", [
    z.object({
      kind: z.literal("task_detail"),
      taskID: nonEmptyID,
      focus: z.discriminatedUnion("kind", [
        z.object({
          kind: z.literal("question"),
          askIDs: z.tuple([nonEmptyID]).rest(nonEmptyID),
        }),
        z.object({
          kind: z.literal("approval"),
          approvalID: nonEmptyID,
        }),
        z.object({
          kind: z.literal("interrupted_current_node"),
        }),
      ]),
    }),
    z.object({
      kind: z.literal("session_prompt"),
      projectID: nonEmptyID,
      sessionID: nonEmptyID,
      action: sessionNotificationActionSchema.optional(),
    }),
  ]),
});

const attentionToastSchema = nativeNotificationActivationSchema.extend({
  presentation: nonEmptyID,
  persistent: z.boolean(),
  title: z.string().min(1),
  body: z.string().min(1).nullable(),
  danger: z.boolean(),
});

const attentionFailureSchema = z.discriminatedUnion("kind", [
  z.object({
    kind: z.literal("completion"),
    code: z.int(),
    message: nonEmptyID,
    transcriptCloseReason: z.int().nullable(),
  }),
  z.object({
    kind: z.enum([
      "start",
      "onboarding_required",
      "activation_failed",
      "handshake",
      "transport",
      "closed",
      "setup_timeout",
      "identity_mismatch",
      "socket",
      "invalid_frame",
    ]),
  }),
]);

const attentionWindowEventSchema = z.discriminatedUnion("kind", [
  z.object({ kind: z.literal("display"), alert: attentionToastSchema }),
  z.object({ kind: z.literal("dismiss"), presentation: nonEmptyID }),
  z.object({ kind: z.literal("failed"), failure: attentionFailureSchema }),
  z.object({ kind: z.literal("invalidate") }),
]);

function readWebPermission(notification: WebNotificationConstructor | null): NativeNotificationPermission {
  if (notification === null) {
    return "unsupported";
  }
  return webPermission(notification.permission);
}

function webPermission(permission: NotificationPermission): NativeNotificationPermission {
  if (permission === "default") {
    return "prompt";
  }
  return permission;
}

function globalWebNotificationRuntime(): WebNotificationRuntime {
  return {
    notification: "Notification" in globalThis ? globalThis.Notification : null,
    focusWindow() {
      if (typeof window !== "undefined") {
        window.focus();
      }
    },
  };
}
