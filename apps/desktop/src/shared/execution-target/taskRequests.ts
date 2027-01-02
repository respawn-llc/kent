import { useQueryClient, type MutationOptions, type QueryClient } from "@tanstack/react-query";
import { useAtomValue } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import { useMemo } from "react";
import { z } from "zod";
import { mutationCacheAtom, submitKeyedMutation } from "@/app-facade";

type TaskRequestGroup = "start-move" | "resume" | "interrupt";

const taskIDSchema = z.string().min(1);
const groupKey = (group: TaskRequestGroup) => ["task-request", group] as const;

export function taskRequestKey(group: TaskRequestGroup, taskID: string) {
  return [...groupKey(group), taskID] as const;
}

export function usePendingTaskIDs(group: TaskRequestGroup): ReadonlySet<string> {
  const client = useQueryClient();
  const pending = useMemo(() => {
    const ids = mutationCacheAtom(client, (cache) => {
      const requests = cache.findAll({ mutationKey: groupKey(group), status: "pending" });
      return new Set(requests.map((request) => taskIDSchema.parse(request.options.mutationKey?.[2])));
    });
    return Atom.withEquality(ids, (a, b) => a.size === b.size && a.isSubsetOf(b));
  }, [client, group]);
  return useAtomValue(pending);
}

export function submitTaskRequest<A>(
  client: QueryClient,
  taskID: string,
  group: TaskRequestGroup,
  options: MutationOptions<A, unknown>,
) {
  return submitKeyedMutation(client, taskRequestKey(group, taskID), options, undefined);
}
