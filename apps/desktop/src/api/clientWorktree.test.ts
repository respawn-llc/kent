import { unexpectedProjectOverflow } from "@/test-support/api";
import { FakeRpcTransport } from "@/test-support/api";
import { afterEach, describe, expect, it, vi } from "bun:test";
import { create, operationName, validate } from "@app/server-api-contract";
import { ProjectAvailability } from "@app/server-api-contract/gen/kent/api/project/project_pb";
import {
  BranchCleanupMode,
  BranchCleanupOutcomeKind,
  CreateResultSchema,
  CreateService,
  CreateTargetResolutionKind,
  CreateTargetResolveResultSchema,
  CreateTargetService,
  DeletePreviewResultSchema,
  DeletePreviewService,
  DeleteResultSchema,
  DirtyStateKind,
  EnterResultSchema,
  LeaveResultSchema,
  ListEntrySchema,
  ListResultSchema,
  ListService,
  WorkspaceListResultSchema,
  SelectorResolveResultSchema,
  SelectorService,
  StatusProblemKind,
  StatusResultSchema,
  StatusService,
  SwitchOperationKind,
  TopologyEntrySchema,
  TransitionService,
  type ListEntry,
  type TopologyEntry,
} from "@app/server-api-contract/gen/kent/api/worktree/worktree_pb";

import { ApiClient } from "./client";
import { ContractError } from "./errors";
import { requireWorktreeSuccess, WorktreeError } from "./clientWorktree";
import { newSetupOperationID } from "./index";
import { RpcError } from "./errors";

const ids = ["123e4567-e89b-42d3-a456-426614174000", "223e4567-e89b-42d3-a456-426614174000"] as const;

const target = {
  workspaceId: "workspace-1",
  workspaceName: "Workspace",
  workspaceRoot: "/repo",
  workspaceAvailability: ProjectAvailability.AVAILABLE,
  cwdRelpath: ".",
  effectiveWorkdir: "/repo",
} as const;
const git = {
  canonicalRoot: "/repo/feature",
  headObject: "abc123",
  branchRef: "refs/heads/feature",
  branchName: "feature",
  detached: false,
  bare: false,
  isMainWorktree: false,
  pathAvailable: true,
} as const;
const detachedGit = {
  ...git,
  branchRef: undefined,
  branchName: undefined,
  detached: true,
} as const;
const kent = {
  worktreeId: "worktree-1",
  canonicalRoot: "/repo/feature",
  displayName: "feature",
  managed: true,
  createdBranch: true,
} as const;
const topology = create(TopologyEntrySchema, {
  topology: { case: "registered", value: { git, kent } },
});
const mainWorkspaceTopology = create(TopologyEntrySchema, {
  topology: {
    case: "mainWorkspace",
    value: {
      git: {
        ...git,
        canonicalRoot: "/repo",
        branchRef: "refs/heads/main",
        branchName: "main",
        isMainWorktree: false,
      },
    },
  },
});
const detachedTopology = create(TopologyEntrySchema, {
  topology: { case: "registered", value: { git: detachedGit, kent } },
});
const unavailableTopology = create(TopologyEntrySchema, {
  topology: {
    case: "external",
    value: { git: { ...detachedGit, pathAvailable: false } },
  },
});
const entry = create(ListEntrySchema, {
  topology,
  projection: {
    selector: "feature",
    isCurrent: false,
    switch: {
      kind: SwitchOperationKind.WORKTREE_SWITCH_OPERATION_ENTER,
      selector: "feature",
    },
    deletePreview: { selector: "worktree-1" },
  },
});

afterEach(() => {
  vi.restoreAllMocks();
});

