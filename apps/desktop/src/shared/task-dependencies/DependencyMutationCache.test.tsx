import { QueryClient } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { describe, expect, it, vi } from "bun:test";

import { queryKeys } from "@/app-facade";
import { TestAppProviders } from "@/test-support/app-services";
import { deferred } from "@/test-support/chat-runtime";
import {
  createTaskDetailTestServices,
  taskDetailResponse,
  taskBlockedByFixture,
  taskDependencyAddedRoute,
  taskDependencyRemovedRoute,
} from "@/test-support/task-detail";
import { useTaskDependencyActions } from "./dependencyActions";

describe("Task dependency removal", () => {
  it("adds an existing Task and invalidates both Tasks plus project views", async () => {
    const services = createTaskDetailTestServices(taskWithBlocker(), {
      routes: [
        taskDependencyAddedRoute({
          blockerTaskID: "task-3",
          blockerShortID: "T-3",
          blockedTaskID: "task-1",
          blockedShortID: "T-1",
        }),
      ],
    });
    const queryClient = new QueryClient();
    const blockerTaskKey = queryKeys.task("task-3");
    const blockedTaskKey = queryKeys.task("task-1");
    const taskListKey = queryKeys.projectTaskListsRoot("project-1");
    queryClient.setQueryData(blockerTaskKey, {});
    queryClient.setQueryData(blockedTaskKey, {});
    queryClient.setQueryData(taskListKey, {});
    const { result } = renderHook(
      () => useTaskDependencyActions("project-1", { blockerTaskID: "task-3", blockedTaskID: "task-1" }),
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

  it("invalidates both Tasks plus project views after successful removal", async () => {
    const services = createTaskDetailTestServices(taskWithBlocker(), {
      routes: [
        taskDependencyRemovedRoute({
          blockerTaskID: "task-2",
          blockerShortID: "T-2",
          blockedTaskID: "task-1",
          blockedShortID: "T-1",
        }),
      ],
    });
    const queryClient = new QueryClient();
    const openTaskKey = queryKeys.task("task-1");
    const relatedTaskKey = queryKeys.task("task-2");
    const boardKey = queryKeys.board("project-1", "workflow-1", { kind: "none" });
    const cardsKey = queryKeys.boardNodeCards({
      filter: { kind: "none" },
      nodeID: "node-1",
      projectID: "project-1",
      workflowID: "workflow-1",
    });
    const taskListKey = queryKeys.projectTaskListsRoot("project-1");
    queryClient.setQueryData(openTaskKey, {});
    queryClient.setQueryData(relatedTaskKey, {});
    queryClient.setQueryData(boardKey, {});
    queryClient.setQueryData(cardsKey, {});
    queryClient.setQueryData(taskListKey, {});
    const { result } = renderHook(
      () => useTaskDependencyActions("project-1", { blockerTaskID: "task-2", blockedTaskID: "task-1" }),
      {
        wrapper: testWrapper(services, queryClient),
      },
    );

    await act(async () => {
      result.current.submit({ kind: "remove" });
    });

    expect(queryClient.getQueryState(openTaskKey)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(relatedTaskKey)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(boardKey)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(cardsKey)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(taskListKey)?.isInvalidated).toBe(true);
  });

  it("preserves newer Task Detail data when a pending removal fails", async () => {
    const services = createTaskDetailTestServices(taskWithBlocker());
    const response = deferred<undefined>();
    vi.spyOn(services.api, "removeTaskDependency").mockReturnValue(response.promise);
    const detail = await services.api.getTask("task-1");
    const queryClient = new QueryClient();
    const openTaskKey = queryKeys.task("task-1");
    queryClient.setQueryData(openTaskKey, detail);
    const { result } = renderHook(
      () => useTaskDependencyActions("project-1", { blockerTaskID: "task-2", blockedTaskID: "task-1" }),
      {
        wrapper: testWrapper(services, queryClient),
      },
    );

    await act(async () => {
      result.current.submit({ kind: "remove" });
    });
    await waitFor(() => {
      expect(result.current.pending).toBe(true);
    });
    expect(queryClient.getQueryData(openTaskKey)).toEqual(detail);

    const updatedDetail = { ...detail, title: "Updated while removal is pending" };
    queryClient.setQueryData(openTaskKey, updatedDetail);
    await act(async () => {
      response.reject(new Error("offline"));
    });

    await waitFor(() => {
      expect(result.current.pending).toBe(false);
    });
    expect(queryClient.getQueryData(openTaskKey)).toEqual(updatedDetail);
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
