import type { NativeWindowGlassStatus } from "./windowGlass";
export type { NativeWindowGlassStatus } from "./windowGlass";
import { invoke } from "@tauri-apps/api/core";
import { createTauriSpeechBridge, type NativeSpeechBridge } from "./speech";
export type {
  NativeSpeechBridge,
  NativeSpeechCapture,
  NativeSpeechOriginal,
  NativeSpeechOptions,
  NativeSpeechReply,
  NativeMicrophoneEvent,
} from "./speech";
import { listen } from "@tauri-apps/api/event";
import { getCurrentWindow } from "@tauri-apps/api/window";
import { getCurrentWebview } from "@tauri-apps/api/webview";
import { readText, writeText } from "@tauri-apps/plugin-clipboard-manager";
import type * as Stream from "effect/Stream";
import { nativeObservation, type NativeOverflowReporter } from "./observation";

import {
  openNativeDialogWindow,
  type NativeDialogWindowOptions,
  type NativeDialogOpenResult,
} from "./dialogs";
import { createBrowserSettings, createTauriSettings, type DesktopSettingsBridge } from "./desktopSettings";
import {
  createBrowserDirectoryBridge,
  createBrowserFileBridge,
  createTauriDirectoryBridge,
  createTauriFileBridge,
  type NativeDirectoryBridge,
  type NativeFileBridge,
} from "./fileSystem";
import {
  createBrowserCapabilities,
  createTauriCapabilities,
  normalizeNativePlatform,
  type NativeCapabilityState,
  type NativePlatform,
} from "./capabilities";
import {
  createBrowserNativeNotifications,
  createTauriNativeNotifications,
  type NativeNotificationBridge,
} from "./notifications";
import { createBrowserWindowFocusControls, createTauriWindowFocusControls } from "./windowFocus";
import { createBrowserUpdates, createTauriUpdates, type NativeUpdateBridge } from "./updates";
export { nativeObservation, type NativeOverflowReporter } from "./observation";
export type { NativeDialogWindowOptions, NativeDialogOpenResult } from "./dialogs";

export type {
  NativeDirectoryPickerOptions,
  NativeDirectorySelection,
  NativeFilePickerOptions,
  NativeFileSelection,
  NativeFileTarget,
  NativeOutputFile,
} from "./fileSystem";
export type {
  DesktopSelfUpdate,
  DesktopSettings,
  SettingsSnapshot,
  SettingsChange,
  LaunchAppearance,
} from "./desktopSettings";
export { browserSettingsFixture, SettingsCommandError, parseBrowserServerAddress } from "./desktopSettings";
export {
  createBrowserCapabilities,
  createTauriCapabilities,
  normalizeNativePlatform,
  type NativeCapabilityState,
  type NativePlatform,
} from "./capabilities";
export { NativeNotificationIDMapper, type NativeNotificationBackendID } from "./notificationIds";
export {
  createUnavailableNativeNotifications,
  createBrowserNativeNotifications,
  createTauriNativeNotifications,
  validateNativeNotification,
  type NativeNotification,
  type NativeNotificationActivation,
  type NativeNotificationApprovalFocus,
  type NativeNotificationPermission,
  type NativeNotificationQuestionFocus,
  type NativeNotificationTarget,
  type NativeNotificationTaskDetailTarget,
  type NativeNotificationBridge,
  type TauriNativeNotificationOptions,
} from "./notifications";
export {
  createBrowserWindowFocusControls,
  createTauriWindowFocusControls,
  type NativeWindowFocusControls,
} from "./windowFocus";
export {
  createBrowserUpdates,
  createTauriUpdates,
  type NativeUpdateAvailability,
  type NativeUpdateBridge,
  type NativeUpdateDownloadProgress,
} from "./updates";

