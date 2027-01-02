import { invoke } from "@tauri-apps/api/core";

export type NativeLogEntry = Readonly<{
  level: "debug" | "info" | "warn" | "error";
  message: string;
  context: Readonly<Record<string, string>>;
  occurredAt: string;
}>;

export async function appendTauriLog(entry: NativeLogEntry): Promise<void> {
  await invoke("append_gui_log", { entry: JSON.stringify(entry) });
}

export async function appendTauriWarning(
  message: string,
  error: unknown,
  context: Readonly<Record<string, string>>,
): Promise<void> {
  await appendTauriLog({
    context: { ...context, error: error instanceof Error ? error.message : String(error) },
    level: "warn",
    message,
    occurredAt: new Date().toISOString(),
  });
}
