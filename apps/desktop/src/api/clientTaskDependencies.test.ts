import { describe, expect, it } from "bun:test";
import { create } from "@app/server-api-contract";
import * as read from "@app/server-api-contract/gen/kent/api/workflow_task/read_pb";
import * as lifecycle from "@app/server-api-contract/gen/kent/api/workflow_task/lifecycle_pb";
import { taskDetailResponse } from "@/test-support/task-detail";
import { ApiClient } from "./client";
import { FakeRpcTransport, unexpectedProjectOverflow } from "@/test-support/api";

const item = create(read.DependencyItemSchema, {
  taskId: "00000000-0000-4000-8000-000000000002",
  shortId: "KENT-2",
  title: "Prepare release",
  workflowId: "11111111-1111-4111-8111-111111111111",
  status: { kind: read.TaskStatusKind.BACKLOG },
  satisfaction: read.DependencySatisfaction.UNSATISFIED,
});

function detailClient(dependencies: read.TaskDependencies) {
  return new ApiClient(
    new FakeRpcTransport([
      {
        descriptor: read.TaskReadService.method.get,
        result: create(read.GetResultSchema, {
          outcome: {
            case: "success",
            value: {
              task: create(read.TaskDetailSchema, { ...taskDetailResponse.task, dependencies }),
            },
          },
        }),
      },
    ]),
    unexpectedProjectOverflow,
  );
}

async function expectRejected(promise: Promise<unknown>): Promise<void> {
  return promise.then(
    () => {
      throw new Error("Expected the generated response contract to reject the mutation result.");
    },
    (error: unknown) => {
      expect(error).toBeInstanceOf(Error);
    },
  );
}

