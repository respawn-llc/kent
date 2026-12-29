import { useMemo, useState } from "react";
import { useQueryClient, type QueryClient } from "@tanstack/react-query";
import { useAtomSet, useAtomValue } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as Effect from "effect/Effect";
import type {
  WorkflowExecutionTargetSelection,
  WorkflowExecutionTargetSelectionMode,
  WorkflowExecutionTargetSelectionRequirement,
  TaskMovePreviewResponse,
  MovePreviewBlocker,
} from "@/api";
import {
  worktreeSetupRecovery,
  errorMessage,
  RpcError,
  executionTargetChoiceFailure,
  type ExecutionTargetChoiceFailure,
  type WorktreeSetupRecovery,
} from "@/api";
import { reportNonCancelledError, useAppServices } from "@/app-facade";
import {
  initialExecutionTargetSelectionDraft,
  moveTaskInitiatingAction,
  taskInitiatingActionTaskID,
  type ExecutionTargetSelectionDraft,
  type TaskInitiatingAction,
  type TaskInitiatingActionResult,
} from "./executionTargetContinuation";
import { pendingTaskIDs, submitTaskRequest } from "./taskRequests";

export type PendingTaskInitiatingAction =
  | Readonly<{
      kind: "move_preview";
      action: Extract<TaskInitiatingAction, { kind: "move" }>;
      preview: TaskMovePreviewResponse;
    }>
  | Readonly<{
      kind: "dependency_confirmation";
      action: TaskInitiatingAction;
      unsatisfiedDependencyCount: number;
    }>
  | Readonly<{
      kind: "execution_target";
      action: TaskInitiatingAction;
      requirement: WorkflowExecutionTargetSelectionRequirement;
      selection: ExecutionTargetSelectionDraft;
      choiceFailure: ExecutionTargetChoiceFailure | null;
    }>
  | Readonly<{
      kind: "setup_recovery";
      action: TaskInitiatingAction;
      failure: WorktreeSetupRecovery;
      choiceFailure: ExecutionTargetChoiceFailure | null;
      retrySelection?: WorkflowExecutionTargetSelection;
    }>;

type Options = Readonly<{
  execute(
    action: TaskInitiatingAction,
    selection?: WorkflowExecutionTargetSelection,
  ): Promise<TaskInitiatingActionResult>;
  onApplied(result: TaskInitiatingActionResult): void | Promise<void>;
  onAppliedError(error: unknown, result: TaskInitiatingActionResult): void;
  onError(action: TaskInitiatingAction, error: unknown): void;
}>;

type Preview = Readonly<{
  taskID: string;
  targetNodeID: string;
  execute(): Promise<TaskMovePreviewResponse>;
  onBlocked(reason: MovePreviewBlocker): void;
  onError(error: unknown): void;
}>;

function createTaskInitiatingActions(client: QueryClient) {
  const run = Atom.fn<
    Options &
      Readonly<{
        action: TaskInitiatingAction;
        selection?: WorkflowExecutionTargetSelection;
        onConfirmation(pending: PendingTaskInitiatingAction): void;
        onCompleted(): void;
      }>
  >()(
    (input) =>
      Effect.gen(function* () {
        const { action, selection } = input;
        const taskID = taskInitiatingActionTaskID(action);
        yield* submitTaskRequest(client, taskID, action.kind === "resume" ? "resume" : "start-move", {
          mutationFn: async () => input.execute(action, selection),
          async onSuccess(result) {
            const { response } = result;
            if (response.outcome === "dependency_confirmation_required") {
              input.onConfirmation({
                kind: "dependency_confirmation",
                action,
                unsatisfiedDependencyCount: response.unsatisfiedDependencyCount,
              });
              return;
            }
            if (response.outcome === "selection_required") {
              input.onConfirmation({
                kind: "execution_target",
                action,
                requirement: response.selectionRequired,
                selection: initialExecutionTargetSelectionDraft(response.selectionRequired),
                choiceFailure: null,
              });
              return;
            }
            input.onCompleted();
            try {
              await input.onApplied(result);
            } catch (error) {
              reportNonCancelledError(error, (failure) => {
                input.onAppliedError(failure, result);
              });
            }
          },
          onError(error) {
            const failure = worktreeSetupRecovery(error);
            if (failure !== null) {
              input.onConfirmation({
                kind: "setup_recovery",
                action,
                failure,
                choiceFailure: null,
                ...(selection === undefined ? {} : { retrySelection: selection }),
              });
            } else input.onError(action, error);
          },
        });
      }),
    { concurrent: true },
  );
  const preview = Atom.fn<
    Preview & Readonly<{ onConfirmation(pending: PendingTaskInitiatingAction): void }>
  >()(
    (input) =>
      Effect.gen(function* () {
        yield* submitTaskRequest(client, input.taskID, "start-move", {
          mutationFn: input.execute,
          onSuccess(response) {
            if (response.outcome === "no_op") return;
            if (response.outcome === "blocked") {
              input.onBlocked(response.blocked.reason);
              return;
            }
            input.onConfirmation({
              kind: "move_preview",
              action: moveTaskInitiatingAction({ taskID: input.taskID, targetNodeID: input.targetNodeID }),
              preview: response,
            });
          },
          onError: input.onError,
        });
      }),
    { concurrent: true },
  );
  return {
    startMove: pendingTaskIDs(client, "start-move"),
    resume: pendingTaskIDs(client, "resume"),
    run,
    preview,
  } as const;
}

