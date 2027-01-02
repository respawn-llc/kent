import type { TaskDependencies, TaskDependencyDirectionProjection, TaskDependencyItem } from "@/api";

export type TaskDependencyPair = Readonly<{
  blockerTaskID: string;
  blockedTaskID: string;
}>;

export function taskDependencyPairForDirection(
  taskID: string,
  direction: TaskDependencyDirectionProjection["direction"],
  relatedTaskID: string,
): TaskDependencyPair {
  return direction === "blocked-by"
    ? { blockerTaskID: relatedTaskID, blockedTaskID: taskID }
    : { blockerTaskID: taskID, blockedTaskID: relatedTaskID };
}

export function requiredTaskDependencyDirection(
  dependencies: TaskDependencies,
  direction: TaskDependencyDirectionProjection["direction"],
): TaskDependencyDirectionProjection {
  const projection = dependencies.directions.find((candidate) => candidate.direction === direction);
  if (projection === undefined) {
    throw new Error(`Task Dependencies projection is missing ${direction}.`);
  }
  return projection;
}

export function dependencyRelatedTaskIDs(dependencies: TaskDependencies): ReadonlySet<string> {
  return new Set(
    dependencies.directions.flatMap((direction) =>
      direction.items.map((item: TaskDependencyItem) => item.taskID),
    ),
  );
}
