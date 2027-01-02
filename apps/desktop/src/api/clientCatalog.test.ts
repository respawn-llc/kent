import { unexpectedProjectOverflow } from "@/test-support/api";
import { describe, expect, it } from "bun:test";
import { create, encode } from "@app/server-api-contract";
import {
  ProjectAvailability,
  ProjectCatalogService,
} from "@app/server-api-contract/gen/kent/api/project/project_pb";
import {
  SessionCatalogService,
  SessionCategory,
  SessionGroup,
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
    { group: "active" as const, wireGroup: SessionGroup.ACTIVE },
    { group: "inactive" as const, wireGroup: SessionGroup.INACTIVE },
  ])(
    "requests a $group window and preserves presence when the window is empty",
    async ({ group, wireGroup }) => {
      const method = SessionCatalogService.method.page;
      const transport = new FakeRpcTransport([
        {
          descriptor: method,
          result: create(method.output, {
            outcome: {
              case: "success",
              value: {
                projectId: "project-1",
                category: SessionCategory.SUBAGENT,
                sessions: [],
                groupInfo: { group: wireGroup, hasSessions: true },
              },
            },
          }),
        },
      ]);
      const client = new ApiClient(transport, unexpectedProjectOverflow);
      const page = await client.listSessionPage("project-1", "subagent", 50, group);
      expect(transport.descriptorCalls[0]?.request).toMatchObject({
        projectId: "project-1",
        category: SessionCategory.SUBAGENT,
        offset: 50,
        limit: 50,
        group: wireGroup,
      });
      expect(page).toMatchObject({
        category: "subagent",
        sessions: [],
        nextOffset: null,
        groupInfo: { group, hasSessions: true },
      });
      expect(page.groupInfo).not.toHaveProperty("entryVersion");
    },
  );

  it.each([0n, 9007199254740993n])(
    "preserves the exact published Needs Attention entry version %s even when empty",
    async (entries) => {
      const method = SessionCatalogService.method.page;
      const publisherID = "11111111-1111-4111-8111-111111111111";
      const client = clientWith(
        method,
        create(method.output, {
          outcome: {
            case: "success",
            value: {
              projectId: "project-1",
              category: SessionCategory.MAIN,
              sessions: [],
              groupInfo: {
                group: SessionGroup.NEEDS_ATTENTION,
                hasSessions: false,
                entryVersion: { publisherId: publisherID, entries },
              },
            },
          },
        }),
      );

      const page = await client.listSessionPage("project-1", "main", 0, "needs_attention");
      expect(page.groupInfo).toEqual({
        group: "needs_attention",
        hasSessions: false,
        entryVersion: { publisherID, entries },
      });
    },
  );

  it("omits the group selector and metadata in a flat page", async () => {
    const method = SessionCatalogService.method.page;
    const transport = new FakeRpcTransport([{ descriptor: method, result: sessionResult() }]);
    const client = new ApiClient(transport, unexpectedProjectOverflow);

    const page = await client.listSessionPage("project-1", "main", 0);
    expect(transport.descriptorCalls[0]?.request).not.toHaveProperty("group");
    expect(page).not.toHaveProperty("groupInfo");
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
  }> = {},
) {
  return create(SessionCatalogService.method.page.output, {
    outcome: {
      case: "success",
      value: {
        projectId: response.projectId ?? "project-1",
        category: response.category ?? SessionCategory.MAIN,
        sessions: [],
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
