import { invoke } from "@tauri-apps/api/core";
import { getCurrentWebviewWindow } from "@tauri-apps/api/webviewWindow";
import {
  isPermissionGranted as tauriIsPermissionGranted,
  requestPermission as tauriRequestPermission,
} from "@tauri-apps/plugin-notification";
import { z } from "zod";
import type * as Stream from "effect/Stream";
import { nativeObservation, type NativeOverflowReporter } from "./observation";

import { tauriPlatformSupportsNativeNotifications, type NativePlatform } from "./capabilities";
import { NativeNotificationIDMapper } from "./notificationIds";
import { nativeChatDialogLabel, nativeDialogWindowLabel } from "./dialogs";
import { appendTauriWarning } from "./logging";

export type NativeNotificationPermission = "denied" | "granted" | "prompt" | "unsupported";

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

export type NativeNotificationSessionTarget = Readonly<{
  kind: "session_prompt";
  projectID: string;
  sessionID: string;
  action: SessionNotificationAction;
}>;

export type SessionNotificationAction =
  Readonly<{ kind: "latest" }> | Readonly<{ kind: "focus_prompt"; toolCallID: string }>;

export type NativeNotification = Readonly<{
  id: string;
  title: string;
  body?: string;
  target: NativeNotificationTarget;
}>;

export type NativeNotificationActivation = Readonly<{
  id: string;
  target: NativeNotificationTarget;
}>;

export type NativeNotificationRemovalReason = "focus_changed";

export type NativeNotificationBridge = Readonly<{
  permissionState(): Promise<NativeNotificationPermission>;
  requestPermission(): Promise<NativeNotificationPermission>;
  notify(message: NativeNotification): Promise<void>;
  activations(reportOverflow: NativeOverflowReporter): Stream.Stream<NativeNotificationActivation, Error>;
  removeActive(id: string, reason?: NativeNotificationRemovalReason): Promise<void>;
}>;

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

type TauriNotificationRequest = Readonly<{
  backendId: number;
  id: string;
  title: string;
  body?: string;
  target: NativeNotificationTarget;
}>;

type TauriNotificationBackend = Readonly<{
  isPermissionGranted(): Promise<boolean>;
  requestPermission(): Promise<NotificationPermission>;
  send(notification: TauriNotificationRequest): Promise<void>;
  onActivated(handler: (activation: NativeNotificationActivation) => void): Promise<() => void>;
  removeActive(backendID: number, reason?: NativeNotificationRemovalReason): Promise<void>;
}>;

const tauriActivationEvent = "app://attention-notification-activated";

export function createUnavailableNativeNotifications(): NativeNotificationBridge {
  return {
    async permissionState(): Promise<NativeNotificationPermission> {
      return "unsupported";
    },
    async requestPermission(): Promise<NativeNotificationPermission> {
      return "unsupported";
    },
    async notify(): Promise<void> {
      throw new Error("Native notifications are unavailable in this shell.");
    },
    activations: (reportOverflow) => nativeObservation(async () => () => undefined, reportOverflow),
    async removeActive(): Promise<void> {
      return Promise.resolve();
    },
  };
}

export type TauriNativeNotificationOptions = Readonly<{
  platform: NativePlatform;
  backend?: TauriNotificationBackend;
}>;

export function createTauriNativeNotifications(
  options: TauriNativeNotificationOptions,
): NativeNotificationBridge {
  if (!tauriPlatformSupportsNativeNotifications(options.platform)) {
    return createUnavailableNativeNotifications();
  }
  return createTauriDesktopNativeNotifications(
    options.backend ?? defaultTauriNotificationBackend(options.platform),
  );
}

