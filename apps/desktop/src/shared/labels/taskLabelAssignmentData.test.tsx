import { QueryClient, QueryClientProvider, QueryObserver, useQueryClient } from "@tanstack/react-query";
import { RegistryProvider } from "@effect/atom-react";
import { act, fireEvent, render, renderHook, screen, waitFor, within } from "@testing-library/react";
import { beforeEach, describe, expect, it, mock, vi } from "bun:test";
import { useMemo, type ReactNode } from "react";
import { I18nextProvider } from "react-i18next";

import type { ApiService, ProjectLabelCatalog, TaskLabelAssignment } from "@/api";
import { createInstance } from "i18next";
import { useStableCallback } from "@/ui";
import { pruneDeletedLabelFromExistingCaches, removeDeletedTaskFromExistingCaches } from "./taskLabelCache";

const taskID = "00000000-0000-4000-8000-000000000001";
const projectID = "project-1";
const alphaID = "38bf0da7-a3f7-4c15-bc5f-c8fca538e667";
const betaID = "942495c2-5958-4959-8445-94046ad74fbd";
const remoteID = "2d6d42a1-461d-4a31-b8ad-858e98ea4058";
type CachedTask = Readonly<{ id: string; labelIDs: readonly string[] }>;

const actualAppFacade = await import("@/app-facade");
const { queryAtom, queryKeys } = actualAppFacade;
const appServiceMocks = {
  getTaskLabels: vi.fn<ApiService["getTaskLabels"]>(),
  updateTaskLabels: vi.fn<ApiService["updateTaskLabels"]>(),
};
await mock.module("@/app-facade", () => ({
  ...actualAppFacade,
  useAppServices: () => ({ api: appServiceMocks }),
}));
const { createTaskLabelAssignmentModel, useTaskLabelAssignmentModel } =
  await import("./taskLabelAssignmentData");
const { TaskLabelAssignmentFeedback } = await import("./TaskLabelAssignmentFeedback");

