import { invoke } from "@tauri-apps/api/core";

export type NativeSessionCategory = "main" | "subagent";

export type NativeSessionGroupDisclosure = Readonly<{
  needsAttention: boolean | null;
  active: boolean | null;
  inactive: boolean | null;
}>;

export type NativeSessionGroupDisclosureKey = Readonly<{
  storageNamespace: string;
  projectID: string;
  category: NativeSessionCategory;
}>;

export type NativeSessionGroupDisclosureBridge = Readonly<{
  read(key: NativeSessionGroupDisclosureKey): Promise<NativeSessionGroupDisclosure | null>;
  write(
    key: NativeSessionGroupDisclosureKey,
    disclosure: NativeSessionGroupDisclosure,
  ): Promise<void> | undefined;
}>;

export function createBrowserSessionGroupDisclosure(): NativeSessionGroupDisclosureBridge {
  const entries = new Map<string, NativeSessionGroupDisclosure>();
  return {
    async read(key) {
      return entries.get(storageKey(key)) ?? null;
    },
    write(key, disclosure) {
      entries.set(storageKey(key), disclosure);
      return undefined;
    },
  };
}

export function createTauriSessionGroupDisclosure(): NativeSessionGroupDisclosureBridge {
  let writes: Promise<void> = Promise.resolve();
  return {
    async read(key) {
      await writes;
      return invoke<NativeSessionGroupDisclosure | null>("read_session_group_disclosure", {
        key: nativeDisclosureKey(key),
      });
    },
    async write(key, disclosure) {
      const next = writes.then(async () => {
        await invoke("write_session_group_disclosure", { key: nativeDisclosureKey(key), disclosure });
      });
      writes = next.catch(() => undefined);
      return next;
    },
  };
}

function nativeDisclosureKey({ projectID, storageNamespace, category }: NativeSessionGroupDisclosureKey) {
  return { projectId: projectID, storageNamespace, category };
}

function storageKey(key: NativeSessionGroupDisclosureKey): string {
  return JSON.stringify([key.storageNamespace, key.projectID, key.category]);
}
