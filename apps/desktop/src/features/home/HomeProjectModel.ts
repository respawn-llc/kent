import { useEffect, useLayoutEffect, useMemo, useState } from "react";
import { useAtomMount, useAtomValue } from "@effect/atom-react";
import {
  InfiniteQueryObserver,
  QueryObserver,
  useQueryClient,
  type InfiniteData,
  type InfiniteQueryObserverResult,
  type QueryClient,
} from "@tanstack/react-query";
import * as Atom from "effect/reactivity/Atom";
import * as Effect from "effect/Effect";
import {
  isProjectMissingError,
  type ProjectObservation,
  type SessionCatalogPage,
  type SessionCategory,
  type SessionGroup,
  type SessionGroupEntryVersion,
} from "@/api";
import {
  clearLastProjectRoute,
  sessionGroupCatalogInfiniteQueryOptions,
  queryAtom,
  queryKeys,
  useAppServices,
  useProjectObservation,
  type AppServices,
  type QuerySnapshot,
} from "@/app-facade";
import { useStableCallback } from "@/ui";
import { useSessionGroupDisclosure } from "./sessionGroupDisclosure";

export const sessionGroups: readonly SessionGroup[] = ["needs_attention", "active", "inactive"];

export type SessionGroupSnapshot = QuerySnapshot<
  InfiniteQueryObserverResult<InfiniteData<SessionCatalogPage, number>>
>;
type SessionCatalogScope = Readonly<{ projectID: string; category: SessionCategory; enabled: boolean }>;
type SessionCatalogReadScope = SessionCatalogScope &
  Readonly<{
    beginPage: () => (page: SessionCatalogPage) => void;
  }>;
type SessionGroupSnapshots = Readonly<Record<SessionGroup, SessionGroupSnapshot>>;

export function createHomeProjectModel(services: AppServices, client: QueryClient, projectID: string) {
  const metadata = queryAtom(
    new QueryObserver(client, {
      queryKey: queryKeys.projectEdit(projectID),
      queryFn: async () => services.api.getProjectEdit(projectID),
    }),
  );
  return { metadata } as const;
}

function createSessionGroupQuery(
  api: AppServices["api"],
  client: QueryClient,
  scope: SessionCatalogReadScope,
  group: SessionGroup,
) {
  const observer = new InfiniteQueryObserver<
    SessionCatalogPage,
    Error,
    InfiniteData<SessionCatalogPage, number>,
    ReturnType<typeof queryKeys.projectSessionGroupCatalog>,
    number
  >(client, sessionGroupCatalogInfiniteQueryOptions(api, scope, group, scope.enabled));
  return {
    observer,
    request: queryAtom(observer),
  } as const;
}

function createHomeSessionCatalogModel(
  api: AppServices["api"],
  client: QueryClient,
  scope: SessionCatalogScope,
  beginAttentionPage: () => (version: SessionGroupEntryVersion) => void,
) {
  const { projectID, category, enabled } = scope;
  const readScope: SessionCatalogReadScope = {
    ...scope,
    beginPage: () => {
      const accountPage = beginAttentionPage();
      return (page) => {
        if (page.groupInfo?.group === "needs_attention") accountPage(page.groupInfo.entryVersion);
      };
    },
  };
  const groups = {
    needs_attention: createSessionGroupQuery(api, client, readScope, "needs_attention"),
    active: createSessionGroupQuery(api, client, readScope, "active"),
    inactive: createSessionGroupQuery(api, client, readScope, "inactive"),
  } as const;
  const resetGroups = new Set<SessionGroup>();
  let disposed = false;
  const isDisposed = () => disposed;
  let refreshing = false;
  let pendingRefresh = false;

  const refreshAll = () => {
    if (disposed || !enabled) return;
    pendingRefresh = true;
    if (refreshing) return;
    refreshing = true;
    void (async () => {
      while (pendingRefresh && !isDisposed()) {
        // A signal received during an existing read requires a new pass.
        await Promise.allSettled(
          sessionGroups.map(async (group) => {
            const query = groups[group].observer.getCurrentQuery();
            return query.state.fetchStatus === "fetching" ? query.promise : undefined;
          }),
        );
        if (isDisposed()) return;
        pendingRefresh = false;
        await Promise.allSettled(
          sessionGroups.map(async (group) => groups[group].observer.refetch({ cancelRefetch: false })),
        );
      }
    })().finally(() => {
      refreshing = false;
      if (pendingRefresh && !disposed) refreshAll();
    });
  };

  const read = (group: SessionGroup, direction: "next" | "previous" | "retry") => {
    if (disposed || !enabled || pendingRefresh) return false;
    const observer = groups[group].observer;
    const current = observer.getCurrentResult();
    if (current.isFetching) return false;
    if (direction === "retry") {
      void observer.refetch();
      return true;
    }
    if (direction === "next" && current.hasNextPage) {
      void observer.fetchNextPage();
      return true;
    }
    if (direction === "previous" && current.hasPreviousPage) {
      void observer.fetchPreviousPage();
      return true;
    }
    return false;
  };

  const resetEmptyWindow = (group: SessionGroup) => {
    if (disposed || !enabled || pendingRefresh) return;
    const current = groups[group].observer.getCurrentResult();
    if (!current.isSuccess || current.isFetching) return;
    const { pages, pageParams } = current.data;
    if (
      (pageParams[0] ?? 0) > 0 &&
      pages[0]?.groupInfo?.hasSessions === true &&
      pages.every((page) => page.sessions.length === 0)
    ) {
      resetGroups.add(group);
      void client.resetQueries({
        exact: true,
        queryKey: queryKeys.projectSessionGroupCatalog(projectID, category, group),
      });
    }
  };

  const mount = () => {
    disposed = false;
    return () => {
      disposed = true;
      // StrictMode reconnects effects synchronously to the same model.
      queueMicrotask(() => {
        if (!disposed) return;
        for (const group of enabled ? sessionGroups : []) {
          client.removeQueries({
            exact: true,
            queryKey: queryKeys.projectSessionGroupCatalog(projectID, category, group),
          });
        }
      });
    };
  };

  const presence = (group: SessionGroup, snapshot: SessionGroupSnapshot) =>
    snapshot.data?.pages[0]?.groupInfo?.hasSessions ?? (resetGroups.has(group) ? true : undefined);
  return { groups, refreshAll, read, resetEmptyWindow, mount, presence } as const;
}

