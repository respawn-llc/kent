import { unexpectedProjectOverflow } from "@/test-support/api";
import { describe, expect, it } from "bun:test";
import { create, decode, encode } from "@app/server-api-contract";
import { toBinary } from "@bufbuild/protobuf";
import {
  ProjectAvailability,
  ProjectCatalogService,
} from "@app/server-api-contract/gen/kent/api/project/project_pb";
import {
  SessionCatalogService,
  SessionCategory,
  SessionStatus,
} from "@app/server-api-contract/gen/kent/api/project/session_catalog_pb";
import { FakeRpcTransport } from "@/test-support/api";
import { ApiClient } from "./client";
import { isProjectMissingError, RpcError } from "./index";

describe("ApiClient catalog boundary", () => {
  it.each([
    ["0", true],
    ["+0001", true],
    ["9223372036854775807", true],
    ["-1", false],
    ["invalid", false],
    ["9223372036854775808", false],
  ])("validates Project Home page token %s", (pageToken, valid) => {
    const schema = ProjectCatalogService.method.listHome.input;
    const encodeRequest = () => encode(schema, create(schema, { pageToken }));
    if (valid) expect(encodeRequest).not.toThrow();
    else expect(encodeRequest).toThrow();
  });

  it.each([
    { category: SessionCategory.MAIN, expected: "main" as const },
    { category: SessionCategory.SUBAGENT, expected: "subagent" as const },
  ])("projects a $expected Session page", async ({ category, expected }) => {
    const client = clientWith(
      SessionCatalogService.method.page,
      sessionResult({ category, nextOffset: 100 }),
    );

    await expect(client.listSessionPage("project-1", expected, 50)).resolves.toMatchObject({
      projectID: "project-1",
      category: expected,
      sessions: [],
      nextOffset: 100,
    });
  });

  it("rejects a Session page for another Project", async () => {
    const client = clientWith(SessionCatalogService.method.page, sessionResult({ projectId: "project-2" }));

    await expect(client.listSessionPage("project-1", "main", 0)).rejects.toMatchObject({
      reason: "project_mismatch",
      expectedProjectID: "project-1",
      actualProjectID: "project-2",
    });
  });

  it.each([
    { status: SessionStatus.WORKING, expected: "working" },
    { status: SessionStatus.COMPACTING, expected: "compacting" },
    { status: SessionStatus.WAITING_FOR_QUESTION, expected: "waiting_for_question" },
    { status: SessionStatus.WAITING_FOR_APPROVAL, expected: "waiting_for_approval" },
    { status: SessionStatus.ERROR, expected: "error" },
    { status: SessionStatus.STOPPED, expected: "stopped" },
    { status: SessionStatus.IDLE, expected: "idle" },
  ] as const)("maps Session status $status to $expected", async ({ status, expected }) => {
    const sessionID = "11111111-1111-4111-8111-111111111111";
    const client = clientWith(
      SessionCatalogService.method.page,
      sessionResult({ sessions: [{ sessionId: sessionID, status }] }),
    );

    const page = await client.listSessionPage("project-1", "main", 0);

    expect(page.sessions).toHaveLength(1);
    expect(page.sessions[0]).toMatchObject({ id: sessionID, status: expected });
  });

  it.each([
    { label: "missing", status: undefined },
    { label: "unspecified", status: SessionStatus.UNSPECIFIED },
    { label: "unknown", status: unknownSessionStatus() },
  ])("rejects incoming Session status $label at the status field", ({ status }) => {
    const schema = SessionCatalogService.method.page.output;
    const result = sessionResult({
      sessions: [
        {
          sessionId: "11111111-1111-4111-8111-111111111111",
          ...(status === undefined ? {} : { status }),
        },
      ],
    });
    if (status === SessionStatus.UNSPECIFIED) {
      // Proto3 omits default enum values. Force tag 7 / varint 0 onto the wire
      // so this case exercises explicitly encoded zero as well as absence.
      const row = result.outcome.case === "success" && result.outcome.value.sessions[0];
      if (!row) throw new Error("missing fixture Session row");
      row.$unknown = [{ no: 7, wireType: 0, data: new Uint8Array([0]) }];
    }
    // Serialize as a remote peer without Kent's outgoing validation, then
    // exercise the production decoder used for incoming responses.
    const wire = toBinary(schema, result);
    let error: unknown;
    try {
      decode(schema, wire);
    } catch (cause) {
      error = cause;
    }
    expect(error).toBeInstanceOf(Error);
    expect(hasStatusViolation(error)).toBe(true);
  });

  it("rejects a Session page for another category", async () => {
    const client = clientWith(
      SessionCatalogService.method.page,
      sessionResult({ category: SessionCategory.SUBAGENT }),
    );

    await expect(client.listSessionPage("project-1", "main", 0)).rejects.toMatchObject({
      reason: "session_category_mismatch",
    });
  });

  it("projects terminal Project Home and full Workspace pages", async () => {
    const terminalProjectPage = clientWith(
      ProjectCatalogService.method.listHome,
      create(ProjectCatalogService.method.listHome.output, {
        outcome: {
          case: "success",
          value: {
            projects: [
              {
                projectId: "project-1",
                projectKey: "PRJ",
                displayName: "Project",
                primaryWorkspace: {
                  workspaceId: "workspace-1",
                  displayName: "Workspace",
                  rootPath: "/workspace",
                  availability: ProjectAvailability.AVAILABLE,
                  isPrimary: true,
                  updatedAt: { seconds: 1n, nanos: 0 },
                },
                updatedAt: { seconds: 1n, nanos: 0 },
              },
            ],
          },
        },
      }),
    );
    await expect(terminalProjectPage.listProjects(null)).resolves.toMatchObject({
      projects: [{ defaultWorkflowID: null, defaultWorkflowName: null }],
      nextPageToken: null,
    });

    const client = clientWith(
      ProjectCatalogService.method.listWorkspaces,
      workspaceResult({ workspaceCount: 100, nextOffset: 100 }),
    );

    const page = await client.listWorkspaces("project-1", 0);
    expect(page).toMatchObject({
      projectID: "project-1",
      offset: 0,
      nextOffset: 100,
    });
    expect(page.workspaces[0]).toMatchObject({ id: "workspace-0", rootPath: "/workspace/0" });
  });

  it.each([
    { workspaceCount: 1, nextOffset: 100 },
    { workspaceCount: 100, nextOffset: 50 },
  ])("rejects a malformed Workspace continuation %#", async (response) => {
    const client = clientWith(ProjectCatalogService.method.listWorkspaces, workspaceResult(response));

    await expect(client.listWorkspaces("project-1", 0)).rejects.toMatchObject({
      reason: "malformed_response",
    });
  });

  it("preserves typed protobuf failures as RpcError", async () => {
    const client = clientWith(
      ProjectCatalogService.method.listWorkspaces,
      create(ProjectCatalogService.method.listWorkspaces.output, {
        outcome: {
          case: "error",
          value: {
            code: "project_not_found",
            detail: {
              case: "projectNotFound",
              value: { projectId: "project-1" },
            },
          },
        },
      }),
    );

    const error = await client.listWorkspaces("project-1", 0).catch((cause: unknown) => cause);
    expect(error).toBeInstanceOf(RpcError);
    expect(isProjectMissingError(error)).toBe(true);
    expect(error).toMatchObject({
      method: "kent.api.project.project_catalog_service.list_workspaces",
      data: { code: "project_not_found" },
    });
  });
});

