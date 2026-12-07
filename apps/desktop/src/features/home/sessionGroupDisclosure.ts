import { useEffect, useLayoutEffect, useMemo, useReducer } from "react";

import type { SessionCategory, SessionGroup, SessionGroupEntryVersion } from "@/api";
import { useAppServices, type AppLogger } from "@/app-facade";

export type SessionGroupDisclosure = Readonly<Record<SessionGroup, boolean>>;
export type SessionGroupPresence = Readonly<Record<SessionGroup, boolean | undefined>>;

const firstVisitDisclosure: SessionGroupDisclosure = {
  needs_attention: true,
  active: true,
  inactive: false,
};

type DisclosureScope = Readonly<{ projectID: string; category: SessionCategory; enabled: boolean }>;
type DisclosureServices = Pick<
  ReturnType<typeof useAppServices>,
  "logger" | "nativeBridge" | "storageNamespace"
>;
interface DisclosureVisit {
  disclosure: SessionGroupDisclosure;
  loaded: boolean;
  initialized: boolean;
  changes: Partial<Record<SessionGroup, boolean>>;
  accountedVersion: SessionGroupEntryVersion | null;
  disposed: boolean;
}

export function useSessionGroupDisclosure(
  input: Readonly<{
    projectID: string;
    category: SessionCategory;
    enabled: boolean;
    presence: SessionGroupPresence;
    settled: boolean;
    attentionVersion: SessionGroupEntryVersion | undefined;
  }>,
) {
  const { projectID, category, enabled, presence, settled, attentionVersion } = input;
  const { logger, nativeBridge, storageNamespace } = useAppServices();
  const [, render] = useReducer((value: number) => value + 1, 0);
  const actions = useMemo(
    () =>
      createDisclosureVisit(
        { projectID, category, enabled },
        { logger, nativeBridge, storageNamespace },
        render,
      ),
    [category, enabled, logger, nativeBridge, projectID, storageNamespace],
  );
  const snapshot = actions.snapshot();

  useEffect(() => (enabled ? actions.mount() : undefined), [actions, enabled]);

  useLayoutEffect(() => {
    if (enabled && attentionVersion !== undefined) actions.applyPageVersion(attentionVersion);
  }, [actions, attentionVersion, enabled]);

  useLayoutEffect(() => {
    if (enabled && settled) actions.initialize(presence);
  }, [actions, enabled, presence, settled, snapshot.ready]);

  return {
    ...snapshot,
    toggle: actions.toggle,
    recordEntry: actions.recordEntry,
  } as const;
}

function createDisclosureVisit(
  { projectID, category, enabled }: DisclosureScope,
  { logger, nativeBridge, storageNamespace }: DisclosureServices,
  render: () => void,
) {
  const namespace = storageNamespace?.identity;
  const visit: DisclosureVisit = {
    disclosure: firstVisitDisclosure,
    loaded: false,
    initialized: false,
    changes: {},
    accountedVersion: null,
    disposed: false,
  };
  const memoryKey = namespace === undefined ? null : { storageNamespace: namespace, projectID, category };
  const report = (operation: "read" | "write", error: unknown) => {
    reportDisclosureFailure(logger, operation, category, error);
  };
  const persist = () => {
    if (!visit.initialized || memoryKey === null) return;
    const next = visit.disclosure;
    void nativeBridge.sessionGroupDisclosure
      .write(memoryKey, {
        needsAttention: next.needs_attention,
        active: next.active,
        inactive: next.inactive,
      })
      .catch((error: unknown) => {
        report("write", error);
      });
  };
  const change = (group: SessionGroup, expanded: boolean) => {
    if (visit.disposed) return;
    visit.changes[group] = expanded;
    visit.disclosure = { ...visit.disclosure, [group]: expanded };
    persist();
    render();
  };
  const account = (version: SessionGroupEntryVersion, live: boolean) => {
    if (!enabled || visit.disposed) return;
    const previous = visit.accountedVersion;
    if (previous === null) {
      visit.accountedVersion = version;
      if (live) change("needs_attention", true);
    } else if (previous.publisherID !== version.publisherID || version.entries > previous.entries) {
      visit.accountedVersion = version;
      if (version.entries > 0n) change("needs_attention", true);
    }
  };
  const load = async () => {
    try {
      const stored = memoryKey === null ? null : await nativeBridge.sessionGroupDisclosure.read(memoryKey);
      if (visit.disposed) return;
      if (stored !== null) {
        visit.initialized = true;
        visit.disclosure = {
          needs_attention: stored.needsAttention,
          active: stored.active,
          inactive: stored.inactive,
          ...visit.changes,
        };
        if (Object.keys(visit.changes).length > 0) persist();
      }
    } catch (error) {
      report("read", error);
    }
    if (visit.disposed) return;
    visit.loaded = true;
    render();
  };
  const initialize = (current: SessionGroupPresence) => {
    if (!visit.loaded || visit.initialized || visit.disposed) return;
    visit.initialized = true;
    visit.disclosure = {
      ...firstVisitDisclosure,
      inactive: current.needs_attention === false && current.active === false && current.inactive === true,
      ...visit.changes,
    };
    persist();
    render();
  };
  return {
    mount() {
      visit.disposed = false;
      void load();
      return () => {
        visit.disposed = true;
      };
    },
    snapshot: () => ({ disclosure: visit.disclosure, ready: visit.loaded }),
    initialize,
    applyPageVersion: (version: SessionGroupEntryVersion) => {
      account(version, false);
    },
    recordEntry: (version: SessionGroupEntryVersion) => {
      account(version, true);
    },
    toggle: (group: SessionGroup) => {
      change(group, !visit.disclosure[group]);
    },
  } as const;
}

function reportDisclosureFailure(
  logger: AppLogger,
  operation: "read" | "write",
  category: SessionCategory,
  error: unknown,
): void {
  void logger
    .append("warn", `Session group disclosure ${operation} failed.`, {
      category,
      error: error instanceof Error ? error.message : String(error),
    })
    .catch(() => undefined);
}