describe("Desktop Worktree client", () => {
  it("lists an exact Workspace without attaching a Session", async () => {
    const workspaceEntry = create(ListEntrySchema, { topology, projection: { selector: "feature" } });
    const transport = new FakeRpcTransport([
      {
        descriptor: ListService.method.listWorkspace,
        result: create(WorkspaceListResultSchema, {
          outcome: {
            case: "success",
            value: {
              workspaceId: "workspace-1",
              worktrees: [workspaceEntry],
            },
          },
        }),
      },
    ]);
    const client = new ApiClient(transport, unexpectedProjectOverflow);
    const result = await client.listWorktrees({
      kind: "workspace",
      projectID: "project-1",
      workspaceID: "workspace-1",
    });
    expect(result.worktrees[0]?.projection.switch).toBeUndefined();
    expect(transport.attachedSessionCalls).toHaveLength(0);
    expect(transport.descriptorCalls[0]?.request).toMatchObject({
      projectId: "project-1",
      workspaceId: "workspace-1",
    });
  });
  it("previews Workspace deletion without Session selector resolution", async () => {
    const preview = await resolvePreview(DirtyStateKind.DIRTY_STATE_CLEAN, topology);
    const transport = new FakeRpcTransport([
      {
        descriptor: DeletePreviewService.method.get,
        result: create(DeletePreviewResultSchema, {
          outcome: {
            case: "success",
            value: {
              deletionSelector: preview.deletionSelector,
              worktree: topology,
              cleanliness: { kind: DirtyStateKind.DIRTY_STATE_CLEAN },
            },
          },
        }),
      },
    ]);
    const client = new ApiClient(transport, unexpectedProjectOverflow);
    const scope = { kind: "workspace", projectID: "project-1", workspaceID: "workspace-1" } as const;
    expect(await client.previewWorktreeDelete(scope, "feature")).toEqual(preview);
    expect(transport.attachedSessionCalls).toHaveLength(0);
    expect(transport.descriptorCalls[0]?.request).toMatchObject({
      scope: {
        scope: {
          case: "workspace",
          value: { target: { projectId: "project-1", workspaceId: "workspace-1" } },
        },
      },
      selector: "feature",
    });
  });
  it("resolves a Create target in its exact Workspace without Session selector resolution", async () => {
    const transport = new FakeRpcTransport([
      {
        descriptor: CreateTargetService.method.resolve,
        result: create(CreateTargetResolveResultSchema, {
          outcome: {
            case: "success",
            value: {
              resolution: {
                input: "topic",
                kind: CreateTargetResolutionKind.WORKTREE_CREATE_TARGET_RESOLUTION_KIND_NEW_BRANCH,
              },
            },
          },
        }),
      },
    ]);
    const client = new ApiClient(transport, unexpectedProjectOverflow);
    const scope = { kind: "workspace", projectID: "project-1", workspaceID: "workspace-1" } as const;
    const result = await client.resolveWorktreeCreateTarget(scope, "topic");
    expect(result.resolution.input).toBe("topic");
    expect(transport.attachedSessionCalls).toHaveLength(0);
    expect(transport.attachedProjectDescriptorCalls[0]?.selector).toEqual({ workspaceID: "workspace-1" });
    expect(transport.descriptorCalls[0]?.request).toMatchObject({
      scope: {
        scope: {
          case: "workspace",
          value: { target: { projectId: "project-1", workspaceId: "workspace-1" } },
        },
      },
      target: "topic",
    });
  });
  it("preserves completed moves and blocking Sessions when deletion stops", async () => {
    const clean = await resolvePreview(DirtyStateKind.DIRTY_STATE_CLEAN, topology);
    const result = create(DeleteResultSchema, {
      outcome: {
        case: "error",
        value: {
          code: "delete_partial",
          detail: {
            case: "deletePartial",
            value: {
              retargetedSessions: 50n,
              diagnostic: "deletion blocked",
              blocked: {
                activeSessions: { sessions: [{ sessionId: "11111111-1111-4111-8111-111111111111" }] },
              },
            },
          },
        },
      },
    });
    const client = new ApiClient(
      new FakeRpcTransport([{ descriptor: TransitionService.method.delete, result }]),
      unexpectedProjectOverflow,
    );
    const failure = await client
      .deleteWorktree(
        { kind: "session", sessionID: "33333333-3333-4333-8333-333333333333" },
        clean,
        "confirm",
      )
      .catch((error: unknown) => error);
    expect(failure).toBeInstanceOf(WorktreeError);
    if (!(failure instanceof WorktreeError)) throw new Error("Expected a partial-deletion Worktree error.");
    expect(failure.detail).toMatchObject({
      kind: "delete_partial",
      details: {
        retargetedSessions: 50n,
        blocked: { activeSessions: { sessions: [{ sessionId: "11111111-1111-4111-8111-111111111111" }] } },
      },
    });
  });

  it("preserves the typed missing Workspace failure for a retained Session", async () => {
    const result = create(ListResultSchema, {
      outcome: {
        case: "error",
        value: {
          code: "workspace_not_registered",
          detail: { case: "workspaceNotRegistered", value: { projectId: "project-1" } },
        },
      },
    });
    expect(() => {
      validate(ListResultSchema, result);
    }).not.toThrow();
    const client = new ApiClient(
      new FakeRpcTransport([{ descriptor: ListService.method.list, result }]),
      unexpectedProjectOverflow,
    );
    const failure = await client
      .listWorktrees({ kind: "session", sessionID: "55555555-5555-4555-8555-555555555555" })
      .catch((error: unknown) => error);
    expect(failure).toBeInstanceOf(RpcError);
    if (!(failure instanceof RpcError)) throw new Error("Expected a typed missing-Workspace RPC error.");
    expect(failure.code).toBe("workspace_not_registered");
  });

  it("decodes exact Session reads and every topology/status fact", async () => {
    const topologies = [
      mainWorkspaceTopology,
      topology,
      detachedTopology,
      create(TopologyEntrySchema, { topology: { case: "external", value: { git } } }),
      unavailableTopology,
      create(TopologyEntrySchema, { topology: { case: "missing", value: { kent } } }),
    ] as const;
    const problems = [
      { kind: StatusProblemKind.WORKTREE_STATUS_PROBLEM_ROOT_MISSING, root: "/repo" },
      { kind: StatusProblemKind.WORKTREE_STATUS_PROBLEM_ROOT_INACCESSIBLE, root: "/repo" },
      { kind: StatusProblemKind.WORKTREE_STATUS_PROBLEM_GIT_BINDING_MISSING, root: "/repo" },
      { kind: StatusProblemKind.WORKTREE_STATUS_PROBLEM_GIT_BINDING_MISMATCHED, root: "/repo" },
      {
        kind: StatusProblemKind.WORKTREE_STATUS_PROBLEM_RECORDED_REF_MISSING,
        ref: "refs/heads/feature",
      },
    ] as const;
    const transport = new FakeRpcTransport([
      {
        descriptor: StatusService.method.get,
        result: create(StatusResultSchema, {
          outcome: {
            case: "success",
            value: {
              target,
              worktree: { recordedRoot: "/repo" },
              problems: [...problems],
            },
          },
        }),
      },
      {
        descriptor: ListService.method.list,
        result: create(ListResultSchema, {
          outcome: { case: "success", value: { target, worktrees: [entry] } },
        }),
      },
    ]);
    const client = new ApiClient(transport, unexpectedProjectOverflow);

    expect(topologies.every(isValidTopology)).toBe(true);
    const detached = topologies[2];
    if (detached.topology.case !== "registered") throw new Error("fixture was not registered");
    expect(detached.topology.value.git).not.toHaveProperty("branchName");
    expect(topologies[4]).toMatchObject({
      topology: { value: { git: { pathAvailable: false } } },
    });
    await expect(client.getWorktreeStatus("33333333-3333-4333-8333-333333333333")).resolves.toMatchObject({
      worktree: { recordedRoot: "/repo" },
      problems,
    });
    await expect(
      client.listWorktrees({ kind: "session", sessionID: "33333333-3333-4333-8333-333333333333" }),
    ).resolves.toMatchObject({
      worktrees: [
        {
          projection: {
            selector: "feature",
            switch: { kind: SwitchOperationKind.WORKTREE_SWITCH_OPERATION_ENTER },
          },
        },
      ],
    });
    for (const method of [StatusService.method.get, ListService.method.list]) {
      expect(transport.attachedSessionCalls).toContainEqual({
        sessionID: "33333333-3333-4333-8333-333333333333",
        method: operationName(method),
      });
    }
    expect(transport.descriptorCalls.map(({ request }) => request)).toEqual([
      create(StatusService.method.get.input, {
        sessionId: { value: { case: "sessionId", value: "33333333-3333-4333-8333-333333333333" } },
      }),
      create(ListService.method.list.input, {
        sessionId: { value: { case: "sessionId", value: "33333333-3333-4333-8333-333333333333" } },
      }),
    ]);
  });

  it("maps every semantic mutation and rejects invalid authorities", async () => {
    const setupIDs = [newSetupOperationID(), newSetupOperationID(), newSetupOperationID()];
    const existing = await resolveTarget(
      CreateTargetResolutionKind.WORKTREE_CREATE_TARGET_RESOLUTION_KIND_EXISTING_BRANCH,
      "existing",
      "refs/heads/existing",
    );
    const newBranch = await resolveTarget(
      CreateTargetResolutionKind.WORKTREE_CREATE_TARGET_RESOLUTION_KIND_NEW_BRANCH,
      "new",
    );
    const detached = await resolveTarget(
      CreateTargetResolutionKind.WORKTREE_CREATE_TARGET_RESOLUTION_KIND_DETACHED_REF,
      "abc123",
      "abc123",
    );
    const enter = await resolveSwitch(entry);
    const leave = await resolveSwitch(
      create(ListEntrySchema, {
        topology: {
          topology: {
            case: "mainWorkspace",
            value: {
              git: {
                ...git,
                canonicalRoot: "/repo",
                branchRef: "refs/heads/main",
                branchName: "main",
                isMainWorktree: false,
              },
            },
          },
        },
        projection: {
          selector: "main",
          isCurrent: false,
          switch: { kind: SwitchOperationKind.WORKTREE_SWITCH_OPERATION_LEAVE_MAIN },
        },
      }),
    );
    const clean = await resolvePreview(DirtyStateKind.DIRTY_STATE_CLEAN, topology);
    const dirty = await resolvePreview(DirtyStateKind.DIRTY_STATE_DIRTY, topology, {
      dirtyFileCount: 2,
    });
    const unknown = await resolvePreview(DirtyStateKind.DIRTY_STATE_UNKNOWN, topology, {
      unknownCause: "inspection failed",
    });
    const branchless = await resolvePreview(DirtyStateKind.DIRTY_STATE_CLEAN, detachedTopology);
    const transport = new FakeRpcTransport([
      {
        descriptor: StatusService.method.get,
        result: create(StatusResultSchema, {
          outcome: { case: "success", value: { target, worktree: { recordedRoot: "/repo" } } },
        }),
      },
      {
        descriptor: CreateService.method.create,
        result: create(CreateResultSchema, {
          outcome: { case: "success", value: { target, worktree: entry } },
        }),
      },
      {
        descriptor: TransitionService.method.enter,
        result: create(EnterResultSchema, {
          outcome: { case: "success", value: { operationId: ids[0] } },
        }),
      },
      {
        descriptor: TransitionService.method.leave,
        result: create(LeaveResultSchema, {
          outcome: { case: "success", value: { operationId: ids[1] } },
        }),
      },
      {
        descriptor: TransitionService.method.delete,
        result: create(DeleteResultSchema, {
          outcome: {
            case: "success",
            value: {
              cleanup: {
                kind: BranchCleanupOutcomeKind.WORKTREE_BRANCH_CLEANUP_OUTCOME_NOT_REQUESTED,
              },
            },
          },
        }),
      },
    ]);
    const client = new ApiClient(transport, unexpectedProjectOverflow);
    vi.spyOn(crypto, "randomUUID").mockReturnValueOnce(ids[0]).mockReturnValueOnce(ids[1]);
    const invokeCreate = async (
      resolution: typeof existing,
      baseRef: string | null,
      setupOperationID = newSetupOperationID(),
    ) =>
      client.createWorktree({
        sessionID: "33333333-3333-4333-8333-333333333333",
        setupOperationID,
        resolution,
        baseRef,
      });

    await invokeCreate(existing, null, setupIDs[0]);
    await invokeCreate(newBranch, "HEAD", setupIDs[1]);
    await invokeCreate(detached, null, setupIDs[2]);
    await client.switchWorktree("33333333-3333-4333-8333-333333333333", enter);
    await client.switchWorktree("33333333-3333-4333-8333-333333333333", leave);
    const scope = { kind: "session", sessionID: "33333333-3333-4333-8333-333333333333" } as const;
    await client.deleteWorktree(scope, dirty, "confirm_and_branch");
    await client.deleteWorktree(scope, clean, "confirm");
    await client.deleteWorktree(scope, unknown, "confirm");
    await client.deleteWorktree(scope, clean, "confirm_without_branch");

    for (const method of [
      CreateService.method.create,
      TransitionService.method.enter,
      TransitionService.method.leave,
      TransitionService.method.delete,
    ]) {
      expect(transport.attachedSessionCalls).toContainEqual({
        sessionID: "33333333-3333-4333-8333-333333333333",
        method: operationName(method),
      });
    }
    const mutations = transport.descriptorCalls.filter(
      ({ descriptor }) => descriptor !== StatusService.method.get,
    );
    expect(mutations.slice(0, 3).map(({ request }) => request)).toMatchObject([
      { spec: { baseRef: "refs/heads/existing", createBranch: false } },
      { spec: { baseRef: "HEAD", createBranch: true, branchName: "new" } },
      { spec: { baseRef: "abc123", createBranch: false } },
    ]);
    expect(mutations.slice(0, 3).map(({ request }) => request)).toMatchObject(
      setupIDs.map((setupOperationID) => ({
        setupOperationId: setupOperationID.toJSONValue(),
        scope: {
          scope: {
            case: "sessionId",
            value: { value: { case: "sessionId", value: "33333333-3333-4333-8333-333333333333" } },
          },
        },
      })),
    );
    for (const { request } of mutations.slice(0, 3)) {
      expect(request).not.toHaveProperty("clientRequestId");
    }
    expect(mutations.slice(0, 3).map(({ options }) => options)).toEqual([
      { timeoutMs: null },
      { timeoutMs: null },
      { timeoutMs: null },
    ]);
    expect(mutations[3]).toMatchObject({
      descriptor: TransitionService.method.enter,
      request: {
        selector: "feature",
        targetWorkspace: { workspaceId: target.workspaceId, workspaceRoot: target.workspaceRoot },
      },
    });
    expect(mutations[4]?.descriptor).toBe(TransitionService.method.leave);
    for (const { request } of mutations.slice(5)) {
      expect(request).toMatchObject({
        scope: {
          scope: {
            case: "sessionId",
            value: { value: { case: "sessionId", value: "33333333-3333-4333-8333-333333333333" } },
          },
        },
      });
    }
    expect(mutations.slice(5).map(({ request }) => request)).toMatchObject([
      {
        forceFolderRemoval: true,
        branchCleanupPolicy: BranchCleanupMode.WORKTREE_BRANCH_CLEANUP_MODE_DELETE_SAFE,
      },
      {
        forceFolderRemoval: false,
        branchCleanupPolicy: BranchCleanupMode.WORKTREE_BRANCH_CLEANUP_MODE_AUTO_IF_KENT_CREATED,
      },
      {
        forceFolderRemoval: true,
        branchCleanupPolicy: BranchCleanupMode.WORKTREE_BRANCH_CLEANUP_MODE_AUTO_IF_KENT_CREATED,
      },
      {
        forceFolderRemoval: false,
        branchCleanupPolicy: BranchCleanupMode.WORKTREE_BRANCH_CLEANUP_MODE_RETAIN,
      },
    ]);
    for (const { request } of mutations.slice(5)) {
      expect(request).not.toHaveProperty("operationId");
    }
    if (branchless.worktree.topology.case !== "registered") {
      throw new Error("fixture was not registered");
    }
    expect(Object.isFrozen(branchless.worktree.topology.value.git)).toBe(true);
    for (const [authority, baseRef] of [
      [newBranch, null],
      [existing, "HEAD"],
    ] as const) {
      await expect(invokeCreate(authority, baseRef)).rejects.toThrow(TypeError);
    }
    const callsBeforeForgery = transport.descriptorCalls.length;
    await expect(
      Reflect.apply(client.createWorktree, client, [
        {
          sessionID: "66666666-6666-4666-8666-666666666666",
          setupOperationID: newSetupOperationID(),
          resolution: { ...newBranch },
          baseRef: "HEAD",
        },
      ]),
    ).rejects.toThrow("decoded authority");
    await expect(
      client.deleteWorktree(
        { kind: "session", sessionID: "66666666-6666-4666-8666-666666666666" },
        branchless,
        "confirm_and_branch",
      ),
    ).rejects.toThrow(TypeError);
    expect(transport.descriptorCalls).toHaveLength(callsBeforeForgery);
  });

  it("requires caller location for Session creation", async () => {
    const resolution = await resolveTarget(
      CreateTargetResolutionKind.WORKTREE_CREATE_TARGET_RESOLUTION_KIND_EXISTING_BRANCH,
      "feature",
      "refs/heads/feature",
    );
    const transport = new FakeRpcTransport([
      {
        descriptor: CreateService.method.create,
        result: create(CreateResultSchema, {
          outcome: {
            case: "success",
            value: { worktree: { topology, projection: { selector: "feature" } } },
          },
        }),
      },
    ]);
    await expect(
      new ApiClient(transport, unexpectedProjectOverflow).createWorktree({
        sessionID: "77777777-7777-4777-8777-777777777777",
        setupOperationID: newSetupOperationID(),
        resolution,
        baseRef: null,
      }),
    ).rejects.toThrow(ContractError);
  });

  it("never submits creation for a decoded invalid target", async () => {
    const resolution = await resolveTarget(
      CreateTargetResolutionKind.WORKTREE_CREATE_TARGET_RESOLUTION_KIND_INVALID,
      "Test WT",
    );
    const transport = new FakeRpcTransport([]);
    await expect(
      new ApiClient(transport, unexpectedProjectOverflow).createWorktree({
        sessionID: "s",
        setupOperationID: newSetupOperationID(),
        resolution,
        baseRef: null,
      }),
    ).rejects.toThrow(TypeError);
    expect(transport.descriptorCalls).toHaveLength(0);
  });

  it("rejects acknowledgement mismatches and maps every typed error family", async () => {
    const operation = await resolveSwitch(entry);
    vi.spyOn(crypto, "randomUUID").mockReturnValue(ids[0]);

    await expect(
      new ApiClient(
        new FakeRpcTransport([
          {
            descriptor: StatusService.method.get,
            result: create(StatusResultSchema, {
              outcome: { case: "success", value: { target, worktree: { recordedRoot: "/repo" } } },
            }),
          },
          {
            descriptor: TransitionService.method.enter,
            result: create(EnterResultSchema, {
              outcome: { case: "success", value: { operationId: ids[1] } },
            }),
          },
        ]),
        unexpectedProjectOverflow,
      ).switchWorktree("33333333-3333-4333-8333-333333333333", operation),
    ).rejects.toThrow("different Worktree operation identity");

    for (const [method, result] of [
      [
        TransitionService.method.enter,
        create(EnterResultSchema, {
          outcome: {
            case: "error",
            value: {
              code: "pending_work_capacity",
              detail: { case: "pendingWorkCapacity", value: {} },
            },
          },
        }),
      ],
      [
        TransitionService.method.leave,
        create(LeaveResultSchema, {
          outcome: {
            case: "error",
            value: {
              code: "pending_work_capacity",
              detail: { case: "pendingWorkCapacity", value: {} },
            },
          },
        }),
      ],
    ] as const) {
      try {
        requireWorktreeSuccess(method, result);
        throw new Error("expected Pending Work capacity rejection");
      } catch (error) {
        expect(error).toBeInstanceOf(WorktreeError);
        if (!(error instanceof WorktreeError)) throw error;
        expect(error.detail).toEqual({ kind: "capacity" });
      }
    }
  });
});

