import { invoke } from "@tauri-apps/api/core";
import { LogicalPosition } from "@tauri-apps/api/dpi";
import { WebviewWindow } from "@tauri-apps/api/webviewWindow";
import { getCurrentWindow } from "@tauri-apps/api/window";
import type { NativeWindowGlassStatus } from "./windowGlass";
import { appendTauriWarning } from "./logging";

export type NativeDialogWindowOptions = Readonly<{
  label: string;
  title: string;
  route: string;
  params: Readonly<Record<string, string>>;
  initialWidth?: number;
  initialHeight?: number;
  maximizable?: boolean;
  resizable?: boolean;
  chrome?: "app" | "dialog";
}>;

export type NativeDialogOpenResult = "created" | "reused";

export function nativeChatDialogLabel(sessionID: string): string {
  return `chat-${sessionID}`;
}

export function nativeDialogWindowLabel(label: string): string {
  return label.startsWith("native-dialog-") ? label : `native-dialog-${label}`;
}

export async function openNativeDialogWindow(
  options: NativeDialogWindowOptions,
): Promise<NativeDialogOpenResult> {
  const url = routeWithParams(options.route, options.params);
  const label = nativeDialogWindowLabel(options.label);
  const existing = await WebviewWindow.getByLabel(label);
  if (existing !== null) {
    await bringDialogToFront(existing);
    return "reused";
  }
  const placement = await centeredOnCurrentWindow(options);
  const appearance = await invoke<{ transparency: boolean; lowPower: boolean } | null>(
    "desktop_launch_appearance",
  );
  await new Promise<void>((resolve, reject) => {
    const window = new WebviewWindow(label, {
      alwaysOnTop: false,
      center: false,
      closable: true,
      decorations: true,
      focus: false,
      height: placement.height,
      hiddenTitle: true,
      maximizable: options.maximizable ?? false,
      preventOverflow: true,
      resizable: options.resizable ?? false,
      shadow: true,
      skipTaskbar: false,
      title: options.title,
      titleBarStyle: "overlay",
      trafficLightPosition:
        options.chrome === "app" ? new LogicalPosition(12, 22) : new LogicalPosition(20, 18),
      transparent: appearance !== null && appearance.transparency && !appearance.lowPower,
      url,
      visible: false,
      width: placement.width,
      x: placement.x,
      y: placement.y,
    });
    window
      .once("tauri://created", () => {
        prepareNativeDialogWindow(label, window).then(resolve, reject);
      })
      .catch(reject);
    window
      .once("tauri://error", (event) => {
        reject(new Error(String(event.payload)));
      })
      .catch(reject);
  });
  return "created";
}

async function centeredOnCurrentWindow(options: NativeDialogWindowOptions): Promise<
  Readonly<{
    height: number;
    width: number;
    x: number;
    y: number;
  }>
> {
  const parent = getCurrentWindow();
  const scaleFactor = await parent.scaleFactor();
  const parentPosition = await parent.outerPosition();
  const parentSize = await parent.outerSize();
  const width = options.initialWidth ?? 520;
  const height = options.initialHeight ?? 360;
  const parentX = parentPosition.x / scaleFactor;
  const parentY = parentPosition.y / scaleFactor;
  const parentWidth = parentSize.width / scaleFactor;
  const parentHeight = parentSize.height / scaleFactor;
  return {
    height,
    width,
    x: Math.round(parentX + (parentWidth - width) / 2),
    y: Math.round(parentY + (parentHeight - height) / 2),
  };
}

async function prepareNativeDialogWindow(label: string, window: WebviewWindow): Promise<void> {
  try {
    await applyNativeWindowGlass(label);
  } catch (error) {
    void appendDialogGlassWarning(label, error);
  } finally {
    await bringDialogToFront(window);
  }
}

async function applyNativeWindowGlass(label: string): Promise<NativeWindowGlassStatus> {
  return invoke<NativeWindowGlassStatus>("apply_native_window_glass", { label });
}

async function appendDialogGlassWarning(label: string, error: unknown): Promise<void> {
  try {
    await appendTauriWarning("Native dialog glass application failed.", error, { label });
  } catch {
    return;
  }
}

async function bringDialogToFront(window: WebviewWindow): Promise<void> {
  await window.show();
  await window.unminimize();
  await window.setFocus();
}

function routeWithParams(route: string, params: Readonly<Record<string, string>>): string {
  const search = new URLSearchParams();
  for (const [key, value] of Object.entries(params)) {
    search.set(key, value);
  }
  const suffix = search.size > 0 ? `?${search.toString()}` : "";
  return `${route}${suffix}`;
}
