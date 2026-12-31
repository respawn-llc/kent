import { CancelledError } from "@tanstack/react-query";
import { act, renderHook } from "@testing-library/react";
import { describe, expect, it, vi } from "bun:test";
import { useMemo, type ReactNode } from "react";
import { TestAppProviders, createTestServices } from "@/test-support/app-services";

import type { TaskInitiatingActionResult } from "./executionTargetContinuation";
import {
  moveTaskInitiatingAction,
  proceedWithTaskInitiatingAction,
  resumeTaskInitiatingAction,
  startTaskInitiatingAction,
  type TaskInitiatingAction,
  useTaskInitiatingActionController,
} from "./index";

describe("task initiating action controller", () => {
  it("reports post-apply refresh failures but ignores cancellation", async () => {
    const action = resumeTaskInitiatingAction("00000000-0000-4000-8000-000000000001");
    const onAppliedError = vi.fn();
    const refreshFailure = new Error("refresh failed");
    let onAppliedFailure: unknown = refreshFailure;
    const { result } = renderHook(
      () =>
        useTaskInitiatingActionController({
          onError: vi.fn(),
          execute: async () => appliedResume(),
          onApplied: async () => {
            throw onAppliedFailure;
          },
          onAppliedError,
        }),
      { wrapper: Wrapper },
    );

    await act(async () => {
      result.current.run(action);
    });
    expect(onAppliedError).toHaveBeenCalledWith(refreshFailure, expect.objectContaining({ kind: "resume" }));

    onAppliedError.mockReset();
    onAppliedFailure = new CancelledError();
    await act(async () => {
      result.current.run(action);
    });
    expect(onAppliedError).not.toHaveBeenCalled();
  });

  it("keeps one action identity through dependency and target continuation", async () => {
    let callCount = 0;
    const execute = vi.fn(async (action: TaskInitiatingAction): Promise<TaskInitiatingActionResult> => {
      if (action.kind !== "start") {
        throw new Error("Controller test only supports Start actions.");
      }
      callCount += 1;
      return callCount === 1
        ? {
            kind: "start",
            response: {
              outcome: "dependency_confirmation_required",
              unsatisfiedDependencyCount: 2,
            },
          }
        : {
            kind: "start",
            response: {
              outcome: "selection_required",
              selectionRequired: { reason: "policy_requires_selection" },
            },
          };
    });
    const onApplied = vi.fn<(result: TaskInitiatingActionResult) => void>();
    const { result } = renderHook(
      () =>
        useTaskInitiatingActionController({ onError: vi.fn(), execute, onApplied, onAppliedError: vi.fn() }),
      { wrapper: Wrapper },
    );
    const action = startTaskInitiatingAction("00000000-0000-4000-8000-000000000001");

    await act(async () => {
      result.current.run(action);
    });
    expect(result.current.pending).toMatchObject({
      kind: "dependency_confirmation",
      action: { proceedDespiteDependencies: false },
      unsatisfiedDependencyCount: 2,
    });

    const dependencyPending = result.current.pending;
    if (dependencyPending?.kind !== "dependency_confirmation") {
      throw new Error("Expected dependency confirmation.");
    }
    act(() => {
      result.current.close();
    });
    await act(async () => {
      result.current.run(proceedWithTaskInitiatingAction(dependencyPending.action));
    });
    expect(result.current.pending).toMatchObject({
      kind: "execution_target",
      action: {
        proceedDespiteDependencies: true,
        setupOperationID: action.setupOperationID,
      },
    });

    act(() => {
      result.current.close();
    });
    expect(result.current.pending).toBeNull();
    expect(onApplied).not.toHaveBeenCalled();
  });

  it("prevents duplicate parent-owned submission", async () => {
    const completion = deferred<TaskInitiatingActionResult>();
    const execute = vi.fn(async (action: TaskInitiatingAction): Promise<TaskInitiatingActionResult> => {
      if (action.kind !== "start") {
        throw new Error("Controller test only supports Start actions.");
      }
      return completion.promise;
    });
    const { result } = renderHook(
      () =>
        useTaskInitiatingActionController({
          onError: vi.fn(),
          execute,
          onApplied: vi.fn(),
          onAppliedError: vi.fn(),
        }),
      { wrapper: Wrapper },
    );
    const action = startTaskInitiatingAction("00000000-0000-4000-8000-000000000001");
    await act(async () => {
      result.current.run(action);
      result.current.run(startTaskInitiatingAction("00000000-0000-4000-8000-000000000001"));
      completion.resolve({
        kind: "start",
        response: {
          outcome: "applied",
        },
      });
    });
    expect(execute).toHaveBeenCalledTimes(1);
  });

  it("runs another action after the active action settles without a continuation", async () => {
    const first = deferred<TaskInitiatingActionResult>();
    const execute = vi.fn(async (action: TaskInitiatingAction): Promise<TaskInitiatingActionResult> => {
      if (action.kind !== "resume") {
        throw new Error("Controller test only supports Resume actions.");
      }
      if (action.taskID === "00000000-0000-4000-8000-000000000001") {
        return first.promise;
      }
      return {
        kind: "resume",
        response: {
          outcome: "applied",
        },
      };
    });
    const { result } = renderHook(
      () =>
        useTaskInitiatingActionController({
          onError: vi.fn(),
          execute,
          onApplied: vi.fn(),
          onAppliedError: vi.fn(),
        }),
      { wrapper: Wrapper },
    );
    const firstAction = resumeTaskInitiatingAction("00000000-0000-4000-8000-000000000001");
    const secondAction = resumeTaskInitiatingAction("00000000-0000-4000-8000-000000000002");

    await act(async () => {
      result.current.run(firstAction);
      result.current.run(secondAction);
      first.resolve({
        kind: "resume",
        response: {
          outcome: "applied",
        },
      });
    });

    expect(execute.mock.calls.map(([action]) => action)).toEqual([firstAction, secondAction]);
  });

  it("runs independent Tasks while earlier Task requests remain pending", async () => {
    const first = deferred<TaskInitiatingActionResult>();
    const second = deferred<TaskInitiatingActionResult>();
    const execute = vi.fn(async (action: TaskInitiatingAction): Promise<TaskInitiatingActionResult> => {
      if (action.kind !== "resume") {
        throw new Error("Controller test only supports Resume actions.");
      }
      if (action.taskID === "00000000-0000-4000-8000-000000000001") return first.promise;
      if (action.taskID === "00000000-0000-4000-8000-000000000002") return second.promise;
      return appliedResume();
    });
    const { result } = renderHook(
      () =>
        useTaskInitiatingActionController({
          onError: vi.fn(),
          execute,
          onApplied: vi.fn(),
          onAppliedError: vi.fn(),
        }),
      { wrapper: Wrapper },
    );
    const actions = [
      resumeTaskInitiatingAction("00000000-0000-4000-8000-000000000001"),
      resumeTaskInitiatingAction("00000000-0000-4000-8000-000000000002"),
      resumeTaskInitiatingAction("00000000-0000-4000-8000-000000000003"),
    ] as const;

    await act(async () => {
      for (const action of actions) {
        result.current.run(action);
      }
    });
    expect(execute).toHaveBeenCalledTimes(3);
    await act(async () => {
      first.resolve(appliedResume());
      await first.promise;
    });
    await act(async () => {
      second.resolve(appliedResume());
    });

    expect(execute.mock.calls.map(([action]) => action)).toEqual([...actions]);
  });

  it("replaces the single confirmation with the newest response from an independent Task", async () => {
    const first = deferred<undefined>();
    const execute = vi.fn(async (action: TaskInitiatingAction): Promise<TaskInitiatingActionResult> => {
      if (action.kind !== "start") {
        throw new Error("Controller test only supports Start actions.");
      }
      if (action.taskID === "00000000-0000-4000-8000-000000000001") await first.promise;
      return {
        kind: "start",
        response: {
          outcome: "dependency_confirmation_required",
          unsatisfiedDependencyCount: 1,
        },
      };
    });
    const { result } = renderHook(
      () =>
        useTaskInitiatingActionController({
          onError: vi.fn(),
          execute,
          onApplied: vi.fn(),
          onAppliedError: vi.fn(),
        }),
      { wrapper: Wrapper },
    );
    const action = startTaskInitiatingAction("00000000-0000-4000-8000-000000000001");
    await act(async () => {
      result.current.run(action);
      result.current.run(startTaskInitiatingAction("00000000-0000-4000-8000-000000000002"));
    });
    expect(execute).toHaveBeenCalledTimes(2);
    expect(result.current.pending).toMatchObject({
      action: { taskID: "00000000-0000-4000-8000-000000000002" },
    });
    await act(async () => {
      first.resolve(undefined);
    });
    expect(result.current.pending).toMatchObject({
      action: { taskID: "00000000-0000-4000-8000-000000000001" },
    });
  });

  it("carries proceed intent through executable Move continuation", async () => {
    let callCount = 0;
    const execute = vi.fn(async (action: TaskInitiatingAction): Promise<TaskInitiatingActionResult> => {
      if (action.kind !== "move") {
        throw new Error("Move controller test requires a Move action.");
      }
      callCount += 1;
      return {
        kind: "move",
        response:
          callCount === 1
            ? {
                outcome: "dependency_confirmation_required",
                unsatisfiedDependencyCount: 1,
              }
            : {
                outcome: "selection_required",
                selectionRequired: { reason: "policy_requires_selection" },
              },
      };
    });
    const { result } = renderHook(
      () =>
        useTaskInitiatingActionController({
          onError: vi.fn(),
          execute,
          onApplied: vi.fn(),
          onAppliedError: vi.fn(),
        }),
      { wrapper: Wrapper },
    );

    await act(async () => {
      result.current.run(
        moveTaskInitiatingAction({
          taskID: "00000000-0000-4000-8000-000000000001",
          targetNodeID: "node-2",
        }),
      );
    });
    const dependencyPending = result.current.pending;
    if (dependencyPending?.kind !== "dependency_confirmation") {
      throw new Error("Expected dependency confirmation.");
    }
    act(() => {
      result.current.close();
    });
    await act(async () => {
      result.current.run(proceedWithTaskInitiatingAction(dependencyPending.action));
    });

    expect(result.current.pending).toMatchObject({
      kind: "execution_target",
      action: {
        kind: "move",
        input: {
          taskID: "00000000-0000-4000-8000-000000000001",
          targetNodeID: "node-2",
          proceedDespiteDependencies: true,
        },
      },
    });
  });

  it("preserves an existing Move proceed intent in its single input authority", () => {
    const action = moveTaskInitiatingAction({
      taskID: "00000000-0000-4000-8000-000000000001",
      targetNodeID: "node-2",
      proceedDespiteDependencies: true,
    });

    expect(action.input.proceedDespiteDependencies).toBe(true);
  });

  it("keeps the execution-target draft when the submitted action fails", async () => {
    let callCount = 0;
    const execute = vi.fn(async (action: TaskInitiatingAction): Promise<TaskInitiatingActionResult> => {
      if (action.kind !== "move") {
        throw new Error("Controller test requires a Move action.");
      }
      callCount += 1;
      if (callCount === 1) {
        return {
          kind: "move",
          response: {
            outcome: "selection_required",
            selectionRequired: { reason: "policy_requires_selection" },
          },
        };
      }
      throw new Error("execution target setup failed");
    });
    const { result } = renderHook(
      () =>
        useTaskInitiatingActionController({
          onError: vi.fn(),
          execute,
          onApplied: vi.fn(),
          onAppliedError: vi.fn(),
        }),
      { wrapper: Wrapper },
    );
    const action = moveTaskInitiatingAction({
      taskID: "00000000-0000-4000-8000-000000000001",
      targetNodeID: "node-2",
    });

    await act(async () => {
      result.current.run(action);
    });
    act(() => {
      result.current.selectMode("custom_ref");
      result.current.setCustomRef("feature/manual-move");
    });
    const pending = result.current.pending;
    if (pending?.kind !== "execution_target") {
      throw new Error("Expected execution target selection.");
    }

    await act(async () => {
      result.current.run(action, {
        mode: "custom_ref",
        customRef: "feature/manual-move",
      });
    });

    expect(result.current.pending).toMatchObject({
      kind: "execution_target",
      action,
      selection: { mode: "custom_ref", customRef: "feature/manual-move" },
    });
  });
});

function Wrapper({ children }: Readonly<{ children: ReactNode }>) {
  const services = useMemo(() => createTestServices([]), []);
  return <TestAppProviders services={services}>{children}</TestAppProviders>;
}

function deferred<T>(): Readonly<{
  promise: Promise<T>;
  resolve(value: T): void;
}> {
  let resolvePromise: ((value: T) => void) | undefined;
  const promise = new Promise<T>((resolve) => {
    resolvePromise = resolve;
  });
  return {
    promise,
    resolve(value) {
      if (resolvePromise === undefined) {
        throw new Error("Deferred promise resolver is unavailable.");
      }
      resolvePromise(value);
    },
  };
}

function appliedResume(): TaskInitiatingActionResult {
  return {
    kind: "resume",
    response: {
      outcome: "applied",
    },
  };
}
