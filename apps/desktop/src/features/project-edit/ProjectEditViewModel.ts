import {
  InfiniteQueryObserver,
  MutationObserver,
  QueryObserver,
  type QueryClient,
} from "@tanstack/react-query";
import * as Effect from "effect/Effect";
import * as Atom from "effect/reactivity/Atom";
import type { TFunction } from "i18next";
import { useAtomMount, useAtomSet } from "@effect/atom-react";

import type { WorkspaceCatalogRow, WorkspaceUnlinkBlocker } from "@/api";
import {
  completeProjectDeletion,
  queryAtom,
  queryKeys,
  requestFailureMessage,
  workspaceCatalogInfiniteQueryOptions,
  type AppServices,
  type SidebarPageNavigator,
  type StatusController,
} from "@/app-facade";
import { projectDraftErrors } from "./ProjectEditUtils";
import {
  invalidateProjectEditQueries,
  invalidateProjectWorkspaceOwners,
  invalidateProjectWorkspaceMetadata,
} from "./useProjectEditData";

function projectEditRequestFailure(error: unknown, t: TFunction): string {
  return requestFailureMessage(error, t, t("app.requestFailure.generic"));
}

const explicitRequestOptions = { retry: false, networkMode: "always" } as const;
const explicitReadOptions = {
  ...explicitRequestOptions,
  refetchOnReconnect: false,
  refetchOnWindowFocus: false,
} as const;

function workspaceUnlinkBlockerFeedback(blocker: WorkspaceUnlinkBlocker, t: TFunction): string {
  switch (blocker.code) {
    case "default_workspace":
      return t("projectEdit.workspaceUnlinkBlockers.defaultWorkspace");
    case "active_sessions":
      return t("projectEdit.workspaceUnlinkBlockers.activeSessions", { count: blocker.count });
    case "non_terminal_tasks":
      return t("projectEdit.workspaceUnlinkBlockers.nonTerminalTasks", { count: blocker.count });
    case "executable_current_nodes":
      return t("projectEdit.workspaceUnlinkBlockers.executableCurrentNodes", { count: blocker.count });
    case "managed_owned_worktrees":
      return t("projectEdit.workspaceUnlinkBlockers.managedOwnedWorktrees", { count: blocker.count });
    case "missing_history_snapshot":
      return t("projectEdit.workspaceUnlinkBlockers.missingHistorySnapshot", { count: blocker.count });
    default:
      return blocker.count === undefined
        ? t("projectEdit.workspaceUnlinkBlockers.unknown", { code: blocker.code })
        : t("projectEdit.workspaceUnlinkBlockers.unknownCount", {
            code: blocker.code,
            count: blocker.count,
          });
  }
}