describe("Task Label assignments", () => {
  beforeEach(() => {
    appServiceMocks.getTaskLabels.mockReset();
    appServiceMocks.updateTaskLabels.mockReset();
  });

  it("cancels the exact assignment, installs the normalized response, and refreshes authority", async () => {
    appServiceMocks.getTaskLabels.mockResolvedValueOnce(assignment([]));
    const update = deferred<TaskLabelAssignment>();
    appServiceMocks.updateTaskLabels.mockReturnValueOnce(update.promise);
    const queryClient = createQueryClient([alphaID, betaID]);
    const scheduleCatalogRefresh = vi.fn();
    const scheduleTaskAssignmentRefresh = vi.fn();
    const cancel = vi.spyOn(queryClient, "cancelQueries");
    const { result } = renderHook(
      () =>
        useAssignment({
          projectID,
          scheduleCatalogRefresh,
          scheduleTaskAssignmentRefresh,
          taskID,
        }),
      { wrapper: createWrapper(queryClient) },
    );

    await waitFor(() => {
      expect(result.current.isPending).toBe(false);
      expect(result.current.selectedLabelIDs).toEqual([]);
    });
    expect(appServiceMocks.getTaskLabels).toHaveBeenCalledWith(taskID);

    act(() => {
      result.current.setSelected(alphaID, true);
    });
    expect(result.current.selectedLabelIDs).toEqual([alphaID]);
    expect(result.current.pendingLabelIDs).toEqual([alphaID]);
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledWith(taskID, [alphaID], []);
    });

    update.resolve(assignment([alphaID, betaID]));
    await waitFor(() => {
      expect(result.current.pendingLabelIDs).toEqual([]);
    });
    expect(cancel).toHaveBeenCalledWith(
      { queryKey: queryKeys.taskLabels(taskID), exact: true },
      { revert: false, silent: true },
    );
    expect(queryClient.getQueryData<TaskLabelAssignment>(queryKeys.taskLabels(taskID))).toEqual(
      assignment([alphaID, betaID]),
    );
    expect(queryClient.getQueryData<CachedTask>(queryKeys.task(taskID))).toMatchObject({
      labelIDs: [alphaID, betaID],
    });
    expect(scheduleCatalogRefresh).not.toHaveBeenCalled();
    expect(scheduleTaskAssignmentRefresh).toHaveBeenCalledWith(taskID);
  });

  it("auto-selects and preserves queued created Labels while the catalog query is still loading", async () => {
    appServiceMocks.getTaskLabels.mockResolvedValueOnce(assignment([]));
    const beta = deferred<TaskLabelAssignment>();
    const alpha = deferred<TaskLabelAssignment>();
    const remote = deferred<TaskLabelAssignment>();
    appServiceMocks.updateTaskLabels
      .mockReturnValueOnce(beta.promise)
      .mockReturnValueOnce(alpha.promise)
      .mockReturnValueOnce(remote.promise);
    const queryClient = createQueryClient([]);
    queryClient.removeQueries({
      queryKey: queryKeys.projectLabels(projectID),
      exact: true,
    });
    const scheduleCatalogRefresh = vi.fn();
    const scheduleTaskAssignmentRefresh = vi.fn();
    const invalidate = vi.spyOn(queryClient, "invalidateQueries");
    const { result } = renderHook(
      () =>
        useAssignment({
          projectID,
          scheduleCatalogRefresh,
          scheduleTaskAssignmentRefresh,
          taskID,
        }),
      {
        wrapper: createWrapper(queryClient),
      },
    );
    await waitFor(() => {
      expect(result.current.isPending).toBe(false);
    });

    act(() => {
      result.current.setSelected(betaID, true);
      result.current.setSelected(alphaID, true);
      result.current.setSelected(remoteID, true);
    });
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledTimes(1);
    });
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenLastCalledWith(taskID, [betaID], []);
    });

    await act(async () => {
      beta.resolve(assignment([betaID]));
      await beta.promise;
    });
    await waitFor(() => {
      expect(scheduleCatalogRefresh).toHaveBeenCalledTimes(1);
      expect(scheduleTaskAssignmentRefresh).toHaveBeenCalledWith(taskID);
    });
    expect(invalidate).toHaveBeenCalledWith({
      queryKey: queryKeys.projectTaskListsRoot(projectID),
      refetchType: "active",
    });
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledTimes(1);
    });

    act(() => {
      queryClient.setQueryData(queryKeys.taskLabels(taskID), assignment([betaID]));
      queryClient.setQueryData(queryKeys.projectLabels(projectID), {
        projectID,
        labels: [
          { id: betaID, name: "Beta" },
          { id: alphaID, name: "Alpha" },
          { id: remoteID, name: "Remote" },
        ],
      });
    });

    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledTimes(2);
    });
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenLastCalledWith(taskID, [alphaID], []);
    });

    await act(async () => {
      alpha.resolve(assignment([alphaID]));
      await alpha.promise;
    });
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledTimes(3);
    });
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenLastCalledWith(taskID, [remoteID], []);
    });

    await act(async () => {
      remote.resolve(assignment([betaID, alphaID, remoteID]));
      await remote.promise;
    });
    await waitFor(() => {
      expect(result.current.pendingLabelIDs).toEqual([]);
    });
    expect([...result.current.selectedLabelIDs].sort()).toEqual([alphaID, betaID, remoteID].sort());
    expect(scheduleTaskAssignmentRefresh).toHaveBeenCalledTimes(3);
  });

  it("rolls back a failed current intent and retains per-Label Retry", async () => {
    appServiceMocks.getTaskLabels.mockResolvedValueOnce(assignment([]));
    const first = deferred<TaskLabelAssignment>();
    const second = deferred<TaskLabelAssignment>();
    appServiceMocks.updateTaskLabels.mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise);
    const queryClient = createQueryClient([alphaID]);
    const { result } = renderHook(
      () =>
        useAssignment({
          projectID,
          scheduleCatalogRefresh: vi.fn(),
          scheduleTaskAssignmentRefresh: vi.fn(),
          taskID,
        }),
      { wrapper: createWrapper(queryClient) },
    );
    await waitFor(() => {
      expect(result.current.isPending).toBe(false);
    });

    act(() => {
      result.current.setSelected(alphaID, true);
    });
    expect(result.current.selectedLabelIDs).toEqual([alphaID]);
    const failure = new Error("assignment failed");
    first.reject(failure);

    await waitFor(() => {
      expect(result.current.selectedLabelIDs).toEqual([]);
      expect(result.current.pendingLabelIDs).toEqual([]);
      expect(result.current.failures).toEqual([
        {
          desiredSelected: true,
          error: failure,
          labelID: alphaID,
        },
      ]);
    });

    act(() => {
      result.current.retry(alphaID);
    });
    expect(result.current.selectedLabelIDs).toEqual([alphaID]);
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledTimes(2);
    });
    second.resolve(assignment([alphaID]));
    await waitFor(() => {
      expect(result.current.failures).toEqual([]);
      expect(result.current.pendingLabelIDs).toEqual([]);
    });
  });

  it("coalesces rapid add-remove-add and serializes another Label behind it", async () => {
    appServiceMocks.getTaskLabels.mockResolvedValueOnce(assignment([]));
    const alpha = deferred<TaskLabelAssignment>();
    const beta = deferred<TaskLabelAssignment>();
    appServiceMocks.updateTaskLabels.mockReturnValueOnce(alpha.promise).mockReturnValueOnce(beta.promise);
    const queryClient = createQueryClient([alphaID, betaID]);
    const { result } = renderHook(
      () =>
        useAssignment({
          projectID,
          scheduleCatalogRefresh: vi.fn(),
          scheduleTaskAssignmentRefresh: vi.fn(),
          taskID,
        }),
      { wrapper: createWrapper(queryClient) },
    );
    await waitFor(() => {
      expect(result.current.isPending).toBe(false);
    });

    act(() => {
      result.current.setSelected(alphaID, true);
      result.current.setSelected(alphaID, false);
      result.current.setSelected(alphaID, true);
      result.current.setSelected(betaID, true);
    });
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledTimes(1);
    });
    expect(result.current.selectedLabelIDs).toEqual([alphaID, betaID]);

    alpha.resolve(assignment([alphaID, remoteID]));
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledTimes(2);
    });
    expect(queryClient.getQueryData<TaskLabelAssignment>(queryKeys.taskLabels(taskID))).toEqual(
      assignment([alphaID]),
    );
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenLastCalledWith(taskID, [betaID], []);
    });
    beta.resolve(assignment([alphaID, betaID]));

    await waitFor(() => {
      expect(result.current.pendingLabelIDs).toEqual([]);
    });
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledTimes(2);
    });
  });

  it("lets a background assignment result normalize queued Labels without replacing the in-flight intent", async () => {
    appServiceMocks.getTaskLabels.mockResolvedValueOnce(assignment([]));
    const update = deferred<TaskLabelAssignment>();
    appServiceMocks.updateTaskLabels.mockReturnValueOnce(update.promise);
    const queryClient = createQueryClient([alphaID, betaID]);
    const { result } = renderHook(
      () =>
        useAssignment({
          projectID,
          scheduleCatalogRefresh: vi.fn(),
          scheduleTaskAssignmentRefresh: vi.fn(),
          taskID,
        }),
      { wrapper: createWrapper(queryClient) },
    );
    await waitFor(() => {
      expect(result.current.isPending).toBe(false);
    });

    act(() => {
      result.current.setSelected(alphaID, true);
      result.current.setSelected(betaID, true);
    });
    queryClient.setQueryData(queryKeys.taskLabels(taskID), assignment([betaID]));

    await waitFor(() => {
      expect(result.current.selectedLabelIDs).toEqual([betaID, alphaID]);
      expect(result.current.pendingLabelIDs).toEqual([alphaID]);
    });
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledTimes(1);
    });

    update.resolve(assignment([alphaID, betaID]));
    await waitFor(() => {
      expect(result.current.pendingLabelIDs).toEqual([]);
    });
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledTimes(1);
    });
  });

  it("shares server query data without sharing destination pending or failure state", async () => {
    appServiceMocks.getTaskLabels.mockResolvedValueOnce(assignment([]));
    const update = deferred<TaskLabelAssignment>();
    appServiceMocks.updateTaskLabels.mockReturnValueOnce(update.promise);
    const queryClient = createQueryClient([alphaID]);
    const { result } = renderHook(
      () =>
        [
          useAssignment({
            projectID,
            scheduleCatalogRefresh: vi.fn(),
            scheduleTaskAssignmentRefresh: vi.fn(),
            taskID,
          }),
          useAssignment({
            projectID,
            scheduleCatalogRefresh: vi.fn(),
            scheduleTaskAssignmentRefresh: vi.fn(),
            taskID,
          }),
        ] as const,
      { wrapper: createWrapper(queryClient) },
    );
    await waitFor(() => {
      expect(result.current[0].isPending).toBe(false);
      expect(result.current[1].isPending).toBe(false);
    });

    act(() => {
      result.current[0].setSelected(alphaID, true);
    });
    expect(result.current[0].pendingLabelIDs).toEqual([alphaID]);
    expect(result.current[1].pendingLabelIDs).toEqual([]);

    const failure = new Error("first destination failed");
    update.reject(failure);
    await waitFor(() => {
      expect(result.current[0].failures).toHaveLength(1);
    });
    expect(result.current[1].failures).toEqual([]);
    expect(queryClient.getQueryData<TaskLabelAssignment>(queryKeys.taskLabels(taskID))).toEqual(
      assignment([]),
    );
  });

  it("refreshes the authoritative assignment after out-of-order destination responses", async () => {
    appServiceMocks.getTaskLabels.mockResolvedValueOnce(assignment([]));
    const older = deferred<TaskLabelAssignment>();
    const newer = deferred<TaskLabelAssignment>();
    appServiceMocks.updateTaskLabels.mockReturnValueOnce(older.promise).mockReturnValueOnce(newer.promise);
    const queryClient = createQueryClient([alphaID, betaID]);
    let authoritative = assignment([]);
    const scheduleTaskAssignmentRefresh = vi.fn(() => {
      queryClient.setQueryData(queryKeys.taskLabels(taskID), authoritative);
    });
    const { result } = renderHook(
      () =>
        [
          useAssignment({
            projectID,
            scheduleCatalogRefresh: vi.fn(),
            scheduleTaskAssignmentRefresh,
            taskID,
          }),
          useAssignment({
            projectID,
            scheduleCatalogRefresh: vi.fn(),
            scheduleTaskAssignmentRefresh,
            taskID,
          }),
        ] as const,
      { wrapper: createWrapper(queryClient) },
    );
    await waitFor(() => {
      expect(result.current[0].isPending).toBe(false);
      expect(result.current[1].isPending).toBe(false);
    });

    act(() => {
      result.current[0].setSelected(alphaID, true);
      result.current[1].setSelected(betaID, true);
    });
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledTimes(2);
    });

    authoritative = assignment([alphaID, betaID]);
    newer.resolve(authoritative);
    await waitFor(() => {
      expect(result.current[1].pendingLabelIDs).toEqual([]);
    });
    older.resolve(assignment([alphaID]));
    await waitFor(() => {
      expect(result.current[0].pendingLabelIDs).toEqual([]);
    });

    expect(scheduleTaskAssignmentRefresh).toHaveBeenCalledTimes(2);
    expect(queryClient.getQueryData<TaskLabelAssignment>(queryKeys.taskLabels(taskID))).toEqual(
      authoritative,
    );
  });

  it("does not restore a Label deleted while an assignment response is late", async () => {
    appServiceMocks.getTaskLabels.mockResolvedValueOnce(assignment([]));
    const update = deferred<TaskLabelAssignment>();
    appServiceMocks.updateTaskLabels.mockReturnValueOnce(update.promise);
    const queryClient = createQueryClient([alphaID]);
    const { result } = renderHook(
      () =>
        useAssignment({
          projectID,
          scheduleCatalogRefresh: vi.fn(),
          scheduleTaskAssignmentRefresh: vi.fn(),
          taskID,
        }),
      {
        wrapper: createWrapper(queryClient),
      },
    );
    await waitFor(() => {
      expect(result.current.isPending).toBe(false);
    });

    act(() => {
      result.current.setSelected(alphaID, true);
    });
    act(() => {
      queryClient.setQueryData(queryKeys.projectLabels(projectID), { projectID, labels: [] });
      pruneDeletedLabelFromExistingCaches(queryClient, projectID, alphaID);
    });
    update.resolve(assignment([alphaID]));

    await waitFor(() => {
      expect(result.current.pendingLabelIDs).toEqual([]);
    });
    expect(queryClient.getQueryData<TaskLabelAssignment>(queryKeys.taskLabels(taskID))).toEqual(
      assignment([]),
    );
    expect(queryClient.getQueryData<CachedTask>(queryKeys.task(taskID))).toMatchObject({
      labelIDs: [],
    });
  });

  it("stops a queued assignment when the Task is deleted during the in-flight request", async () => {
    appServiceMocks.getTaskLabels.mockResolvedValueOnce(assignment([]));
    const update = deferred<TaskLabelAssignment>();
    appServiceMocks.updateTaskLabels.mockReturnValueOnce(update.promise);
    const queryClient = createQueryClient([alphaID, betaID]);
    const { result } = renderHook(
      () =>
        useAssignment({
          projectID,
          scheduleCatalogRefresh: vi.fn(),
          scheduleTaskAssignmentRefresh: vi.fn(),
          taskID,
        }),
      { wrapper: createWrapper(queryClient) },
    );
    await waitFor(() => {
      expect(result.current.isPending).toBe(false);
    });

    act(() => {
      result.current.setSelected(alphaID, true);
      result.current.setSelected(betaID, true);
    });
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledTimes(1);
    });
    removeDeletedTaskFromExistingCaches(queryClient, taskID);
    update.resolve(assignment([alphaID]));

    await waitFor(() => {
      expect(result.current.pendingLabelIDs).toEqual([]);
      expect(result.current.failures).toEqual([]);
    });
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledTimes(1);
    });
    const deletedAssignment = queryClient.getQueryData(queryKeys.taskLabels(taskID));
    const deletedTask = queryClient.getQueryData(queryKeys.task(taskID));
    expect(deletedAssignment).toBeUndefined();
    expect(deletedTask).toBeUndefined();
  });

  it("retries a mounted row owner without cached Task data", async () => {
    const appI18n = createInstance();
    await appI18n.init({ lng: "en", resources: {} });
    appServiceMocks.getTaskLabels
      .mockRejectedValueOnce(new Error("load failed"))
      .mockResolvedValueOnce(assignment([]));
    appServiceMocks.updateTaskLabels.mockResolvedValueOnce(assignment([alphaID]));
    const queryClient = createQueryClient([alphaID]);
    queryClient.removeQueries({ queryKey: queryKeys.task(taskID), exact: true });
    const scheduleCatalogRefresh = vi.fn();
    const scheduleTaskAssignmentRefresh = vi.fn();
    function Row() {
      const assignment = useAssignment({
        projectID,
        scheduleCatalogRefresh,
        scheduleTaskAssignmentRefresh,
        taskID,
      });
      return (
        <>
          <TaskLabelAssignmentFeedback assignment={assignment} />
          <button
            disabled={assignment.isPending || assignment.error !== null}
            onClick={() => {
              assignment.setSelected(alphaID, true);
            }}
            type="button"
          >
            Select test label
          </button>
        </>
      );
    }
    render(
      <I18nextProvider i18n={appI18n}>
        <Row />
      </I18nextProvider>,
      { wrapper: createWrapper(queryClient) },
    );

    const alert = await screen.findByRole("alert");
    fireEvent.click(within(alert).getByRole("button"));
    await waitFor(() => {
      expect(screen.queryByRole("alert")).toBeNull();
    });
    expect(appServiceMocks.getTaskLabels).toHaveBeenCalledTimes(2);
    expect(appServiceMocks.updateTaskLabels).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button"));
    await waitFor(() => {
      expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledWith(taskID, [alphaID], []);
    });
  });

  it("discards unsent selections after owner cleanup while the submitted request completes", async () => {
    for (const succeeds of [true, false]) {
      appServiceMocks.getTaskLabels.mockReset();
      appServiceMocks.getTaskLabels.mockResolvedValue(assignment([]));
      appServiceMocks.updateTaskLabels.mockReset();
      const update = deferred<TaskLabelAssignment>();
      appServiceMocks.updateTaskLabels.mockReturnValueOnce(update.promise);
      const queryClient = createQueryClient([alphaID, betaID]);
      const scheduleCatalogRefresh = vi.fn();
      const scheduleTaskAssignmentRefresh = vi.fn();
      const input = {
        projectID,
        scheduleCatalogRefresh,
        scheduleTaskAssignmentRefresh,
        taskID,
      };
      const view = renderHook(() => useAssignment(input), {
        wrapper: createWrapper(queryClient),
      });
      await waitFor(() => {
        expect(view.result.current.isPending).toBe(false);
      });

      act(() => {
        view.result.current.setSelected(alphaID, true);
        view.result.current.setSelected(betaID, true);
      });
      await waitFor(() => {
        expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledTimes(1);
      });
      view.unmount();
      await waitFor(() => {
        expect(
          queryClient
            .getQueryCache()
            .find({ queryKey: queryKeys.taskLabels(taskID) })
            ?.getObserversCount(),
        ).toBe(0);
      });
      if (succeeds) {
        update.resolve(assignment([alphaID]));
      } else {
        update.reject(new Error("late failure"));
      }
      await update.promise.catch(() => undefined);
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 0);
      });

      expect(queryClient.getQueryData<TaskLabelAssignment>(queryKeys.taskLabels(taskID))).toEqual(
        assignment(succeeds ? [alphaID] : []),
      );
      expect(queryClient.getQueryData<CachedTask>(queryKeys.task(taskID))).toMatchObject({
        labelIDs: succeeds ? [alphaID] : [],
      });
      expect(scheduleCatalogRefresh).not.toHaveBeenCalled();
      expect(scheduleTaskAssignmentRefresh).toHaveBeenCalledTimes(succeeds ? 1 : 0);
      await waitFor(() => {
        expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledTimes(1);
      });

      const { result: remountedResult, unmount: unmountRemounted } = renderHook(() => useAssignment(input), {
        wrapper: createWrapper(queryClient),
      });
      await waitFor(() => {
        expect(remountedResult.current.isPending).toBe(false);
      });
      expect(remountedResult.current.pendingLabelIDs).toEqual([]);
      expect(remountedResult.current.failures).toEqual([]);
      await waitFor(() => {
        expect(appServiceMocks.updateTaskLabels).toHaveBeenCalledTimes(1);
      });
      unmountRemounted();
    }
  });
});

