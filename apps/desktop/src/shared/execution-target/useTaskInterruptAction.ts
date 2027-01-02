import { useMemo } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { useAtomSet } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import { useAppServices } from "@/app-facade";
import { submitTaskRequest, usePendingTaskIDs } from "./taskRequests";

export function useTaskInterruptAction(onSuccess: () => Promise<void>) {
  const { api } = useAppServices();
  const client = useQueryClient();
  const model = useMemo(() => {
    return Atom.fn<Readonly<{ taskID: string; onSuccess(): Promise<void>; onError(error: unknown): void }>>()(
      (input) =>
        submitTaskRequest(client, input.taskID, "interrupt", {
          mutationFn: async () => api.interruptTask(input.taskID),
          onSuccess: input.onSuccess,
          onError: input.onError,
        }),
      { concurrent: true },
    );
  }, [api, client]);
  const execute = useAtomSet(model, { mode: "value" });
  return {
    pendingTaskIDs: usePendingTaskIDs("interrupt"),
    execute: (taskID: string, onError: (error: unknown) => void) => {
      execute({ taskID, onSuccess, onError });
    },
  };
}