type HomeSessionCatalogModel = ReturnType<typeof createHomeSessionCatalogModel>;

export function useHomeProjectModel(projectID: string, returnHome: () => Promise<void>) {
  const services = useAppServices();
  const client = useQueryClient();
  const [model] = useState(() => createHomeProjectModel(services, client, projectID));
  const leave = useStableCallback(returnHome);
  const missing = useMemo(
    () =>
      Atom.make((get) => {
        const error = get(model.metadata).error;
        return Effect.gen(function* () {
          if (!isProjectMissingError(error)) return;
          clearLastProjectRoute(services.storageNamespace, projectID);
          yield* Effect.promise(leave);
        });
      }),
    [leave, model, projectID, services.storageNamespace],
  );
  useAtomMount(missing);
}

export function useHomeSessionCatalog(projectID: string, category: SessionCategory, enabled: boolean) {
  const { api } = useAppServices();
  const client = useQueryClient();
  const disclosure = useSessionGroupDisclosure({ projectID, category, enabled });
  const { beginAttentionPage } = disclosure;
  const model = useMemo(
    () => createHomeSessionCatalogModel(api, client, { projectID, category, enabled }, beginAttentionPage),
    [api, category, client, enabled, projectID, beginAttentionPage],
  );
  useEffect(() => model.mount(), [model]);

  const snapshots = {
    needs_attention: useAtomValue(model.groups.needs_attention.request),
    active: useAtomValue(model.groups.active.request),
    inactive: useAtomValue(model.groups.inactive.request),
  } as const;

  const presence = {
    needs_attention: model.presence("needs_attention", snapshots.needs_attention),
    active: model.presence("active", snapshots.active),
    inactive: model.presence("inactive", snapshots.inactive),
  } as const;
  const onlyInactive =
    presence.needs_attention === false && presence.active === false && presence.inactive === true;
  const settled = sessionGroups.every((group) => snapshots[group].data !== undefined);
  const { initialize, ready } = disclosure;
  useLayoutEffect(() => {
    if (enabled && settled && ready) initialize(onlyInactive);
  }, [enabled, settled, initialize, onlyInactive, ready]);

  const observation = useSessionCatalogObservation(
    { projectID, category, enabled },
    model,
    disclosure.recordEntry,
  );
  const failedGroup = sessionGroups.find((group) => isPageError(snapshots[group]));
  useEffect(() => {
    for (const group of sessionGroups) {
      if (disclosure.disclosure[group]) model.resetEmptyWindow(group);
    }
  }, [disclosure.disclosure, model, snapshots.needs_attention, snapshots.active, snapshots.inactive]);
  return {
    disclosure: disclosure.disclosure,
    disclosureReady: disclosure.ready,
    disclosureError: disclosure.error,
    retryDisclosure: disclosure.retry,
    toggleGroup: disclosure.toggle,
    groups: snapshots,
    read: model.read,
    pageError: failedGroup === undefined ? null : snapshots[failedGroup].error,
    retryPage: () => {
      retryFailedPages(model, snapshots);
    },
    observationError: observation.error,
    retryObservation: observation.retry,
    presence,
  } as const;
}

function useSessionCatalogObservation(
  scope: SessionCatalogScope,
  model: HomeSessionCatalogModel,
  recordEntry: ReturnType<typeof useSessionGroupDisclosure>["recordEntry"],
) {
  const { category, enabled, projectID } = scope;
  const consume = useMemo(
    () => (observation: ProjectObservation) => {
      if (observation.kind === "open") {
        model.refreshAll();
        return Effect.void;
      }
      if (observation.kind !== "event" || observation.event.resource !== "session_catalog") {
        return Effect.void;
      }
      const entry = observation.event.sessionGroupEntry;
      if (entry?.category === category && entry.group === "needs_attention") {
        recordEntry(entry.entryVersion);
      }
      model.refreshAll();
      return Effect.void;
    },
    [category, model, recordEntry],
  );
  return useProjectObservation(enabled ? `${projectID}-${category}` : null, projectID, consume);
}

function isPageError(snapshot: SessionGroupSnapshot) {
  return snapshot.isError && !snapshot.isFetchNextPageError && !snapshot.isFetchPreviousPageError;
}

function retryFailedPages(model: HomeSessionCatalogModel, snapshots: SessionGroupSnapshots) {
  for (const group of sessionGroups) {
    if (isPageError(snapshots[group])) model.read(group, "retry");
  }
}
