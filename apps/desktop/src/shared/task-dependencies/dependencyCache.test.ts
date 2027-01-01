import { describe, expect, it } from "bun:test";

import type { TaskDependencyDirectionProjection, WorkflowProjectEvent } from "@/api";
import {
  requiredTaskDependencyDirection,
  workflowProjectEventAffectsDependencyDetail,
  workflowProjectEventAffectsDependencyBoard,
} from "./index";

function taskEvent(
  action: WorkflowProjectEvent["action"],
  workflowID: string,
  primaryEntityID: string,
  relatedIDs: readonly string[] = [],
): WorkflowProjectEvent {
  return {
    action,
    occurredAtUnixMs: 1,
    primaryEntityID,
    projectID: "project-1",
    relatedIDs,
    resource: "task",
    workflowID,
  };
}

describe("task dependency presentation authority", () => {
  it("provides the canonical required direction projection", () => {
    const blockedBy: TaskDependencyDirectionProjection = {
      direction: "blocked-by",
      totalCount: 0,
      unsatisfiedCount: 0,
      addAvailability: { kind: "available", remainingCapacity: 50 },
      items: [],
    };
    const dependencies = {
      blockerCount: 0,
      unsatisfiedBlockerCount: 0,
      directlyBlockedTaskCount: 0,
      directions: [blockedBy],
    };

    expect(requiredTaskDependencyDirection(dependencies, "blocked-by")).toBe(blockedBy);
    expect(() => requiredTaskDependencyDirection(dependencies, "blocks")).toThrow();
  });

  it.each(["dependencies_changed", "deleted", "moved", "approved", "completed"] as const)(
    "refreshes a board for foreign workflow dependency-impact action %s",
    (action) => {
      expect(
        workflowProjectEventAffectsDependencyBoard(
          taskEvent(action, "workflow-foreign", "blocker-1"),
          "workflow-board",
        ),
      ).toBe(true);
    },
  );

  it.each([
    "comment_added",
    "labels_changed",
    "question_waiting",
    "interrupted",
    "resumed",
    "updated",
  ] as const)("does not refresh a board for unrelated foreign action %s", (action) => {
    expect(
      workflowProjectEventAffectsDependencyBoard(
        taskEvent(action, "workflow-foreign", "blocker-1"),
        "workflow-board",
      ),
    ).toBe(false);
  });

  it("refreshes related-row detail actions without broad dependency invalidation", () => {
    const relatedIDs = new Set(["blocker-1"]);
    expect(
      workflowProjectEventAffectsDependencyDetail(
        taskEvent("updated", "workflow-foreign", "blocker-1"),
        "00000000-0000-4000-8000-000000000001",
        relatedIDs,
      ),
    ).toBe(true);
    expect(
      workflowProjectEventAffectsDependencyDetail(
        taskEvent("comment_added", "workflow-foreign", "blocker-1"),
        "00000000-0000-4000-8000-000000000001",
        relatedIDs,
      ),
    ).toBe(false);
    expect(
      workflowProjectEventAffectsDependencyDetail(
        taskEvent("dependencies_changed", "workflow-foreign", "blocker-1", ["third-task"]),
        "00000000-0000-4000-8000-000000000001",
        relatedIDs,
      ),
    ).toBe(false);
    expect(
      workflowProjectEventAffectsDependencyDetail(
        taskEvent("dependencies_changed", "workflow-foreign", "blocker-1", [
          "00000000-0000-4000-8000-000000000001",
        ]),
        "00000000-0000-4000-8000-000000000001",
        relatedIDs,
      ),
    ).toBe(true);
  });
});