function isValidTopology(value: TopologyEntry) {
  try {
    validate(TopologyEntrySchema, value);
    return true;
  } catch {
    return false;
  }
}

async function resolveTarget(kind: CreateTargetResolutionKind, input: string, resolvedRef?: string) {
  const transport = new FakeRpcTransport([
    {
      descriptor: CreateTargetService.method.resolve,
      result: create(CreateTargetResolveResultSchema, {
        outcome: {
          case: "success",
          value: {
            resolution: {
              kind,
              input,
              ...(resolvedRef === undefined ? {} : { resolvedRef }),
            },
          },
        },
      }),
    },
  ]);
  const client = new ApiClient(transport, unexpectedProjectOverflow);
  const resolution = (
    await client.resolveWorktreeCreateTarget(
      { kind: "session", sessionID: "33333333-3333-4333-8333-333333333333" },
      input,
    )
  ).resolution;
  expect(transport.attachedSessionCalls).toContainEqual({
    sessionID: "33333333-3333-4333-8333-333333333333",
    method: operationName(CreateTargetService.method.resolve),
  });
  return resolution;
}

async function resolveSwitch(value: ListEntry) {
  const transport = new FakeRpcTransport([
    {
      descriptor: SelectorService.method.resolve,
      result: create(SelectorResolveResultSchema, {
        outcome: { case: "success", value: { worktree: value } },
      }),
    },
  ]);
  const client = new ApiClient(transport, unexpectedProjectOverflow);
  const operation = (await client.resolveWorktreeSelector("33333333-3333-4333-8333-333333333333", "feature"))
    .worktree.projection.switch;
  expect(transport.attachedSessionCalls).toContainEqual({
    sessionID: "33333333-3333-4333-8333-333333333333",
    method: operationName(SelectorService.method.resolve),
  });
  if (operation === undefined) throw new Error("fixture omitted Switch authority");
  return operation;
}

async function resolvePreview(
  kind: DirtyStateKind,
  worktree: TopologyEntry,
  details: Readonly<{ dirtyFileCount?: number; unknownCause?: string }> = {},
) {
  const transport = new FakeRpcTransport([
    {
      descriptor: DeletePreviewService.method.get,
      result: create(DeletePreviewResultSchema, {
        outcome: {
          case: "success",
          value: {
            worktree,
            deletionSelector: "worktree-1",
            cleanliness: { kind, ...details },
          },
        },
      }),
    },
  ]);
  const client = new ApiClient(transport, unexpectedProjectOverflow);
  const preview = await client.previewWorktreeDelete(
    { kind: "session", sessionID: "33333333-3333-4333-8333-333333333333" },
    "feature",
  );
  expect(transport.attachedSessionCalls).toContainEqual({
    sessionID: "33333333-3333-4333-8333-333333333333",
    method: operationName(DeletePreviewService.method.get),
  });
  return preview;
}