function createQueryClient(labelIDs: readonly string[]): QueryClient {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  queryClient.setQueryData(queryKeys.projectLabels(projectID), {
    projectID,
    labels: labelIDs.map((id) => ({ id, name: id === alphaID ? "Alpha" : "Beta" })),
  });
  queryClient.setQueryData(queryKeys.task(taskID), {
    id: taskID,
    labelIDs: [],
  });
  return queryClient;
}

function createWrapper(queryClient: QueryClient) {
  return function Wrapper({ children }: Readonly<{ children: ReactNode }>) {
    return (
      <QueryClientProvider client={queryClient}>
        <RegistryProvider>{children}</RegistryProvider>
      </QueryClientProvider>
    );
  };
}

function useAssignment(
  input: Readonly<{
    projectID: string;
    taskID: string;
    scheduleCatalogRefresh(): void;
    scheduleTaskAssignmentRefresh(taskID: string): void;
  }>,
) {
  const client = useQueryClient();
  const scheduleCatalogRefresh = useStableCallback(input.scheduleCatalogRefresh);
  const scheduleTaskAssignmentRefresh = useStableCallback(input.scheduleTaskAssignmentRefresh);
  const { projectID: project, taskID: task } = input;
  const model = useMemo(
    () =>
      createTaskLabelAssignmentModel({
        api: appServiceMocks,
        catalog: queryAtom(
          new QueryObserver<ProjectLabelCatalog>(client, {
            queryKey: queryKeys.projectLabels(project),
            enabled: false,
          }),
        ),
        client,
        projectID: project,
        taskID: task,
        scheduleCatalogRefresh,
        scheduleTaskAssignmentRefresh,
      }),
    [client, project, task, scheduleCatalogRefresh, scheduleTaskAssignmentRefresh],
  );
  return useTaskLabelAssignmentModel(model);
}

function assignment(labelIDs: readonly string[]): TaskLabelAssignment {
  return { taskID, labelIDs };
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((promiseResolve, promiseReject) => {
    resolve = promiseResolve;
    reject = promiseReject;
  });
  return { promise, reject, resolve };
}
