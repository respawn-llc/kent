import { describe, expect, it } from "bun:test";
import { InfiniteQueryObserver, QueryClient } from "@tanstack/react-query";
import { waitFor } from "@testing-library/react";
import type { ApiService, WorkspaceCatalogPage } from "@/api";
import { workspaceCatalogInfiniteQueryOptions } from "./projectCatalogQueries";
import { queryKeys } from "./queryKeys";

describe("Project catalog query authority", () => {
  it("uses independent workspace infinite-query keys per Project", () => {
    expect(queryKeys.projectWorkspaceCatalog("project-1")).not.toEqual(
      queryKeys.projectWorkspaceCatalog("project-2"),
    );
  });

  it("bounds Workspace pages and can restore the default-first page after forward eviction", async () => {
    const requests: number[] = [];
    const api: Pick<ApiService, "listWorkspaces"> = {
      listWorkspaces: async (projectID: string, offset: number): Promise<WorkspaceCatalogPage> => {
        expect(projectID).toBe("project-1");
        requests.push(offset);
        return {
          projectID,
          offset,
          workspaces: [],
          nextOffset: offset + 100,
        };
      },
    };
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const observer = new InfiniteQueryObserver(
      queryClient,
      workspaceCatalogInfiniteQueryOptions(api, "project-1"),
    );
    const unsubscribe = observer.subscribe(() => undefined);

    await waitForSuccess(observer);
    for (let index = 0; index < 5; index += 1) {
      await observer.fetchNextPage();
    }
    expect(requests).toEqual([0, 100, 200, 300, 400, 500]);
    expect(observer.getCurrentResult().data?.pages).toHaveLength(4);
    expect(observer.getCurrentResult().data?.pageParams).toEqual([200, 300, 400, 500]);

    await observer.fetchPreviousPage();
    await observer.fetchPreviousPage();
    expect(requests.slice(-2)).toEqual([100, 0]);
    expect(observer.getCurrentResult().data?.pageParams).toEqual([0, 100, 200, 300]);
    unsubscribe();
  });
});

async function waitForSuccess(
  observer: Readonly<{ getCurrentResult(): Readonly<{ isSuccess: boolean }> }>,
): Promise<void> {
  await waitFor(() => {
    expect(observer.getCurrentResult().isSuccess).toBe(true);
  });
}
