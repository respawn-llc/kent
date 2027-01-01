import { describe, expect, it } from "bun:test";
import { create } from "@app/server-api-contract";
import * as lifecycle from "@app/server-api-contract/gen/kent/api/workflow_task/lifecycle_pb";
import { ExecutionTargetMode } from "@app/server-api-contract/gen/kent/api/workflow_definition/workflow_definition_pb";
import {
  ExecutionTargetUnavailableCause,
  LockedExecutionTargetCause,
} from "@app/server-api-contract/gen/kent/api/workflow_task/attention_pb";
import { ApiClient } from "./client";
import { FakeRpcTransport, unexpectedProjectOverflow } from "@/test-support/api";

function moveClient(response: lifecycle.MoveSuccess) {
  return new ApiClient(
    new FakeRpcTransport([
      {
        descriptor: lifecycle.TaskLifecycleService.method.move,
        result: create(lifecycle.MoveResultSchema, { outcome: { case: "success", value: response } }),
      },
    ]),
    unexpectedProjectOverflow,
  );
}

function previewClient(response: lifecycle.MovePreviewSuccess) {
  return new ApiClient(
    new FakeRpcTransport([
      {
        descriptor: lifecycle.TaskLifecycleService.method.previewMove,
        result: create(lifecycle.MovePreviewResultSchema, { outcome: { case: "success", value: response } }),
      },
    ]),
    unexpectedProjectOverflow,
  );
}

