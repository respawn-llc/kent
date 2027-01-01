import { QueryClient } from "@tanstack/react-query";
import { act, renderHook } from "@testing-library/react";
import type { ReactNode } from "react";
import { describe, expect, it, vi } from "bun:test";

import { RpcError, WorkflowTaskDependencyError, type TaskDetail } from "@/api";
import { queryKeys } from "@/app-facade";
import { TestAppProviders } from "@/test-support/app-services";
import {
  createTaskDetailTestServices,
  taskDetailResponse,
  taskBlockedByFixture,
  taskDependencyAddedRoute,
  taskDependencyRemovedRoute,
  taskDependencyRemovalFailure,
} from "@/test-support/task-detail";
import { useTaskDependencyActions } from "./dependencyActions";

describe("Task dependency removal", () => {
  it("adds an existing Task and invalidates both Tasks plus project views", async () => {
    const services = createTaskDetailTestServices(taskWithBlocker(), {
      routes: [
        taskDependencyAddedRoute({
          blockerTaskID: "00000000-0000-4000-8000-000000000003",
          blockerShortID: "T-3",
          blockedTaskID: "00000000-0000-4000-8000-000000000001",
          blockedShortID: "T-1",
        }),
      ],
    });
    const queryClient = new QueryClient();
    const blockerTaskKey = queryKeys.task("00000000-0000-4000-8000-000000000003");
    const blockedTaskKey = queryKeys.task("00000000-0000-4000-8000-000000000001");
    const taskListKey = queryKeys.projectTaskListsRoot("project-1");
    queryClient.setQueryData(blockerTaskKey, {});
    queryClient.setQueryData(blockedTaskKey, {});
    queryClient.setQueryData(taskListKey, {});
    const { result } = renderHook(
      () =>
        useTaskDependencyActions("project-1", "00000000-0000-4000-8000-000000000001", {
          blockerTaskID: "00000000-0000-4000-8000-000000000003",
          blockedTaskID: "00000000-0000-4000-8000-000000000001",
        }),
      {
        wrapper: testWrapper(services, queryClient),
      },
    );

    await act(async () => {
      result.current.submit({ kind: "add" });
    });

    expect(queryClient.getQueryState(blockerTaskKey)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(blockedTaskKey)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(taskListKey)?.isInvalidated).toBe(true);
  });

  it("patches the open Task immediately and invalidates both Tasks plus project views", async () => {
    const services = createTaskDetailTestServices(taskWithBlocker(), {
      routes: [
        taskDependencyRemovedRoute({
          blockerTaskID: "00000000-0000-4000-8000-000000000002",
          blockerShortID: "T-2",
          blockedTaskID: "00000000-0000-4000-8000-000000000001",
          blockedShortID: "T-1",
        }),
      ],
    });
    const detail = await services.api.getTask("00000000-0000-4000-8000-000000000001");
    const queryClient = new QueryClient();
    const relatedTaskKey = queryKeys.task("00000000-0000-4000-8000-000000000002");
    const boardKey = queryKeys.board("project-1", "workflow-1", { kind: "none" });
    const cardsKey = queryKeys.boardNodeCards({
      filter: { kind: "none" },
      nodeID: "node-1",
      projectID: "project-1",
      workflowID: "workflow-1",
    });
    const taskListKey = queryKeys.projectTaskListsRoot("project-1");
    queryClient.setQueryData(queryKeys.task("00000000-0000-4000-8000-000000000001"), detail);
    queryClient.setQueryData(relatedTaskKey, {});
    queryClient.setQueryData(boardKey, {});
    queryClient.setQueryData(cardsKey, {});
    queryClient.setQueryData(taskListKey, {});
    const { result } = renderHook(
      () =>
        useTaskDependencyActions("project-1", "00000000-0000-4000-8000-000000000001", {
          blockerTaskID: "00000000-0000-4000-8000-000000000002",
          blockedTaskID: "00000000-0000-4000-8000-000000000001",
        }),
      {
        wrapper: testWrapper(services, queryClient),
      },
    );

    await act(async () => {
      result.current.submit({ kind: "remove" });
    });

    expect(
      queryClient.getQueryData<TaskDetail>(queryKeys.task("00000000-0000-4000-8000-000000000001"))
        ?.dependencies.blockerCount,
    ).toBe(0);
    expect(queryClient.getQueryState(relatedTaskKey)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(boardKey)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(cardsKey)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(taskListKey)?.isInvalidated).toBe(true);
  });

  it("restores the dependency after a typed rejection without a repair read", async () => {
    const rejection = new WorkflowTaskDependencyError(
      new RpcError({ code: "task_dependency_rejected", message: "dependency rejected", method: "remove" }),
      {
        reason: "missing_task",
        blockerTaskID: "00000000-0000-4000-8000-000000000002",
        blockedTaskID: "00000000-0000-4000-8000-000000000001",
        missingTaskID: "00000000-0000-4000-8000-000000000002",
        currentCount: null,
        limit: null,
      },
    );
    const services = createTaskDetailTestServices(taskWithBlocker(), {
      routes: [taskDependencyRemovalFailure(rejection)],
    });
    const detail = await services.api.getTask("00000000-0000-4000-8000-000000000001");
    const queryClient = new QueryClient();
    queryClient.setQueryData(queryKeys.task("00000000-0000-4000-8000-000000000001"), detail);
    const invalidate = vi.spyOn(queryClient, "invalidateQueries");
    const { result } = renderHook(
      () =>
        useTaskDependencyActions("project-1", "00000000-0000-4000-8000-000000000001", {
          blockerTaskID: "00000000-0000-4000-8000-000000000002",
          blockedTaskID: "00000000-0000-4000-8000-000000000001",
        }),
      {
        wrapper: testWrapper(services, queryClient),
      },
    );

    await act(async () => {
      result.current.submit({ kind: "remove" });
    });

    expect(invalidate).not.toHaveBeenCalled();
    expect(
      queryClient.getQueryData<TaskDetail>(queryKeys.task("00000000-0000-4000-8000-000000000001"))
        ?.dependencies.blockerCount,
    ).toBe(1);
  });
});

function testWrapper(services: ReturnType<typeof createTaskDetailTestServices>, queryClient: QueryClient) {
  return function TestWrapper({ children }: Readonly<{ children: ReactNode }>) {
    return (
      <TestAppProviders services={services} queryClient={queryClient}>
        {children}
      </TestAppProviders>
    );
  };
}

function taskWithBlocker() {
  return taskBlockedByFixture(taskDetailResponse);
}