export function createBrowserNativeNotifications(
  runtime: WebNotificationRuntime = globalWebNotificationRuntime(),
): NativeNotificationBridge {
  return createWebNativeNotifications(runtime);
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

function createWebNativeNotifications(runtime: WebNotificationRuntime): NativeNotificationBridge {
  const handlers = new Set<(activation: NativeNotificationActivation) => void>();
  const activeNotifications = new Map<string, WebNotificationInstance>();
  const mapper = new NativeNotificationIDMapper();
  return {
    async permissionState(): Promise<NativeNotificationPermission> {
      return readWebPermission(runtime.notification);
    },
    async requestPermission(): Promise<NativeNotificationPermission> {
      if (runtime.notification === null) {
        return "unsupported";
      }
      return webPermission(await runtime.notification.requestPermission());
    },
    async notify(message: NativeNotification): Promise<void> {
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
      };
      activeNotifications.get(message.id)?.close();
      mapper.resolveBackendID(message.id);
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
    },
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

function createTauriDesktopNativeNotifications(backend: TauriNotificationBackend): NativeNotificationBridge {
  const mapper = new NativeNotificationIDMapper();
  return {
    async permissionState(): Promise<NativeNotificationPermission> {
      return (await backend.isPermissionGranted()) ? "granted" : "prompt";
    },
    async requestPermission(): Promise<NativeNotificationPermission> {
      return webPermission(await backend.requestPermission());
    },
    async notify(message: NativeNotification): Promise<void> {
      validateNativeNotification(message);
      if (!(await backend.isPermissionGranted())) {
        throw new Error("Native notification permission is not granted.");
      }
      await backend.send({
        backendId: mapper.resolveBackendID(message.id),
        ...(message.body === undefined ? {} : { body: message.body }),
        id: message.id,
        target: message.target,
        title: message.title,
      });
    },
    activations: (reportOverflow) => nativeObservation(backend.onActivated, reportOverflow),
    async removeActive(id: string, ...reason: [NativeNotificationRemovalReason?]): Promise<void> {
      await backend.removeActive(mapper.resolveBackendID(id), ...reason);
    },
  };
}

function defaultTauriNotificationBackend(platform: NativePlatform): TauriNotificationBackend {
  const setReady = async (ready: boolean) => invoke("main_window_ready", { channel: "notification", ready });
  return {
    isPermissionGranted: tauriIsPermissionGranted,
    async onActivated(handler: (activation: NativeNotificationActivation) => void): Promise<() => void> {
      const current = getCurrentWebviewWindow();
      const unlisten = await current.listen<unknown>(tauriActivationEvent, (event) => {
        handler(nativeNotificationActivation(event.payload));
      });
      try {
        await setReady(true);
        return () => {
          void setReady(false)
            .catch(async (error: unknown) =>
              appendTauriWarning("Clearing native notification readiness failed.", error, {
                label: current.label,
              }),
            )
            .finally(unlisten);
        };
      } catch (error) {
        unlisten();
        throw error;
      }
    },
    async removeActive(backendID: number, reason?: NativeNotificationRemovalReason): Promise<void> {
      await invoke("remove_attention_notification", {
        backendId: backendID,
        ...(platform === "macos" && reason !== undefined ? { reason } : {}),
      });
    },
    requestPermission: tauriRequestPermission,
    async send(notification: TauriNotificationRequest): Promise<void> {
      const { target } = notification;
      await invoke("send_attention_notification", {
        notification: {
          ...notification,
          target:
            platform === "macos" && target.kind === "session_prompt"
              ? { ...target, windowLabel: nativeDialogWindowLabel(nativeChatDialogLabel(target.sessionID)) }
              : target,
        },
      });
    },
  };
}

const nonEmptyID = z.string().min(1);

const nativeNotificationActivationSchema = z.object({
  id: nonEmptyID,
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
      action: z.discriminatedUnion("kind", [
        z.object({ kind: z.literal("latest") }),
        z.object({ kind: z.literal("focus_prompt"), toolCallID: nonEmptyID }),
      ]),
    }),
  ]),
});

function nativeNotificationActivation(value: unknown): NativeNotificationActivation {
  const parsed = nativeNotificationActivationSchema.safeParse(value);
  if (!parsed.success) {
    throw new Error(`Native notification activation payload is invalid: ${parsed.error.message}`);
  }
  return parsed.data;
}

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
