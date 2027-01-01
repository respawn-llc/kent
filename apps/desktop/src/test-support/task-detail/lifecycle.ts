import { create } from "@app/server-api-contract";
import * as read from "@app/server-api-contract/gen/kent/api/workflow_task/read_pb";
import * as lifecycle from "@app/server-api-contract/gen/kent/api/workflow_task/lifecycle_pb";
import { AttentionCurrentNodeSchema } from "@app/server-api-contract/gen/kent/api/workflow_task/attention_pb";
import type { FakeRoute } from "../api";

type TaskFixture = Readonly<{ task: read.TaskDetail }>;
type ActionChanges = Partial<Pick<read.TaskActions, "canStart" | "canInterrupt" | "canResume" | "canDelete">>;

export function pausedTaskFixture(
  base: TaskFixture,
  sessionIDs: readonly (string | null)[],
  agentRole?: string,
): TaskFixture {
  const task = taskActionFixture(base, { canResume: true, canInterrupt: false }, []);
  return {
    task: create(read.TaskDetailSchema, {
      ...task.task,
      status: create(read.TaskStatusSchema, {
        kind: read.TaskStatusKind.INTERRUPTED,
      }),
      currentNodes: sessionIDs.map((sessionID, index) =>
        create(AttentionCurrentNodeSchema, {
          nodeId: `node-${String(index + 1)}`,
          nodeDisplayName: "Review",
          effectiveAssignee: agentRole,
          ...(sessionID === null ? {} : { sessionId: sessionID }),
        }),
      ),
      liveSessions: base.task.liveSessions.filter((session) => sessionIDs.includes(session.sessionId)),
    }),
  };
}

export function taskActionFixture(
  base: TaskFixture,
  actions: ActionChanges,
  liveSessions?: readonly Readonly<{ sessionID: string; sessionName?: string; nodeDisplayName: string }>[],
): TaskFixture {
  return {
    task: create(read.TaskDetailSchema, {
      ...base.task,
      attentionCount: 0,
      actions: create(read.TaskActionsSchema, { ...base.task.actions, ...actions }),
      liveSessions:
        liveSessions === undefined
          ? base.task.liveSessions
          : liveSessions.map((session, index) =>
              create(read.LiveSessionSchema, {
                sessionId: session.sessionID,
                shortId: BigInt(index + 1),
                sessionName: session.sessionName,
                nodeDisplayName: session.nodeDisplayName,
              }),
            ),
    }),
  };
}

export function backlogTaskFixture(base: TaskFixture): TaskFixture {
  const task = taskActionFixture(base, { canStart: true, canInterrupt: false }, []);
  return {
    task: create(read.TaskDetailSchema, {
      ...task.task,
      currentNodes: [],
      status: create(read.TaskStatusSchema, {
        kind: read.TaskStatusKind.BACKLOG,
      }),
    }),
  };
}

export function taskStartApplied(nodeIDs: readonly string[] = ["node-1"]) {
  return create(lifecycle.StartResultSchema, {
    outcome: {
      case: "success",
      value: {
        outcome: { case: "applied", value: { currentNodes: nodeIDs.map((nodeId) => ({ nodeId })) } },
      },
    },
  });
}

export const taskStartFailure = create(lifecycle.StartErrorSchema, {
  code: "internal_failure",
  detail: { case: "internalFailure", value: { cause: "preparation failed" } },
});

export function taskStartCheckoutFailure(branchName: string, diagnostic: string) {
  return create(lifecycle.StartResultSchema, {
    outcome: {
      case: "error",
      value: {
        code: "initial_branch",
        detail: {
          case: "initialBranch",
          value: {
            reason: lifecycle.InitialBranchErrorReason.LOCAL_COLLISION,
            branchName,
            ref: `refs/heads/${branchName}`,
            diagnostic,
          },
        },
      },
    },
  });
}

export function taskStartNeedsDependencies(count: number) {
  return create(lifecycle.StartResultSchema, {
    outcome: {
      case: "success",
      value: {
        outcome: { case: "dependencyConfirmationRequired", value: { unsatisfiedDependencyCount: count } },
      },
    },
  });
}

export function taskStartRoute(
  result: () => lifecycle.StartResult | Promise<lifecycle.StartResult>,
): FakeRoute {
  return { descriptor: lifecycle.TaskLifecycleService.method.start, resultFactory: result };
}

export function taskResumeNeedsTarget() {
  return create(lifecycle.ResumeResultSchema, {
    outcome: {
      case: "success",
      value: {
        outcome: {
          case: "selectionRequired",
          value: { reason: { case: "policyRequiresSelection", value: {} } },
        },
      },
    },
  });
}

export function taskResumeApplied(nodeIDs: readonly string[]) {
  return create(lifecycle.ResumeResultSchema, {
    outcome: {
      case: "success",
      value: {
        outcome: { case: "applied", value: { currentNodes: nodeIDs.map((nodeId) => ({ nodeId })) } },
      },
    },
  });
}

export function taskResumeRoute(
  result: () => lifecycle.ResumeResult | Promise<lifecycle.ResumeResult>,
): FakeRoute {
  return { descriptor: lifecycle.TaskLifecycleService.method.resume, resultFactory: result };
}

export function taskDeleted(branchCleanup?: lifecycle.DeleteSuccess["branchCleanup"]) {
  return create(lifecycle.DeleteResultSchema, { outcome: { case: "success", value: { branchCleanup } } });
}

export function taskAlreadyDeleted(taskID: string) {
  return create(lifecycle.DeleteResultSchema, {
    outcome: {
      case: "error",
      value: {
        code: "task_not_found",
        detail: { case: "taskNotFound", value: { taskId: taskID } },
      },
    },
  });
}

export function taskDeleteRoute(
  result: () => lifecycle.DeleteResult | Promise<lifecycle.DeleteResult> = () => taskDeleted(),
): FakeRoute {
  return { descriptor: lifecycle.TaskLifecycleService.method.delete, resultFactory: result };
}

type DependencyPair = Readonly<{
  blockerTaskID: string;
  blockerShortID: string;
  blockedTaskID: string;
  blockedShortID: string;
}>;

export function taskDependencyAddedRoute(pair: DependencyPair): FakeRoute {
  return {
    descriptor: lifecycle.TaskDependencyService.method.add,
    result: create(lifecycle.DependencyAddResultSchema, {
      outcome: {
        case: "success",
        value: {
          outcome: lifecycle.DependencyMutationOutcome.ADDED,
          blockerTaskId: pair.blockerTaskID,
          blockerShortId: pair.blockerShortID,
          blockedTaskId: pair.blockedTaskID,
          blockedShortId: pair.blockedShortID,
        },
      },
    }),
  };
}

export function taskDependencyRemovedRoute(pair: DependencyPair): FakeRoute {
  return {
    descriptor: lifecycle.TaskDependencyService.method.remove,
    result: create(lifecycle.DependencyRemoveResultSchema, {
      outcome: {
        case: "success",
        value: {
          outcome: lifecycle.DependencyMutationOutcome.REMOVED,
          blockerTaskId: pair.blockerTaskID,
          blockerShortId: pair.blockerShortID,
          blockedTaskId: pair.blockedTaskID,
          blockedShortId: pair.blockedShortID,
        },
      },
    }),
  };
}

export function taskDependencyRemovalFailure(error: Error): FakeRoute {
  return { descriptor: lifecycle.TaskDependencyService.method.remove, error };
}