export type NativeBridge = Readonly<{
  speech: NativeSpeechBridge | null;
  capabilities: NativeCapabilityState;
  clipboard: Readonly<{
    paste: (() => Promise<string | null>) | null;
    writeText(value: string): Promise<void>;
    readText(): Promise<string>;
  }>;
  directories: NativeDirectoryBridge;
  files: NativeFileBridge;
  notifications: NativeNotificationBridge;
  links: Readonly<{
    openExternal(url: string): Promise<void>;
  }>;
  logging: Readonly<{
    append(entry: NativeLogEntry): Promise<void>;
  }>;
  updates: NativeUpdateBridge;
  settings: DesktopSettingsBridge;
  app: Readonly<{
    resolvePlatform(): Promise<NativePlatform>;
    resolveContext(): Promise<NativeContext>;
    isMainWindow(): boolean;
    reloadHome(address: string): void;
  }>;
  window: Readonly<{
    setTitle(title: string): Promise<void>;
    startDragging(): Promise<void>;
    closeCurrent(): Promise<void>;
    isFocused(): Promise<boolean>;
    focusMain(): Promise<void>;
    requestMainNavigation(destination: NativeMainNavigation): Promise<void>;
    mainNavigationRequests(
      reportOverflow: NativeOverflowReporter,
    ): Stream.Stream<NativeMainNavigation, Error>;
    updateHistoryGesturePolicy(policy: NativeHistoryGesturePolicy): Promise<void>;
    historyGestureProgress(
      reportOverflow: NativeOverflowReporter,
    ): Stream.Stream<NativeHistoryGestureProgress, Error>;
    focusChanges(reportOverflow: NativeOverflowReporter): Stream.Stream<boolean, Error>;
    fileDrops(reportOverflow: NativeOverflowReporter): Stream.Stream<readonly string[], Error>;
    setCurrentGlassTint(tint: NativeWindowGlassTint | null): Promise<NativeWindowGlassStatus>;
  }>;
  dialogs: Readonly<{
    openWindow(options: NativeDialogWindowOptions): Promise<NativeDialogOpenResult>;
  }>;
}>;

export type NativeWindowGlassTint = Readonly<{
  red: number;
  green: number;
  blue: number;
  alpha: number;
}>;

export type NativeMainNavigation =
  | Readonly<{ kind: "home" }>
  | Readonly<{ kind: "sessionChat"; projectID: string; sessionID: string }>
  | Readonly<{ kind: "taskDetail"; taskID: string }>;

const mainNavigationEvent = "app://main-navigation";
const historyGestureProgressEvent = "app://history-gesture-progress";

export type NativeHistoryGestureDirection = "back" | "forward";

export type NativeHistoryGestureIntent =
  | Readonly<{ kind: "history"; direction: NativeHistoryGestureDirection }>
  | Readonly<{ kind: "sidebarDismissal" }>;

export type NativeHistoryGestureProgress = Readonly<{
  intent: NativeHistoryGestureIntent;
  progress: number;
  phase: "tracking" | "completed" | "cancelled";
}>;

export type NativeHistoryGesturePolicy = Readonly<{
  overlayPresented: boolean;
  canGoBack: boolean;
  canGoForward: boolean;
  protectedSurfaces: readonly Readonly<{
    x: number;
    y: number;
    width: number;
    height: number;
  }>[];
  sidebar: Readonly<{
    bounds: Readonly<{
      x: number;
      y: number;
      width: number;
      height: number;
    }>;
    closeAvailable: boolean;
  }> | null;
}>;

const nativeWindowGlassTintChannels = ["red", "green", "blue", "alpha"] as const;

export type NativeLogEntry = Readonly<{
  level: "debug" | "info" | "warn" | "error";
  message: string;
  context: Readonly<Record<string, string>>;
  occurredAt: string;
}>;

export type NativeContext = Readonly<{
  debugBuild: boolean;
  serverEndpoint: string;
  platform: NativePlatform;
  homePath: string;
}>;

declare global {
  interface Window {
    __TAURI_INTERNALS__?: unknown;
  }
}