function unknownSessionStatus(): SessionStatus {
  // IDLE is 7; 99 is outside the defined enum without a type assertion.
  let status = SessionStatus.IDLE;
  status += 92;
  return status;
}

function hasStatusViolation(error: unknown): boolean {
  if (!(error instanceof Error) || !("violations" in error)) return false;
  const violations: unknown = error.violations;
  if (!Array.isArray(violations)) return false;
  return violations.some((violation: unknown) => {
    if (violation === null || !(violation instanceof Object) || !("field" in violation)) {
      return false;
    }
    const field: unknown = violation.field;
    return (
      Array.isArray(field) &&
      field.some((element: unknown) => {
        return (
          element !== null && element instanceof Object && "name" in element && element.name === "status"
        );
      })
    );
  });
}

function clientWith(
  descriptor:
    | typeof SessionCatalogService.method.page
    | typeof ProjectCatalogService.method.listHome
    | typeof ProjectCatalogService.method.listWorkspaces,
  result: ReturnType<typeof create>,
): ApiClient {
  return new ApiClient(new FakeRpcTransport([{ descriptor, result }]), unexpectedProjectOverflow);
}

function sessionResult(
  response: Readonly<{
    projectId?: string;
    category?: SessionCategory;
    nextOffset?: number;
    sessions?: readonly Readonly<{ sessionId: string; status?: SessionStatus }>[];
  }> = {},
) {
  return create(SessionCatalogService.method.page.output, {
    outcome: {
      case: "success",
      value: {
        projectId: response.projectId ?? "project-1",
        category: response.category ?? SessionCategory.MAIN,
        sessions: (response.sessions ?? []).map((session) => ({
          sessionId: session.sessionId,
          name: "Review chat",
          firstPromptPreview: "Review the change",
          updatedAt: { seconds: 1n, nanos: 0 },
          ...(session.status === undefined ? {} : { status: session.status }),
        })),
        ...(response.nextOffset === undefined ? {} : { nextOffset: response.nextOffset }),
      },
    },
  });
}

function workspaceResult(response: Readonly<{ workspaceCount: number; nextOffset: number }>) {
  return create(ProjectCatalogService.method.listWorkspaces.output, {
    outcome: {
      case: "success",
      value: {
        projectId: "project-1",
        offset: 0,
        workspaces: Array.from({ length: response.workspaceCount }, (_, index) => ({
          workspaceId: `workspace-${String(index)}`,
          displayName: `Workspace ${String(index)}`,
          rootPath: `/workspace/${String(index)}`,
          isDefault: index === 0,
        })),
        nextOffset: response.nextOffset,
      },
    },
  });
}