export function createProjectEditViewModel({
  services,
  client,
  projectID,
  t,
  push,
  navigator,
}: Readonly<{
  services: AppServices;
  client: QueryClient;
  projectID: string;
  t: TFunction;
  push: StatusController["push"];
  navigator?: SidebarPageNavigator | undefined;
}>) {
  const observer = new QueryObserver(client, {
    queryKey: queryKeys.projectEdit(projectID),
    queryFn: async () => services.api.getProjectEdit(projectID),
    ...explicitReadOptions,
  });
  const metadata = queryAtom(observer);
  const catalogObserver = new InfiniteQueryObserver(client, {
    ...workspaceCatalogInfiniteQueryOptions(services.api, projectID),
    ...explicitReadOptions,
  });
  const catalog = queryAtom(catalogObserver);
  const workspaces = Atom.make(
    (get) =>
      get(catalog).data?.pages.flatMap((page) =>
        page.workspaces.map((workspace, index) => ({
          occurrenceKey: `${page.offset.toString()}:${index.toString()}`,
          workspace,
        })),
      ) ?? [],
  );
  const nextPage = Atom.fn(() => Effect.promise(async () => catalogObserver.fetchNextPage()), {
    concurrent: true,
  });
  const previousPage = Atom.fn(() => Effect.promise(async () => catalogObserver.fetchPreviousPage()), {
    concurrent: true,
  });
  const retryCatalog = Atom.fn(() => Effect.promise(async () => catalogObserver.refetch()), {
    concurrent: true,
  });
  const name = Atom.make<string | null>(null);
  const key = Atom.make<string | null>(null);
  const saveObserver = new MutationObserver(client, {
    mutationFn: async (input: { displayName: string; projectKey: string | undefined }) =>
      services.api.updateProject(projectID, input.displayName, input.projectKey),
    ...explicitRequestOptions,
    onSuccess: async () => {
      await invalidateProjectEditQueries(client, projectID);
      push({
        id: "project-edit-saved",
        tone: "success",
        title: t("projectEdit.title"),
        body: t("projectEdit.projectSaved"),
      });
    },
    onError: (error) => {
      push({
        id: "project-edit-save-error",
        tone: "danger",
        title: t("projectEdit.requests.save"),
        body: projectEditRequestFailure(error, t),
      });
    },
  });
  const saving = queryAtom(saveObserver);
  const defaultObserver = new MutationObserver(client, {
    mutationFn: async (workspaceID: string) => services.api.setDefaultWorkspace(projectID, workspaceID),
    ...explicitRequestOptions,
    onSuccess: async () => {
      await invalidateProjectWorkspaceMetadata(client, projectID);
      push({
        id: "project-edit-default-saved",
        tone: "success",
        title: t("projectEdit.title"),
        body: t("projectEdit.defaultWorkspaceSaved"),
      });
    },
    onError: (error) => {
      push({
        id: "project-edit-default-save-error",
        tone: "danger",
        title: t("projectEdit.requests.setDefault"),
        body: projectEditRequestFailure(error, t),
      });
    },
  });
  const savingDefault = queryAtom(defaultObserver);
  const attachObserver = new MutationObserver(client, {
    mutationFn: async (path: string) => services.api.attachWorkspace(projectID, path),
    ...explicitRequestOptions,
    onSuccess: async (response) => {
      await invalidateProjectWorkspaceOwners(client, projectID);
      push({
        id: "project-edit-workspace-attached",
        tone: "success",
        title: t("projectEdit.title"),
        body: t(
          response.outcome === "already_attached"
            ? "projectEdit.workspaceAlreadyLinked"
            : "projectEdit.workspaceAttached",
        ),
      });
    },
    onError: (error) => {
      push({
        id: "project-edit-workspace-attach-error",
        tone: "danger",
        title: t("projectEdit.requests.attach"),
        body: projectEditRequestFailure(error, t),
      });
    },
  });
  const attaching = queryAtom(attachObserver);
  const unlinkObserver = new MutationObserver(client, {
    mutationFn: async (workspaceID: string) => services.api.unlinkWorkspace(projectID, workspaceID),
    ...explicitRequestOptions,
    onSuccess: async (response) => {
      await invalidateProjectWorkspaceOwners(client, projectID);
      if (response.blockers.length === 0) {
        push({
          id: "project-edit-workspace-unlinked",
          tone: "success",
          title: t("projectEdit.title"),
          body: t("projectEdit.workspaceUnlinked"),
        });
      } else {
        push({
          id: "project-edit-workspace-unlink-blocked",
          tone: "danger",
          title: t("projectEdit.workspaceUnlinkBlocked"),
          body:
            response.blockers.map((blocker) => workspaceUnlinkBlockerFeedback(blocker, t)).join("\n") ||
            t("projectEdit.workspaceUnlinkBlocked"),
        });
      }
    },
    onError: (error) => {
      push({
        id: "project-edit-workspace-unlink-error",
        tone: "danger",
        title: t("projectEdit.requests.detach"),
        body: projectEditRequestFailure(error, t),
      });
    },
  });
  const unlinking = queryAtom(unlinkObserver);
  const deleteObserver = new MutationObserver(client, {
    mutationFn: async () => services.api.deleteProject(projectID),
    ...explicitRequestOptions,
    onSuccess: async (response, input: { openHome: () => Promise<void> }) => {
      if (!response.deleted) {
        await invalidateProjectEditQueries(client, projectID);
        push({
          id: "project-delete-blocked",
          tone: "danger",
          title: t("projectEdit.deleteBlocked"),
          body: response.blockers.map((blocker) => blocker.message).join("\n"),
        });
        return;
      }
      const outcome = navigator?.close();
      await completeProjectDeletion({
        storageNamespace: services.storageNamespace,
        projectID,
        queryClient: client,
        navigateHome: outcome === "accepted" ? input.openHome : undefined,
        pushDeletedToast: () => {
          push({ id: "project-delete-deleted", tone: "success", title: t("projectEdit.deleteDeleted") });
        },
      });
    },
    onError: (error) => {
      push({
        id: "project-delete-error",
        tone: "danger",
        title: t("projectEdit.requests.delete"),
        body: projectEditRequestFailure(error, t),
      });
    },
  });
  const deleting = queryAtom(deleteObserver);
  const deleteProject = Atom.fn<{ openHome: () => Promise<void> }>()(
    (input, get) =>
      Effect.gen(function* () {
        if (navigator === undefined || requestPending() || get(picker).waiting) return;
        yield* Effect.tryPromise(async () => deleteObserver.mutate(input)).pipe(Effect.ignore);
      }),
    { concurrent: true },
  );
  const unlink = Atom.fn<{ workspaceID: string }>()(
    (input, get) =>
      Effect.gen(function* () {
        if (requestPending() || get(picker).waiting) return;
        yield* Effect.tryPromise(async () => unlinkObserver.mutate(input.workspaceID)).pipe(Effect.ignore);
      }),
    { concurrent: true },
  );
  const picker = Atom.fn(
    () =>
      Effect.tryPromise({
        try: async () =>
          services.nativeBridge.directories.selectDirectory({ title: t("projectEdit.chooseWorkspace") }),
        catch: (cause) => ({ _tag: "DirectorySelectionError" as const, cause }),
      }),
    { concurrent: true },
  );
  const chooseWorkspace = Atom.fn<undefined>()(
    (_, get) =>
      Effect.gen(function* () {
        if (requestPending() || get(picker).waiting) return;
        const selected = yield* get.setResult(picker, undefined);
        if (selected === null) return;
        yield* Effect.tryPromise(async () => attachObserver.mutate(selected.path)).pipe(Effect.ignore);
      }).pipe(
        Effect.catch(() =>
          Effect.sync(() => {
            push({
              id: "project-edit-workspace-attach-error",
              tone: "danger",
              title: t("projectEdit.chooseWorkspaceFailed"),
            });
          }),
        ),
      ),
    { concurrent: true },
  );
  const requests = Atom.make((get) =>
    [get(saving), get(savingDefault), get(attaching), get(unlinking), get(deleting)].some(
      (result) => result.isPending,
    ),
  );
  const requestPending = () =>
    [saveObserver, defaultObserver, attachObserver, unlinkObserver, deleteObserver].some(
      (mutation) => mutation.getCurrentResult().isPending,
    );
  const makeDefault = Atom.fn<WorkspaceCatalogRow>()(
    (workspace, get) =>
      Effect.gen(function* () {
        if (workspace.isDefault || requestPending() || get(picker).waiting) return;
        yield* Effect.tryPromise(async () => defaultObserver.mutate(workspace.id)).pipe(Effect.ignore);
      }),
    { concurrent: true },
  );
  const drafts = Atom.make((get) => {
    const project = get(metadata).data;
    const nameDraft = get(name) ?? project?.displayName ?? "";
    const keyDraft = get(key) ?? project?.projectKey ?? "";
    const keyChanged = project !== undefined && keyDraft !== project.projectKey;
    const { nameErrors, keyErrors } = projectDraftErrors(
      projectID,
      nameDraft,
      keyChanged ? keyDraft : undefined,
      t,
    );
    const dirty = project !== undefined && (nameDraft !== project.displayName || keyChanged);
    return {
      nameDraft,
      keyDraft,
      nameErrors,
      keyErrors,
      dirty,
      keyChanged,
    };
  });
  const state = Atom.make((get) => {
    const draft = get(drafts);
    const pending = get(requests) || get(picker).waiting;
    return {
      ...draft,
      pending,
      unlinkPending: get(unlinking).isPending,
      deletePending: get(deleting).isPending,
      canSave: draft.dirty && draft.nameErrors.length === 0 && draft.keyErrors.length === 0 && !pending,
    };
  });
  const editName = Atom.fn<string>()(
    (value, get) =>
      Effect.sync(() => {
        get.set(name, value);
      }),
    {
      concurrent: true,
    },
  );
  const editKey = Atom.fn<string>()(
    (value, get) =>
      Effect.sync(() => {
        get.set(key, value);
      }),
    {
      concurrent: true,
    },
  );
  const save = Atom.fn<undefined>()(
    (_, get) =>
      Effect.gen(function* () {
        const draft = get(state);
        if (!draft.canSave || requestPending()) return;
        yield* Effect.tryPromise(async () =>
          saveObserver.mutate({
            displayName: draft.nameDraft,
            projectKey: draft.keyChanged ? draft.keyDraft : undefined,
          }),
        ).pipe(Effect.ignore);
      }),
    { concurrent: true },
  );
  const retryMetadata = Atom.fn(() => Effect.promise(async () => observer.refetch()), { concurrent: true });
  return {
    metadata,
    catalog,
    workspaces,
    nextPage,
    previousPage,
    retryCatalog,
    state,
    editName,
    editKey,
    save,
    makeDefault,
    chooseWorkspace,
    unlink,
    deleteProject,
    retryMetadata,
    requests,
  } as const;
}

export type ProjectEditViewModel = ReturnType<typeof createProjectEditViewModel>;

export function useProjectEditActions(model: ProjectEditViewModel) {
  useAtomMount(model.requests);
  return {
    editName: useAtomSet(model.editName),
    editKey: useAtomSet(model.editKey),
    save: useAtomSet(model.save),
    retryMetadata: useAtomSet(model.retryMetadata),
    retryCatalog: useAtomSet(model.retryCatalog),
    nextPage: useAtomSet(model.nextPage),
    previousPage: useAtomSet(model.previousPage),
    makeDefault: useAtomSet(model.makeDefault),
    chooseWorkspace: useAtomSet(model.chooseWorkspace),
    unlink: useAtomSet(model.unlink),
    deleteProject: useAtomSet(model.deleteProject),
  };
}
