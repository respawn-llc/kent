import { useMemo } from "react";
import { useQueryClient, type QueryClient } from "@tanstack/react-query";
import { useAtomSet, useAtomValue } from "@effect/atom-react";
import { useTranslation } from "react-i18next";
import { WorkflowTaskDependencyError, type TaskDependencyDirection, type TaskDependencyItem } from "@/api";
import {
  invalidateProjectBoardQueries,
  keyedQueryAction,
  queryKeys,
  requestFailureMessage,
  useAppServices,
  useStatusController,
  type TaskSearchResult,
  type AppServices,
} from "@/app-facade";
import type { TaskDependencyPair } from "./dependencyCache";

export type DependencyInteraction =
  | Readonly<{ kind: "persisted"; taskID: string; onChanged?: (() => void) | undefined }>
  | Readonly<{
      kind: "prepared";
      onRemove(direction: TaskDependencyDirection, item: TaskDependencyItem): void;
      onSelect(direction: TaskDependencyDirection, result: TaskSearchResult): void;
    }>;
type Submission = Readonly<{
  kind: "add" | "remove";
  onSuccess?: (() => void) | undefined;
  onChanged?: (() => void) | undefined;
}>;

function createDependencyActions({
  api,
  client,
  projectID,
  pair,
  report,
}: Readonly<{
  api: AppServices["api"];
  client: QueryClient;
  projectID: string;
  pair: TaskDependencyPair;
  report(kind: Submission["kind"], error: unknown): void;
}>) {
  const mutationKey = ["task-dependency", pair.blockerTaskID, pair.blockedTaskID] as const;
  return keyedQueryAction(client, mutationKey, {
    mutationFn: async (input: Submission) =>
      input.kind === "add"
        ? api.addTaskDependency(pair.blockerTaskID, pair.blockedTaskID)
        : api.removeTaskDependency(pair.blockerTaskID, pair.blockedTaskID),
    onError(error, input) {
      report(input.kind, error);
    },
    async onSuccess(_response, input) {
      await Promise.all([
        client.invalidateQueries({ queryKey: queryKeys.task(pair.blockerTaskID) }),
        client.invalidateQueries({ queryKey: queryKeys.task(pair.blockedTaskID) }),
        invalidateProjectBoardQueries(client, projectID),
        client.invalidateQueries({ queryKey: queryKeys.projectTaskListsRoot(projectID) }),
      ]);
      input.onChanged?.();
      input.onSuccess?.();
    },
  });
}

export function useTaskDependencyActions(projectID: string, pair: TaskDependencyPair) {
  const { api } = useAppServices();
  const client = useQueryClient();
  const { t } = useTranslation();
  const { push } = useStatusController();
  const { blockerTaskID, blockedTaskID } = pair;
  const model = useMemo(
    () =>
      createDependencyActions({
        api,
        client,
        projectID,
        pair: { blockerTaskID, blockedTaskID },
        report(kind, error) {
          let body: string;
          if (error instanceof WorkflowTaskDependencyError) {
            body = t(
              kind === "add"
                ? "task.dependenciesRejected"
                : error.reason === "missing_task"
                  ? "app.requestFailure.taskMissing"
                  : "task.dependenciesRemoveRejected",
            );
          } else {
            body = requestFailureMessage(error, t, t("app.requestFailure.generic"));
          }
          push({
            id: `task-dependency-${kind}-error`,
            body,
            tone: "danger",
            title: t(kind === "add" ? "task.dependenciesAddFailed" : "task.dependenciesRemoveFailed"),
            durationMs: kind === "remove" ? 5000 : Infinity,
          });
        },
      }),
    [api, client, projectID, blockerTaskID, blockedTaskID, t, push],
  );
  return {
    pending: useAtomValue(model.pending),
    submit: useAtomSet(model.submit, { mode: "value" }),
  };
}