describe("task dependency client contract", () => {
  it("rejects mutation outcomes that violate the generated response contract", async () => {
    for (const { add, outcome } of [
      { add: true, outcome: lifecycle.DependencyMutationOutcome.REMOVED },
      { add: false, outcome: lifecycle.DependencyMutationOutcome.ADDED },
      { add: true, outcome: lifecycle.DependencyMutationOutcome.UNSPECIFIED },
      { add: false, outcome: lifecycle.DependencyMutationOutcome.UNSPECIFIED },
    ]) {
      const success = create(lifecycle.DependencyMutationSuccessSchema, {
        outcome,
        blockerTaskId: "00000000-0000-4000-8000-000000000001",
        blockerShortId: "KENT-1",
        blockedTaskId: "00000000-0000-4000-8000-000000000002",
        blockedShortId: "KENT-2",
      });
      const transport = new FakeRpcTransport(
        add
          ? [
              {
                descriptor: lifecycle.TaskDependencyService.method.add,
                result: create(lifecycle.DependencyAddResultSchema, {
                  outcome: { case: "success", value: success },
                }),
              },
            ]
          : [
              {
                descriptor: lifecycle.TaskDependencyService.method.remove,
                result: create(lifecycle.DependencyRemoveResultSchema, {
                  outcome: { case: "success", value: success },
                }),
              },
            ],
      );
      const client = new ApiClient(transport, unexpectedProjectOverflow);
      await expectRejected(
        add
          ? client.addTaskDependency(
              "00000000-0000-4000-8000-000000000001",
              "00000000-0000-4000-8000-000000000002",
            )
          : client.removeTaskDependency(
              "00000000-0000-4000-8000-000000000001",
              "00000000-0000-4000-8000-000000000002",
            ),
      );
    }
  });

  it("projects detail availability and server-owned satisfaction", async () => {
    const client = detailClient(
      create(read.TaskDependenciesSchema, {
        blockerCount: 1,
        unsatisfiedBlockerCount: 1,
        directions: [
          {
            direction: read.DependencyDirection.BLOCKED_BY,
            totalCount: 1,
            unsatisfiedCount: 1,
            items: [item],
            addAvailability: { availability: { case: "available", value: { remainingCapacity: 49 } } },
          },
          {
            direction: read.DependencyDirection.BLOCKS,
            addAvailability: { availability: { case: "limitReached", value: {} } },
          },
        ],
      }),
    );
    await expect(client.getTask("00000000-0000-4000-8000-000000000001")).resolves.toMatchObject({
      dependencies: {
        blockerCount: 1,
        unsatisfiedBlockerCount: 1,
        directlyBlockedTaskCount: 0,
        directions: [
          {
            direction: "blocked-by",
            items: [{ satisfaction: "unsatisfied" }],
            addAvailability: { kind: "available", remainingCapacity: 49 },
          },
          { direction: "blocks", addAvailability: { kind: "limit_reached" } },
        ],
      },
    });
  });

  it("rejects inconsistent counts and missing availability", async () => {
    for (const directions of [
      [
        create(read.DependencyDirectionProjectionSchema, {
          direction: read.DependencyDirection.BLOCKED_BY,
          unsatisfiedCount: 1,
          addAvailability: { availability: { case: "available", value: { remainingCapacity: 1 } } },
        }),
        create(read.DependencyDirectionProjectionSchema, {
          direction: read.DependencyDirection.BLOCKS,
          addAvailability: { availability: { case: "available", value: { remainingCapacity: 1 } } },
        }),
      ],
      [
        create(read.DependencyDirectionProjectionSchema, {
          direction: read.DependencyDirection.BLOCKED_BY,
          unsatisfiedCount: 0,
        }),
        create(read.DependencyDirectionProjectionSchema, { direction: read.DependencyDirection.BLOCKS }),
      ],
    ]) {
      await expect(
        detailClient(create(read.TaskDependenciesSchema, { directions })).getTask(
          "00000000-0000-4000-8000-000000000001",
        ),
      ).rejects.toThrow();
    }
  });

  it("sends relationship identities and keeps list output free of mutation availability", async () => {
    const mutation = create(lifecycle.DependencyMutationSuccessSchema, {
      outcome: lifecycle.DependencyMutationOutcome.ADDED,
      blockerTaskId: "00000000-0000-4000-8000-000000000001",
      blockerShortId: "KENT-1",
      blockedTaskId: "00000000-0000-4000-8000-000000000002",
      blockedShortId: "KENT-2",
    });
    const transport = new FakeRpcTransport([
      {
        descriptor: lifecycle.TaskDependencyService.method.add,
        result: create(lifecycle.DependencyAddResultSchema, {
          outcome: { case: "success", value: mutation },
        }),
      },
      {
        descriptor: lifecycle.TaskDependencyService.method.remove,
        result: create(lifecycle.DependencyRemoveResultSchema, {
          outcome: {
            case: "success",
            value: {
              ...mutation,
              outcome: lifecycle.DependencyMutationOutcome.REMOVED,
            },
          },
        }),
      },
      {
        descriptor: lifecycle.TaskDependencyService.method.list,
        result: create(lifecycle.DependencyListResultSchema, {
          outcome: {
            case: "success",
            value: {
              taskId: "00000000-0000-4000-8000-000000000002",
              shortId: "KENT-2",
              directions: [
                {
                  direction: read.DependencyDirection.BLOCKED_BY,
                  totalCount: 1,
                  unsatisfiedCount: 1,
                  items: [item],
                },
              ],
            },
          },
        }),
      },
    ]);
    const client = new ApiClient(transport, unexpectedProjectOverflow);
    const [added, removed, dependencies] = await Promise.all([
      client.addTaskDependency(
        "00000000-0000-4000-8000-000000000001",
        "00000000-0000-4000-8000-000000000002",
      ),
      client.removeTaskDependency(
        "00000000-0000-4000-8000-000000000001",
        "00000000-0000-4000-8000-000000000002",
      ),
      client.listTaskDependencies("00000000-0000-4000-8000-000000000002", "blocked-by"),
    ]);
    expect(added).toBeUndefined();
    expect(removed).toBeUndefined();
    expect(dependencies).toMatchObject({
      taskID: "00000000-0000-4000-8000-000000000002",
      shortID: "KENT-2",
      directions: [
        {
          direction: "blocked-by",
          totalCount: 1,
          unsatisfiedCount: 1,
          items: [{ satisfaction: "unsatisfied" }],
        },
      ],
    });
    expect(transport.descriptorCalls.map(({ request }) => request)).toEqual([
      create(lifecycle.DependencyAddRequestSchema, {
        blockerTaskId: "00000000-0000-4000-8000-000000000001",
        blockedTaskId: "00000000-0000-4000-8000-000000000002",
      }),
      create(lifecycle.DependencyRemoveRequestSchema, {
        blockerTaskId: "00000000-0000-4000-8000-000000000001",
        blockedTaskId: "00000000-0000-4000-8000-000000000002",
      }),
      create(lifecycle.DependencyListRequestSchema, {
        taskId: "00000000-0000-4000-8000-000000000002",
        direction: read.DependencyDirection.BLOCKED_BY,
      }),
    ]);
  });
});
