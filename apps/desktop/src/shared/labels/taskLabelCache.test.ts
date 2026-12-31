import type { InfiniteData } from "@tanstack/react-query";
import { QueryClient } from "@tanstack/react-query";
import { describe, expect, it } from "bun:test";

import type { BoardCard, BoardNodeCardsPage, ProjectLabelCatalog, TaskLabelAssignment } from "@/api";
import { queryKeys } from "@/app-facade";
import {
  patchExistingTaskLabelProjections,
  pruneDeletedLabelFromExistingCaches,
  removeDeletedTaskFromExistingCaches,
} from "./taskLabelCache";

const boardCacheKey = [...queryKeys.allBoardNodeCards, "project-1", "workflow-1", "node-1"];
const alphaID = "38bf0da7-a3f7-4c15-bc5f-c8fca538e667";
const betaID = "942495c2-5958-4959-8445-94046ad74fbd";
type CachedTask = Readonly<{ id: string; labelIDs: readonly string[] }>;

describe("task label board-cache projections", () => {
  it("preserves numeric board offsets when projecting changed labels", () => {
    const queryClient = new QueryClient();
    queryClient.setQueryData(boardCacheKey, boardCardsData(["00000000-0000-4000-8000-000000000001"]));

    patchExistingTaskLabelProjections(queryClient, "00000000-0000-4000-8000-000000000001", ["label-new"]);

    const data = queryClient.getQueryData<InfiniteData<BoardNodeCardsPage, number>>(boardCacheKey);
    expect(data?.pageParams).toEqual([25]);
    expect(data?.pages[0]?.cards[0]?.labelIDs).toEqual(["label-new"]);
  });

  it("preserves numeric board offsets when removing a deleted task", () => {
    const queryClient = new QueryClient();
    queryClient.setQueryData(
      boardCacheKey,
      boardCardsData(["00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"]),
    );
    queryClient.setQueryData(queryKeys.task("00000000-0000-4000-8000-000000000001"), {
      id: "00000000-0000-4000-8000-000000000001",
      labelIDs: [],
    });
    queryClient.setQueryData(queryKeys.taskLabels("00000000-0000-4000-8000-000000000001"), {
      taskID: "00000000-0000-4000-8000-000000000001",
      labelIDs: [],
    });

    removeDeletedTaskFromExistingCaches(queryClient, "00000000-0000-4000-8000-000000000001");

    const data = queryClient.getQueryData<InfiniteData<BoardNodeCardsPage, number>>(boardCacheKey);
    expect(data?.pageParams).toEqual([25]);
    expect(data?.pages[0]?.cards.map((card) => card.id)).toEqual(["00000000-0000-4000-8000-000000000002"]);
    const deletedTask = queryClient.getQueryData(queryKeys.task("00000000-0000-4000-8000-000000000001"));
    const deletedAssignment = queryClient.getQueryData(
      queryKeys.taskLabels("00000000-0000-4000-8000-000000000001"),
    );
    expect(deletedTask).toBeUndefined();
    expect(deletedAssignment).toBeUndefined();
  });

  it("prunes a deleted Label from every retained Label projection", () => {
    const queryClient = new QueryClient();
    queryClient.setQueryData(queryKeys.projectLabels("project-1"), {
      projectID: "project-1",
      labels: [
        { id: alphaID, name: "Alpha" },
        { id: betaID, name: "Beta" },
      ],
    });
    queryClient.setQueryData(queryKeys.taskLabels("00000000-0000-4000-8000-000000000001"), {
      taskID: "00000000-0000-4000-8000-000000000001",
      labelIDs: [alphaID, betaID],
    });
    queryClient.setQueryData(queryKeys.task("00000000-0000-4000-8000-000000000001"), {
      id: "00000000-0000-4000-8000-000000000001",
      labelIDs: [alphaID, betaID],
    });
    queryClient.setQueryData(boardCacheKey, boardCardsData(["00000000-0000-4000-8000-000000000001"]));
    patchExistingTaskLabelProjections(queryClient, "00000000-0000-4000-8000-000000000001", [alphaID, betaID]);

    pruneDeletedLabelFromExistingCaches(queryClient, "project-1", alphaID);

    expect(queryClient.getQueryData<ProjectLabelCatalog>(queryKeys.projectLabels("project-1"))).toEqual({
      projectID: "project-1",
      labels: [{ id: betaID, name: "Beta" }],
    });
    expect(
      queryClient.getQueryData<TaskLabelAssignment>(
        queryKeys.taskLabels("00000000-0000-4000-8000-000000000001"),
      ),
    ).toEqual({
      taskID: "00000000-0000-4000-8000-000000000001",
      labelIDs: [betaID],
    });
    expect(
      queryClient.getQueryData<CachedTask>(queryKeys.task("00000000-0000-4000-8000-000000000001")),
    ).toMatchObject({
      labelIDs: [betaID],
    });
    expect(
      queryClient.getQueryData<InfiniteData<BoardNodeCardsPage, number>>(boardCacheKey)?.pages[0]?.cards[0]
        ?.labelIDs,
    ).toEqual([betaID]);
  });
});

function boardCardsData(taskIDs: readonly string[]): InfiniteData<BoardNodeCardsPage, number> {
  return {
    pageParams: [25],
    pages: [
      {
        projectID: "project-1",
        workflowID: "workflow-1",
        nodeID: "node-1",
        cards: taskIDs.map(boardCard),
        nextOffset: null,
      },
    ],
  };
}

function boardCard(id: string): BoardCard {
  return {
    id,
    shortID: id,
    title: id,
    preview: { markdown: "", truncated: false },
    workflowID: "workflow-1",
    activeNodeIDs: [],
    sourceWorkspace: {
      id: "workspace-1",
      name: "Workspace",
      rootPath: "/workspace",
      availability: "available",
      isPrimary: true,
      updatedAt: 0,
    },
    status: {
      kind: "backlog",
      nodeIDs: [],
      attentionTypes: [],
    },
    actions: {
      canStart: false,
      canInterrupt: false,
      canResume: false,
      canDelete: false,
    },
    labelIDs: [],
    dependencyProgress: null,
    prURL: null,
    updatedAt: 0,
  };
}