export function useTaskInitiatingActionController(options: Options) {
  const { logger } = useAppServices();
  const client = useQueryClient();
  const model = useMemo(() => createTaskInitiatingActions(client), [client]);
  const [pending, setPending] = useState<PendingTaskInitiatingAction | null>(null);
  const pendingStartMoveTaskIDs = useAtomValue(model.startMove);
  const pendingResumeTaskIDs = useAtomValue(model.resume);
  const submit = useAtomSet(model.run, { mode: "value" });
  const preview = useAtomSet(model.preview, { mode: "value" });
  const confirmationTaskID = pending === null ? null : taskInitiatingActionTaskID(pending.action);
  return {
    pending,
    confirmationTaskID,
    pendingStartMoveTaskIDs,
    pendingResumeTaskIDs,
    running:
      pending !== null &&
      (pending.action.kind === "resume" ? pendingResumeTaskIDs : pendingStartMoveTaskIDs).has(
        taskInitiatingActionTaskID(pending.action),
      ),
    run: (action: TaskInitiatingAction, selection?: WorkflowExecutionTargetSelection) => {
      const confirmation =
        pending !== null && taskInitiatingActionTaskID(pending.action) === taskInitiatingActionTaskID(action)
          ? pending
          : null;
      submit({
        ...options,
        action,
        ...(selection === undefined ? {} : { selection }),
        onConfirmation: setPending,
        onError: (failedAction, error) => {
          void logger.append("warn", "Task initiating action failed.", {
            taskID: taskInitiatingActionTaskID(failedAction),
            action: failedAction.kind,
            error: errorMessage(error),
            ...(error instanceof RpcError
              ? {
                  method: error.method,
                  code: error.code,
                  ...(error.data === undefined ? {} : { details: errorMessage(error.data) }),
                }
              : {}),
          });
          const choiceFailure = executionTargetChoiceFailure(error);
          if (
            choiceFailure !== null &&
            (confirmation?.kind === "execution_target" || confirmation?.kind === "setup_recovery")
          ) {
            setPending({ ...confirmation, choiceFailure });
          } else {
            options.onError(failedAction, error);
          }
        },
        onCompleted: () => {
          setPending((current) =>
            current?.action === action || (confirmation !== null && current?.action === confirmation.action)
              ? null
              : current,
          );
        },
      });
    },
    preview: (input: Preview) => {
      preview({ ...input, onConfirmation: setPending });
    },
    close: () => {
      setPending(null);
    },
    selectMode: (mode: WorkflowExecutionTargetSelectionMode) => {
      setPending((current) =>
        current?.kind === "execution_target"
          ? { ...current, selection: { ...current.selection, mode }, choiceFailure: null }
          : current,
      );
    },
    setCustomRef: (customRef: string | null) => {
      setPending((current) =>
        current?.kind === "execution_target"
          ? { ...current, selection: { ...current.selection, customRef }, choiceFailure: null }
          : current,
      );
    },
    clearChoiceFailure: () => {
      setPending((current) =>
        current?.kind === "execution_target" ? { ...current, choiceFailure: null } : current,
      );
    },
  } as const;
}

export type TaskInitiatingActionController = ReturnType<typeof useTaskInitiatingActionController>;
