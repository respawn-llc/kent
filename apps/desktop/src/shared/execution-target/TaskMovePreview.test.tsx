import { act, renderHook } from "@testing-library/react";
import { expect, it, vi } from "bun:test";
import { createTestServices, TestAppProviders } from "@/test-support/app-services";
import { deferred } from "@/test-support/chat-runtime";
import { executeTaskInitiatingAction, useTaskInitiatingActionController } from "@/shared/execution-target";
import { MovePreviewBlocker, type TaskMovePreviewResponse } from "@/api";

it("reports a refused move without executing it or opening confirmation", async () => {
  const services = createTestServices([]);
  const execute = vi.fn(async () => {
    throw new Error("A refused move must not execute.");
  });
  const onBlocked = vi.fn();
  const onError = vi.fn();
  const { result } = renderHook(
    () =>
      useTaskInitiatingActionController({
        execute,
        onApplied: vi.fn(),
        onAppliedError: vi.fn(),
        onError: vi.fn(),
      }),
    { wrapper: ({ children }) => <TestAppProviders services={services}>{children}</TestAppProviders> },
  );
  await act(async () => {
    result.current.preview({
      taskID: "00000000-0000-4000-8000-000000000001",
      targetNodeID: "node-2",
      execute: async () => ({
        outcome: "blocked",
        blocked: { reason: MovePreviewBlocker.LIFECYCLE_CONFLICT },
      }),
      onBlocked,
      onError,
    });
  });
  expect(onBlocked).toHaveBeenCalledWith(MovePreviewBlocker.LIFECYCLE_CONFLICT);
  expect(onError).not.toHaveBeenCalled();
  expect(execute).not.toHaveBeenCalled();
  expect(result.current.pending).toBeNull();
  expect(result.current.pendingStartMoveTaskIDs.size).toBe(0);
});

it("admits independent Task previews and replaces the dialog with the newest received preview", async () => {
  const services = createTestServices([]);
  const first = deferred<TaskMovePreviewResponse>();
  const second = deferred<TaskMovePreviewResponse>();
  const preview = vi
    .spyOn(services.api, "previewMoveTask")
    .mockReturnValueOnce(first.promise)
    .mockReturnValueOnce(second.promise);
  const { result } = renderHook(
    () => {
      const options: Parameters<typeof useTaskInitiatingActionController>[0] = {
        execute: async (action, selection) => executeTaskInitiatingAction(services.api, action, selection),
        onApplied: vi.fn(),
        onAppliedError: vi.fn(),
        onError: vi.fn(),
      };
      return {
        ...useTaskInitiatingActionController(options),
        other: useTaskInitiatingActionController(options),
      };
    },
    { wrapper: ({ children }) => <TestAppProviders services={services}>{children}</TestAppProviders> },
  );
  const firstID = "00000000-0000-4000-8000-000000000001";
  const secondID = "00000000-0000-4000-8000-000000000002";
  await act(async () => {
    for (const [taskID, controller] of [
      [firstID, result.current],
      [firstID, result.current.other],
      [secondID, result.current],
    ] as const) {
      controller.preview({
        taskID,
        targetNodeID: "node-2",
        execute: async () => services.api.previewMoveTask(taskID, "node-2"),
        onBlocked: vi.fn(),
        onError: vi.fn(),
      });
    }
  });
  expect(preview).toHaveBeenCalledTimes(2);
  expect(result.current.pendingStartMoveTaskIDs).toEqual(new Set([firstID, secondID]));
  expect(result.current.other.pendingStartMoveTaskIDs).toEqual(new Set([firstID, secondID]));
  const response: TaskMovePreviewResponse = {
    outcome: "transition",
    transition: {
      choices: [{ transitionKey: "next", label: "Next", sourceNodeDisplayName: "Plan", requiredValues: [] }],
    },
  };
  await act(async () => {
    second.resolve(response);
  });
  expect(result.current.confirmationTaskID).toBe(secondID);
  await act(async () => {
    first.resolve(response);
  });
  expect(result.current.confirmationTaskID).toBe(firstID);
  expect(result.current.pendingStartMoveTaskIDs.size).toBe(0);
  act(() => {
    result.current.close();
  });
  expect(result.current.pending).toBeNull();
});
