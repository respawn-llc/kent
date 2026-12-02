import { expect, it } from "bun:test";
import { create, operationName } from "@app/server-api-contract";
import {
  AttachSessionErrorSchema,
  AttachSessionResultSchema,
  ConnectionService,
} from "@app/server-api-contract/gen/kent/api/connection/connection_pb";
import { ProjectAvailability } from "@app/server-api-contract/gen/kent/api/project/project_pb";

import { ApiClient } from "./client";
import { RpcError } from "./errors";
import { FakeRpcTransport, unexpectedProjectOverflow } from "@/test-support/api";

const sessionID = "7fd3bc93-f11c-4814-87d0-b60f10e6dd5c";
const attachSession = ConnectionService.method.attachSession;

it("returns only the Session route facts from an authorized attachment", async () => {
  const transport = new FakeRpcTransport([
    {
      descriptor: attachSession,
      result: create(AttachSessionResultSchema, {
        outcome: {
          case: "success",
          value: {
            attachment: {
              case: "session",
              value: {
                projectId: "linked-project",
                workspaceId: "workspace-2",
                workspaceRoot: "/workspace-2",
                sessionId: sessionID,
                reattachCapability: "discarded-capability",
              },
            },
          },
        },
      }),
    },
  ]);

  expect(new ApiClient(transport, unexpectedProjectOverflow).resolveSessionLink(sessionID)).resolves.toEqual({
    kind: "resolved",
    projectID: "linked-project",
    sessionID,
  });
  expect(transport.descriptorCalls).toHaveLength(1);
  expect(transport.descriptorCalls[0]?.descriptor).toBe(attachSession);
});

it.each([
  {
    name: "missing Session",
    code: "session_not_found",
    detail: { case: "sessionNotFound", value: { sessionId: sessionID } },
  },
  {
    name: "missing Project",
    code: "project_not_found",
    detail: { case: "projectNotFound", value: { sessionId: sessionID, projectId: "linked-project" } },
  },
  {
    name: "unregistered Workspace",
    code: "workspace_not_registered",
    detail: {
      case: "workspaceNotRegistered",
      value: { sessionId: sessionID, projectId: "linked-project", workspaceId: "workspace-2" },
    },
  },
  {
    name: "unavailable Project",
    code: "project_unavailable",
    detail: {
      case: "projectUnavailable",
      value: {
        projectId: "linked-project",
        rootPath: "/workspace-2",
        availability: ProjectAvailability.INACCESSIBLE,
      },
    },
  },
] as const)(
  "projects an attachment failure for a $name as an unavailable target",
  async ({ code, detail }) => {
    const transport = new FakeRpcTransport([
      {
        descriptor: attachSession,
        error: new RpcError({
          code,
          message: `${operationName(attachSession)} failed with code ${code}.`,
          method: operationName(attachSession),
          data: create(AttachSessionErrorSchema, { code, detail }),
        }),
      },
    ]);

    expect(
      new ApiClient(transport, unexpectedProjectOverflow).resolveSessionLink(sessionID),
    ).resolves.toEqual({
      kind: "unavailable",
    });
  },
);

it("keeps internal attachment failures available for Retry", async () => {
  const transport = new FakeRpcTransport([
    {
      descriptor: attachSession,
      error: new RpcError({
        code: "internal_failure",
        message: `${operationName(attachSession)} failed with code internal_failure.`,
        method: operationName(attachSession),
        data: create(AttachSessionErrorSchema, {
          code: "internal_failure",
          detail: { case: "internalFailure", value: {} },
        }),
      }),
    },
  ]);

  expect(
    new ApiClient(transport, unexpectedProjectOverflow).resolveSessionLink(sessionID),
  ).rejects.toMatchObject({
    code: "internal_failure",
  });
});