export type BrowserNativeBridgeOptions = Readonly<{
  platform?: NativePlatform | undefined;
  serverEndpoint?: string | undefined;
}>;

export function createBrowserNativeBridge(options: BrowserNativeBridgeOptions = {}): NativeBridge {
  const capabilities = createBrowserCapabilities(options.platform ?? "browser");
  const browserWindowFocus = createBrowserWindowFocusControls();
  return {
    speech: null,
    capabilities,
    clipboard: {
      paste: null,
      async writeText(): Promise<void> {
        throw new Error("Native clipboard is unavailable in this shell.");
      },
      async readText(): Promise<string> {
        throw new Error("Native clipboard is unavailable in this shell.");
      },
    },
    directories: createBrowserDirectoryBridge(),
    files: createBrowserFileBridge(),
    notifications: createBrowserNativeNotifications(),
    links: {
      async openExternal(url: string): Promise<void> {
        window.open(validateExternalUrl(url), "_blank", "noopener,noreferrer");
      },
    },
    logging: {
      async append(): Promise<void> {
        return Promise.resolve();
      },
    },
    updates: createBrowserUpdates(),
    settings: createBrowserSettings(options.serverEndpoint),
    app: {
      isMainWindow: () => !window.location.pathname.startsWith("/native-dialog/"),
      reloadHome: (address) => {
        const url = new URL("/", window.location.href);
        url.searchParams.set("appRpcEndpoint", address);
        window.location.assign(url);
      },
      async resolvePlatform(): Promise<NativePlatform> {
        return capabilities.platform;
      },
      async resolveContext(): Promise<NativeContext> {
        return {
          debugBuild: false,
          serverEndpoint: "ws://127.0.0.1:53082/rpc",
          platform: capabilities.platform,
          homePath: "",
        };
      },
    },
    window: {
      async setTitle(title): Promise<void> {
        document.title = title;
      },
      async startDragging(): Promise<void> {
        return Promise.resolve();
      },
      async closeCurrent(): Promise<void> {
        return Promise.resolve();
      },
      isFocused: browserWindowFocus.isFocused,
      focusMain: browserWindowFocus.focusMain,
      async requestMainNavigation(): Promise<void> {
        throw new Error("Native navigation is unavailable in this shell.");
      },
      mainNavigationRequests: (reportOverflow) =>
        nativeObservation(async () => () => undefined, reportOverflow),
      async updateHistoryGesturePolicy(): Promise<void> {
        return Promise.resolve();
      },
      historyGestureProgress: (reportOverflow) =>
        nativeObservation(async () => () => undefined, reportOverflow),
      focusChanges: browserWindowFocus.focusChanges,
      fileDrops: (reportOverflow) => nativeObservation(async () => () => undefined, reportOverflow),
      async setCurrentGlassTint(): Promise<NativeWindowGlassStatus> {
        return { status: "unsupported", reason: "Native glass is unavailable in the browser." };
      },
    },
    dialogs: {
      async openWindow(): Promise<NativeDialogOpenResult> {
        throw new Error("Native dialog windows are unavailable in this shell.");
      },
    },
  };
}

