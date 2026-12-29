import { infiniteQueryOptions, queryOptions, type InfiniteData } from "@tanstack/react-query";
import type {
  ApiService,
  SessionCatalogPage,
  SessionCategory,
  SessionGroup,
  WorkspaceCatalogPage,
} from "@/api";
import { sessionCatalogPageSize } from "@/api";
import { workspaceCatalogPageSize } from "@/api";
import { queryKeys } from "./queryKeys";

const sessionGroupCatalogMaxPages: Readonly<Record<SessionGroup, number>> = {
  needs_attention: 3,
  active: 3,
  inactive: 4,
};
const workspaceCatalogMaxPages = 4;
type SessionCatalogApi = Pick<ApiService, "listSessionPage">;
type WorkspaceCatalogApi = Pick<ApiService, "listWorkspaces">;
type ProjectWorkspaceApi = Pick<ApiService, "getProjectWorkspace">;
type WorkspaceCatalogQueryKey = ReturnType<typeof queryKeys.projectWorkspaceCatalog>;

export function sessionGroupCatalogInfiniteQueryOptions(
  api: SessionCatalogApi,
  scope: Readonly<{
    projectID: string;
    category: SessionCategory;
    beginPage: () => (page: SessionCatalogPage) => void;
  }>,
  group: SessionGroup,
  enabled: boolean,
) {
  const { projectID, category } = scope;
  return infiniteQueryOptions<
    SessionCatalogPage,
    Error,
    InfiniteData<SessionCatalogPage, number>,
    ReturnType<typeof queryKeys.projectSessionGroupCatalog>,
    number
  >({
    queryKey: queryKeys.projectSessionGroupCatalog(projectID, category, group),
    queryFn: async ({ pageParam, signal }) => {
      const accountPage = scope.beginPage();
      const page = await api.listSessionPage(projectID, category, pageParam, group);
      if (!signal.aborted) accountPage(page);
      return page;
    },
    initialPageParam: 0,
    getNextPageParam: (lastPage: SessionCatalogPage): number | undefined => lastPage.nextOffset ?? undefined,
    getPreviousPageParam: (
      _firstPage: SessionCatalogPage,
      _allPages: SessionCatalogPage[],
      firstPageParam: number,
    ): number | undefined =>
      firstPageParam === 0 ? undefined : Math.max(0, firstPageParam - sessionCatalogPageSize),
    maxPages: sessionGroupCatalogMaxPages[group],
    // Read the retained window again on category entry, including quick switches.
    staleTime: 0,
    enabled,
  });
}

export function workspaceCatalogInfiniteQueryOptions(api: WorkspaceCatalogApi, projectID: string) {
  return infiniteQueryOptions<
    WorkspaceCatalogPage,
    Error,
    InfiniteData<WorkspaceCatalogPage, number>,
    WorkspaceCatalogQueryKey,
    number
  >({
    queryKey: queryKeys.projectWorkspaceCatalog(projectID),
    queryFn: async ({ pageParam }) => api.listWorkspaces(projectID, pageParam),
    initialPageParam: 0,
    getNextPageParam: (lastPage: WorkspaceCatalogPage) => lastPage.nextOffset ?? undefined,
    getPreviousPageParam: (firstPage: WorkspaceCatalogPage) =>
      firstPage.offset === 0 ? undefined : Math.max(0, firstPage.offset - workspaceCatalogPageSize),
    maxPages: workspaceCatalogMaxPages,
  });
}

export function projectWorkspaceQueryOptions(
  api: ProjectWorkspaceApi,
  projectID: string,
  workspaceID: string | undefined,
) {
  return queryOptions({
    enabled: workspaceID !== undefined,
    queryKey:
      workspaceID === undefined
        ? [...queryKeys.projectWorkspaceCatalog(projectID), "initiating", null]
        : queryKeys.projectWorkspace(projectID, workspaceID),
    queryFn: async () => {
      if (workspaceID === undefined) {
        throw new Error("Initiating Workspace query requires a Workspace identity.");
      }
      return api.getProjectWorkspace(projectID, { workspaceID });
    },
    retry: false,
  });
}