describe("task lifecycle client", () => {
  it.each(["The Workflow's Script path is missing.", undefined])(
    "adapts Start internal failures through the regular API error path (cause: %s)",
    async (cause) => {
      const method = lifecycle.TaskLifecycleService.method.start;
      const client = new ApiClient(
        new FakeRpcTransport([
          {
            descriptor: method,
            result: create(lifecycle.StartResultSchema, {
              outcome: {
                case: "error",
                value: {
                  code: "internal_failure",
                  detail: { case: "internalFailure", value: cause === undefined ? {} : { cause } },
                },
              },
            }),
          },
        ]),
        unexpectedProjectOverflow,
      );
      const error = await client
        .startTask({ taskID: "00000000-0000-4000-8000-000000000001" })
        .catch((error: unknown) => error);
      expect(error).toMatchObject({
        code: "internal_failure",
        detail: { kind: "internal", cause: cause ?? null },
        data: { detail: { case: "internalFailure", value: cause === undefined ? {} : { cause } } },
      });
    },
  );

  it("maps successful actions and sends move selections", async () => {
    const transport = new FakeRpcTransport([
      {
        descriptor: lifecycle.TaskLifecycleService.method.start,
        result: create(lifecycle.StartResultSchema, {
          outcome: {
            case: "success",
            value: {
              outcome: {
                case: "applied",
                value: {
                  currentNodes: [{ nodeId: "node-1", sessionId: "11111111-1111-4111-8111-111111111111" }],
                },
              },
            },
          },
        }),
      },
      {
        descriptor: lifecycle.TaskLifecycleService.method.move,
        result: create(lifecycle.MoveResultSchema, {
          outcome: {
            case: "success",
            value: {
              outcome: { case: "applied", value: { currentNodes: [{ nodeId: "node-2" }] } },
            },
          },
        }),
      },
      {
        descriptor: lifecycle.TaskLifecycleService.method.approve,
        result: create(lifecycle.ApproveResultSchema, {
          outcome: {
            case: "success",
            value: {
              outcome: {
                case: "applied",
                value: {
                  taskId: "00000000-0000-4000-8000-000000000001",
                  currentNodes: [{ nodeId: "node-3", transitionBranchKey: "branch-a" }],
                },
              },
            },
          },
        }),
      },
    ]);
    const client = new ApiClient(transport, unexpectedProjectOverflow);
    expect(await client.startTask({ taskID: "00000000-0000-4000-8000-000000000001" })).toMatchObject({
      outcome: "applied",
    });
    await expect(
      client.moveTask({
        taskID: "00000000-0000-4000-8000-000000000001",
        targetNodeID: "node-2",
        branchName: "task-reopened",
      }),
    ).resolves.toMatchObject({
      outcome: "applied",
    });
    await expect(client.approveApproval("11111111-1111-4111-8111-111111111111")).resolves.toMatchObject({
      outcome: "applied",
    });
    expect(transport.descriptorCalls[0]).toMatchObject({
      descriptor: lifecycle.TaskLifecycleService.method.start,
      request: { taskId: "00000000-0000-4000-8000-000000000001" },
      options: { timeoutMs: null },
    });
    expect(transport.descriptorCalls[0]?.request).toEqual(
      create(lifecycle.TaskLifecycleService.method.start.input, {
        taskId: "00000000-0000-4000-8000-000000000001",
        proceedDespiteDependencies: false,
      }),
    );
    expect(transport.descriptorCalls[1]?.request).toMatchObject({
      branchName: "task-reopened",
      targetNodeId: "node-2",
    });
    expect(transport.descriptorCalls[2]).toMatchObject({
      descriptor: lifecycle.TaskLifecycleService.method.approve,
      request: create(lifecycle.ApproveRequestSchema, {
        target: { case: "approvalId", value: "11111111-1111-4111-8111-111111111111" },
      }),
      options: { timeoutMs: null },
    });
  });

  it("maps typed execution-target selection requirements", async () => {
    for (const mode of [
      ExecutionTargetMode.WORKFLOW_EXECUTION_TARGET_MODE_HEAD,
      ExecutionTargetMode.WORKFLOW_EXECUTION_TARGET_MODE_DEFAULT_BRANCH,
    ]) {
      const client = moveClient(
        create(lifecycle.MoveSuccessSchema, {
          outcome: {
            case: "selectionRequired",
            value: {
              reason: {
                case: "configuredTargetUnavailable",
                value: { mode, cause: ExecutionTargetUnavailableCause.GIT_FAILURE },
              },
            },
          },
        }),
      );
      await expect(
        client.moveTask({ taskID: "00000000-0000-4000-8000-000000000001", targetNodeID: "node-2" }),
      ).resolves.toMatchObject({
        selectionRequired: { configuredTarget: { requestedRef: null }, unavailableCause: "git_failure" },
      });
    }
    const original = moveClient(
      create(lifecycle.MoveSuccessSchema, {
        outcome: {
          case: "selectionRequired",
          value: {
            reason: {
              case: "originalTargetUnavailable",
              value: { cause: LockedExecutionTargetCause.MISSING_BRANCH },
            },
          },
        },
      }),
    );
    await expect(
      original.moveTask({ taskID: "00000000-0000-4000-8000-000000000001", targetNodeID: "node-2" }),
    ).resolves.toEqual({
      outcome: "selection_required",
      selectionRequired: { reason: "original_target_unavailable", originalTargetCause: "missing_branch" },
    });
    const confirmation = moveClient(
      create(lifecycle.MoveSuccessSchema, {
        outcome: { case: "dependencyConfirmationRequired", value: { unsatisfiedDependencyCount: 2 } },
      }),
    );
    await expect(
      confirmation.moveTask({ taskID: "00000000-0000-4000-8000-000000000001", targetNodeID: "node-2" }),
    ).resolves.toEqual({
      outcome: "dependency_confirmation_required",
      unsatisfiedDependencyCount: 2,
    });
  });

  it("maps resumed and already-resumed Task outcomes", async () => {
    for (const outcome of ["applied", "noOp"] as const) {
      const transport = new FakeRpcTransport([
        {
          descriptor: lifecycle.TaskLifecycleService.method.resume,
          result: create(lifecycle.ResumeResultSchema, {
            outcome: {
              case: "success",
              value: {
                outcome: {
                  case: outcome,
                  value: {
                    currentNodes: [{ nodeId: "node-1", sessionId: "11111111-1111-4111-8111-111111111111" }],
                  },
                },
              },
            },
          }),
        },
      ]);
      const client = new ApiClient(transport, unexpectedProjectOverflow);
      expect(await client.resumeTask({ taskID: "00000000-0000-4000-8000-000000000001" })).toMatchObject({
        outcome: outcome === "noOp" ? "no_op" : "applied",
      });
      expect(transport.descriptorCalls[0]?.request).toEqual(
        create(lifecycle.TaskLifecycleService.method.resume.input, {
          taskId: "00000000-0000-4000-8000-000000000001",
        }),
      );
      expect(transport.descriptorCalls[0]?.options).toEqual({ timeoutMs: null });
    }
  });

  it("maps Manual Move preview outcomes and same-current no-op", async () => {
    const unchanged = moveClient(
      create(lifecycle.MoveSuccessSchema, {
        outcome: { case: "noOp", value: { currentNodes: [{ nodeId: "node-1" }] } },
      }),
    );
    await expect(
      unchanged.moveTask({ taskID: "00000000-0000-4000-8000-000000000001", targetNodeID: "node-1" }),
    ).resolves.toMatchObject({
      outcome: "no_op",
    });
    const previews = [
      {
        response: create(lifecycle.MovePreviewSuccessSchema, {
          outcome: { case: "noOp", value: { currentNodes: [{ nodeId: "node-1" }] } },
        }),
        expected: { outcome: "no_op" },
      },
      {
        response: create(lifecycle.MovePreviewSuccessSchema, { outcome: { case: "direct", value: {} } }),
        expected: { outcome: "direct" },
      },
      {
        response: create(lifecycle.MovePreviewSuccessSchema, {
          outcome: { case: "blocked", value: { reason: lifecycle.MovePreviewBlocker.LIFECYCLE_CONFLICT } },
        }),
        expected: {
          outcome: "blocked",
          blocked: { reason: lifecycle.MovePreviewBlocker.LIFECYCLE_CONFLICT },
        },
      },
    ] as const;
    for (const { response, expected } of previews) {
      const result = await previewClient(response).previewMoveTask(
        "00000000-0000-4000-8000-000000000001",
        "node-2",
      );
      expect(result).toMatchObject(expected);
    }
  });

  it("preserves whitespace in resolved Manual Move values", async () => {
    const resolvedValue = "  indented code\n ";
    const client = previewClient(
      create(lifecycle.MovePreviewSuccessSchema, {
        outcome: {
          case: "transition",
          value: {
            choices: [
              {
                transitionKey: "next",
                label: "Next",
                sourceNodeDisplayName: "Plan",
                requiredValues: [
                  { nodeKey: "plan", outputName: "summary", description: "Summary", resolvedValue },
                ],
              },
            ],
          },
        },
      }),
    );
    await expect(
      client.previewMoveTask("00000000-0000-4000-8000-000000000001", "node-2"),
    ).resolves.toMatchObject({
      transition: { choices: [{ requiredValues: [{ resolvedValue }] }] },
    });
  });

  it("rejects blank Manual Move descriptions", async () => {
    const client = previewClient(
      create(lifecycle.MovePreviewSuccessSchema, {
        outcome: {
          case: "transition",
          value: {
            choices: [
              {
                transitionKey: "next",
                label: "Next",
                sourceNodeDisplayName: "Plan",
                requiredValues: [{ nodeKey: "plan", outputName: "summary", description: " \t" }],
              },
            ],
          },
        },
      }),
    );
    await expect(client.previewMoveTask("00000000-0000-4000-8000-000000000001", "node-2")).rejects.toThrow();
  });

  it("rejects empty applied Current Nodes", async () => {
    const client = moveClient(
      create(lifecycle.MoveSuccessSchema, { outcome: { case: "applied", value: {} } }),
    );
    await expect(
      client.moveTask({ taskID: "00000000-0000-4000-8000-000000000001", targetNodeID: "node-2" }),
    ).rejects.toThrow();
  });
});