export function createTauriNativeBridge(platform: NativePlatform = "unknown"): NativeBridge {
  const capabilities = createTauriCapabilities(platform);
  const tauriWindowFocus = createTauriWindowFocusControls();
  return {
    speech: createTauriSpeechBridge(),
    capabilities,
    clipboard: {
      paste: async () => invoke<string | null>("paste_clipboard"),
      async writeText(value: string): Promise<void> {
        await writeText(value);
      },
      async readText(): Promise<string> {
        return readText();
      },
    },
    directories: createTauriDirectoryBridge(),
    files: createTauriFileBridge(),
    notifications: createTauriNativeNotifications({ platform }),
    links: {
      async openExternal(url: string): Promise<void> {
        await invoke("open_external_url", { url: validateExternalUrl(url) });
      },
    },
    logging: {
      async append(entry: NativeLogEntry): Promise<void> {
        await invoke("append_gui_log", { entry: JSON.stringify(entry) });
      },
    },
    updates: createTauriUpdates(async () => invoke<boolean>("self_update_supported")),
    settings: createTauriSettings(),
    app: {
      isMainWindow: () => getCurrentWindow().label === "main",
      reloadHome: () => {
        window.location.assign("/");
      },
      async resolvePlatform(): Promise<NativePlatform> {
        return normalizeNativePlatform(await invoke<string>("resolve_native_platform"));
      },
      async resolveContext(): Promise<NativeContext> {
        return invoke<NativeContext>("resolve_native_context");
      },
    },
    window: {
      async setTitle(title): Promise<void> {
        await getCurrentWindow().setTitle(title);
      },
      async startDragging(): Promise<void> {
        await getCurrentWindow().startDragging();
      },
      async closeCurrent(): Promise<void> {
        await getCurrentWindow().close();
      },
      isFocused: tauriWindowFocus.isFocused,
      focusMain: tauriWindowFocus.focusMain,
      async requestMainNavigation(destination: NativeMainNavigation): Promise<void> {
        await invoke("open_main_window", { destination });
      },
      mainNavigationRequests: (reportOverflow) =>
        nativeObservation(async (handler) => {
          const unlisten = await listen<NativeMainNavigation>(mainNavigationEvent, (event) => {
            handler(event.payload);
          });
          try {
            await invoke("main_window_ready", { channel: "navigation" });
            return unlisten;
          } catch (error) {
            unlisten();
            throw error;
          }
        }, reportOverflow),
      async updateHistoryGesturePolicy(policy): Promise<void> {
        await invoke("update_history_gesture_policy", { policy });
      },
      historyGestureProgress: (reportOverflow) =>
        nativeObservation(
          async (handler) =>
            listen<NativeHistoryGestureProgress>(historyGestureProgressEvent, (event) => {
              handler(event.payload);
            }),
          reportOverflow,
        ),
      focusChanges: tauriWindowFocus.focusChanges,
      fileDrops: (reportOverflow) =>
        nativeObservation(async (handler) => {
          if (platform === "windows") return () => undefined;
          return getCurrentWebview().onDragDropEvent((event) => {
            if (event.payload.type === "drop") {
              handler(event.payload.paths);
            }
          });
        }, reportOverflow),
      async setCurrentGlassTint(tint: NativeWindowGlassTint | null): Promise<NativeWindowGlassStatus> {
        validateNativeWindowGlassTint(tint);
        return invoke<NativeWindowGlassStatus>("set_native_window_glass_tint", {
          label: getCurrentWindow().label,
          tint,
        });
      },
    },
    dialogs: {
      async openWindow(options: NativeDialogWindowOptions): Promise<NativeDialogOpenResult> {
        return openNativeDialogWindow(options);
      },
    },
  };
}

export function createAutoNativeBridge(
  platform: NativePlatform = "unknown",
  browserEndpoint?: string,
): NativeBridge {
  return isTauriRuntime()
    ? createTauriNativeBridge(platform)
    : createBrowserNativeBridge({ platform: "browser", serverEndpoint: browserEndpoint });
}

function isTauriRuntime(): boolean {
  return typeof window !== "undefined" && window.__TAURI_INTERNALS__ !== undefined;
}

function validateExternalUrl(url: string): string {
  const parsed = new URL(url);
  if (!["http:", "https:", "mailto:"].includes(parsed.protocol)) {
    throw new Error("External link protocol is not allowed.");
  }
  return parsed.toString();
}

function validateNativeWindowGlassTint(tint: NativeWindowGlassTint | null): void {
  if (tint === null) {
    return;
  }
  for (const channel of nativeWindowGlassTintChannels) {
    const value = tint[channel];
    if (!Number.isFinite(value) || value < 0 || value > 1) {
      throw new Error(`Native glass tint ${channel} channel must be a finite number from 0 to 1.`);
    }
  }
}
