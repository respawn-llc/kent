import type { MutationOptions, QueryClient } from "@tanstack/react-query";
import { z } from "zod";
import { mutationCacheAtom, submitKeyedMutation } from "@/app-facade";

type TaskRequestGroup = "start-move" | "resume" | "interrupt";

const taskIDSchema = z.string().min(1);
const groupKey = (group: TaskRequestGroup) => ["task-request", group] as const;

export function taskRequestKey(group: TaskRequestGroup, taskID: string) {
  return [...groupKey(group), taskID] as const;
}

export function pendingTaskIDs(client: QueryClient, group: TaskRequestGroup) {
  return mutationCacheAtom(client, (cache): ReadonlySet<string> => {
    const ids = new Set<string>();
    for (const mutation of cache.findAll({ mutationKey: groupKey(group), status: "pending" })) {
      ids.add(taskIDSchema.parse(mutation.options.mutationKey?.[2]));
    }
    return ids;
  });
}

export function submitTaskRequest<A>(
  client: QueryClient,
  taskID: string,
  group: TaskRequestGroup,
  options: MutationOptions<A, unknown>,
) {
  return submitKeyedMutation(client, taskRequestKey(group, taskID), options, undefined);
}
