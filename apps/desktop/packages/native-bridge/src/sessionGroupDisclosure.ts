import { invoke } from "@tauri-apps/api/core";

export type NativeSessionCategory = "main" | "subagent";

export type NativeSessionGroupDisclosure = Readonly<{
  needsAttention: boolean;
  active: boolean;
  inactive: boolean;
}>;

export type NativeSessionGroupDisclosureKey = Readonly<{
  storageNamespace: string;
  projectID: string;
  category: NativeSessionCategory;
}>;

export type NativeSessionGroupDisclosureBridge = Readonly<{
  read(key: NativeSessionGroupDisclosureKey): Promise<NativeSessionGroupDisclosure | null>;
  write(key: NativeSessionGroupDisclosureKey, disclosure: NativeSessionGroupDisclosure): Promise<void>;
}>;

export function createBrowserSessionGroupDisclosure(): NativeSessionGroupDisclosureBridge {
  const entries = new Map<string, NativeSessionGroupDisclosure>();
  return {
    async read(key) {
      return entries.get(storageKey(key)) ?? null;
    },
    async write(key, disclosure) {
      entries.set(storageKey(key), disclosure);
    },
  };
}

export function createTauriSessionGroupDisclosure(): NativeSessionGroupDisclosureBridge {
  let writes: Promise<void> = Promise.resolve();
  return {
    async read(key) {
      await writes;
      return invoke<NativeSessionGroupDisclosure | null>("read_session_group_disclosure", { key });
    },
    async write(key, disclosure) {
      const next = writes.then(async () => {
        await invoke("write_session_group_disclosure", { key, disclosure });
      });
      writes = next.catch(() => undefined);
      return next;
    },
  };
}

function storageKey(key: NativeSessionGroupDisclosureKey): string {
  return JSON.stringify([key.storageNamespace, key.projectID, key.category]);
}
