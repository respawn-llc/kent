import { invoke } from "@tauri-apps/api/core";

export type NativeDirectoryPickerOptions = Readonly<{
  title: string;
}>;

export type NativeDirectorySelection = Readonly<{
  path: string;
}> | null;

export type NativeFilePickerOptions = Readonly<{
  title: string;
}>;

export type NativeFileSelection = Readonly<{
  path: string;
}> | null;

export type NativeFileTarget = Readonly<{
  path: string;
  basePath?: string | undefined;
}>;

type NativeOutputFileTarget = Readonly<{ parameterValue: string }> | Readonly<{ fileUrl: string }>;

type NativeOutputFileOutcome =
  | Readonly<{ kind: "unavailable" | "missing" | "file" | "preview_ineligible" }>
  | Readonly<{ kind: "preview_failed"; diagnostic: string }>;

export type NativeOutputFile =
  NativeOutputFileOutcome | Readonly<{ kind: "image"; url: string; release(): void }>;

export type NativeDirectoryBridge = Readonly<{
  selectDirectory(options: NativeDirectoryPickerOptions): Promise<NativeDirectorySelection>;
}>;

export type NativeFileBridge = Readonly<{
  loadOutputFile(value: string): Promise<NativeOutputFile>;
  selectFile(options: NativeFilePickerOptions): Promise<NativeFileSelection>;
  fileAvailable(target: NativeFileTarget): Promise<boolean>;
  openFile(target: NativeFileTarget): Promise<void>;
  openDefault(target: NativeFileTarget | NativeOutputFileTarget): Promise<void>;
}>;

export function createBrowserDirectoryBridge(): NativeDirectoryBridge {
  return {
    async selectDirectory(): Promise<NativeDirectorySelection> {
      throw new Error("Directory selection is unavailable in this shell.");
    },
  };
}

export function createBrowserFileBridge(): NativeFileBridge {
  return {
    async loadOutputFile() {
      return { kind: "unavailable" };
    },
    async selectFile(): Promise<NativeFileSelection> {
      throw new Error("File selection is unavailable in this shell.");
    },
    async fileAvailable(): Promise<boolean> {
      return false;
    },
    async openFile(): Promise<void> {
      throw new Error("File opening is unavailable in this shell.");
    },
    async openDefault(): Promise<void> {
      throw new Error("File opening is unavailable in this shell.");
    },
  };
}

export function createTauriDirectoryBridge(): NativeDirectoryBridge {
  return {
    async selectDirectory(options: NativeDirectoryPickerOptions): Promise<NativeDirectorySelection> {
      const path = await invoke<string | null>("select_directory", { title: options.title });
      return path === null ? null : { path };
    },
  };
}

export function createTauriFileBridge(): NativeFileBridge {
  return {
    async loadOutputFile(value) {
      const result = await invoke<NativeOutputFileOutcome | ArrayBuffer>("load_output_file", { value });
      if (!(result instanceof ArrayBuffer)) return result;
      try {
        const url = URL.createObjectURL(new Blob([result]));
        return {
          kind: "image",
          url,
          release: () => {
            URL.revokeObjectURL(url);
          },
        };
      } catch (cause) {
        return { kind: "preview_failed", diagnostic: String(cause) };
      }
    },
    async selectFile(options: NativeFilePickerOptions): Promise<NativeFileSelection> {
      const path = await invoke<string | null>("select_file", { title: options.title });
      return path === null ? null : { path };
    },
    async fileAvailable(target: NativeFileTarget): Promise<boolean> {
      return invoke<boolean>("file_available", {
        basePath: target.basePath ?? "",
        path: target.path,
      });
    },
    async openFile(target: NativeFileTarget): Promise<void> {
      await invoke("open_file_path", {
        basePath: target.basePath ?? "",
        path: target.path,
      });
    },
    async openDefault(target): Promise<void> {
      await invoke("open_file_default", { target });
    },
  };
}
