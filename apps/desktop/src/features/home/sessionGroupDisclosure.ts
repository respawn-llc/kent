import { useEffect, useMemo, useReducer } from "react";

import type { SessionCategory, SessionGroup, SessionGroupEntryVersion } from "@/api";
import { useAppServices, type AppLogger } from "@/app-facade";

export type SessionGroupDisclosure = Readonly<Record<SessionGroup, boolean>>;
type DisclosureChoices = Readonly<Record<SessionGroup, boolean | null>>;

const firstVisitDisclosure: SessionGroupDisclosure = {
  needs_attention: true,
  active: true,
  inactive: false,
};

const unsetChoices: DisclosureChoices = {
  needs_attention: null,
  active: null,
  inactive: null,
};

function resolveChoices(choices: DisclosureChoices): SessionGroupDisclosure {
  return {
    needs_attention: choices.needs_attention ?? firstVisitDisclosure.needs_attention,
    active: choices.active ?? firstVisitDisclosure.active,
    inactive: choices.inactive ?? firstVisitDisclosure.inactive,
  };
}

type DisclosureScope = Readonly<{ projectID: string; category: SessionCategory; enabled: boolean }>;
type DisclosureServices = Pick<
  ReturnType<typeof useAppServices>,
  "logger" | "nativeBridge" | "storageNamespace"
>;

interface DisclosureVisit {
  confirmed: SessionGroupDisclosure;
  desired: DisclosureChoices;
  loaded: boolean;
  accountedVersion: SessionGroupEntryVersion | null;
  disposed: boolean;
  error: Error | null;
}

export function useSessionGroupDisclosure({ projectID, category, enabled }: DisclosureScope) {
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
  useEffect(() => (enabled ? actions.mount() : undefined), [actions, enabled]);
  return {
    ...actions.snapshot(),
    initialize: actions.initialize,
    toggle: actions.toggle,
    beginAttentionPage: actions.beginAttentionPage,
    recordEntry: actions.recordEntry,
    retry: actions.retry,
  } as const;
}

function createDisclosureVisit(
  { projectID, category, enabled }: DisclosureScope,
  { logger, nativeBridge, storageNamespace }: DisclosureServices,
  render: () => void,
) {
  const namespace = storageNamespace?.identity;
  const memoryKey = namespace === undefined ? null : { storageNamespace: namespace, projectID, category };
  const visit: DisclosureVisit = {
    confirmed: firstVisitDisclosure,
    desired: unsetChoices,
    loaded: false,
    accountedVersion: null,
    disposed: false,
    error: null,
  };
  let publisherGeneration = 0;
  let failedWrite: DisclosureChoices | null = null;
  const retiredPublishers = new Set<string>();
  const fail = (operation: "read" | "write", cause: unknown) => {
    reportDisclosureFailure(logger, operation, category, cause);
    if (visit.disposed) return;
    visit.error = cause instanceof Error ? cause : new Error(String(cause));
    render();
  };
  const confirm = (next: DisclosureChoices) => {
    if (visit.disposed) return;
    visit.confirmed = resolveChoices(next);
    visit.error = null;
    render();
  };
  const persist = () => {
    const next = visit.desired;
    failedWrite = null;
    const reject = (cause: unknown) => {
      // A newer click or live entry already queued its own write. Only the
      // current intent can roll back to the disclosure shown on screen.
      if (visit.desired !== next) {
        reportDisclosureFailure(logger, "write", category, cause);
        return;
      }
      failedWrite = next;
      visit.desired = visit.confirmed;
      fail("write", cause);
    };
    if (memoryKey === null) {
      confirm(next);
      return;
    }
    try {
      const result = nativeBridge.sessionGroupDisclosure.write(memoryKey, {
        needsAttention: next.needs_attention,
        active: next.active,
        inactive: next.inactive,
      });
      if (result === undefined) {
        confirm(next);
        return;
      }
      void result.then(() => {
        confirm(next);
      }, reject);
    } catch (cause) {
      reject(cause);
    }
  };
  const change = (group: SessionGroup, expanded: boolean) => {
    if (visit.disposed) return;
    visit.desired = { ...visit.desired, [group]: expanded };
    if (visit.loaded) persist();
  };
  const account = (version: SessionGroupEntryVersion, live: boolean) => {
    if (!enabled || visit.disposed) return;
    if (retiredPublishers.has(version.publisherID)) return;
    const previous = visit.accountedVersion;
    if (previous === null) {
      publisherGeneration += 1;
      visit.accountedVersion = version;
      if (live) change("needs_attention", true);
    } else if (previous.publisherID !== version.publisherID || version.entries > previous.entries) {
      if (previous.publisherID !== version.publisherID) {
        retiredPublishers.add(previous.publisherID);
        publisherGeneration += 1;
      }
      visit.accountedVersion = version;
      if (version.entries > 0n) change("needs_attention", true);
    }
  };
  const load = async () => {
    try {
      const stored = memoryKey === null ? null : await nativeBridge.sessionGroupDisclosure.read(memoryKey);
      if (visit.disposed || visit.loaded) return;
      visit.loaded = true;
      visit.error = null;
      const pending = visit.desired;
      const choices: DisclosureChoices =
        stored === null
          ? unsetChoices
          : {
              needs_attention: stored.needsAttention,
              active: stored.active,
              inactive: stored.inactive,
            };
      visit.confirmed = resolveChoices(choices);
      visit.desired = {
        needs_attention: pending.needs_attention ?? choices.needs_attention,
        active: pending.active ?? choices.active,
        inactive: pending.inactive ?? choices.inactive,
      };
      if (Object.values(pending).some((choice) => choice !== null)) persist();
      render();
    } catch (error) {
      fail("read", error);
    }
  };
  const initialize = (onlyInactive: boolean) => {
    if (!visit.loaded || visit.disposed || Object.values(visit.desired).every((choice) => choice !== null))
      return;
    visit.desired = {
      needs_attention: visit.desired.needs_attention ?? firstVisitDisclosure.needs_attention,
      active: visit.desired.active ?? firstVisitDisclosure.active,
      inactive: visit.desired.inactive ?? onlyInactive,
    };
    persist();
  };
  return {
    mount() {
      visit.disposed = false;
      void load();
      return () => {
        visit.disposed = true;
      };
    },
    snapshot: () => ({ disclosure: visit.confirmed, ready: visit.loaded, error: visit.error }),
    initialize,
    beginAttentionPage: () => {
      const generation = publisherGeneration;
      return (version: SessionGroupEntryVersion) => {
        if (
          generation === publisherGeneration ||
          visit.accountedVersion?.publisherID === version.publisherID
        ) {
          account(version, false);
        }
      };
    },
    recordEntry: (version: SessionGroupEntryVersion) => {
      account(version, true);
    },
    toggle: (group: SessionGroup) => {
      change(group, !(visit.desired[group] ?? firstVisitDisclosure[group]));
    },
    retry: () => {
      if (!visit.loaded) {
        void load();
        return;
      }
      if (failedWrite !== null) visit.desired = failedWrite;
      persist();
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
