import { useMemo } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { useAtomSet, useAtomValue } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import { useAppServices } from "@/app-facade";
import { pendingTaskIDs, submitTaskRequest } from "./taskRequests";

export function useTaskInterruptAction(onSuccess: () => Promise<void>) {
  const { api } = useAppServices();
  const client = useQueryClient();
  const model = useMemo(() => {
    const execute = Atom.fn<
      Readonly<{ taskID: string; onSuccess(): Promise<void>; onError(error: unknown): void }>
    >()(
      (input) =>
        submitTaskRequest(client, input.taskID, "interrupt", {
          mutationFn: async () => api.interruptTask(input.taskID),
          onSuccess: input.onSuccess,
          onError: input.onError,
        }),
      { concurrent: true },
    );
    return { pending: pendingTaskIDs(client, "interrupt"), execute } as const;
  }, [api, client]);
  const execute = useAtomSet(model.execute, { mode: "value" });
  return {
    pendingTaskIDs: useAtomValue(model.pending),
    execute: (taskID: string, onError: (error: unknown) => void) => {
      execute({ taskID, onSuccess, onError });
    },
  };
}
