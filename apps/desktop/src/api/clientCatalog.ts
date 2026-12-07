import { CatalogContractError, ContractError } from "./errors";
import { create, operationName } from "@app/server-api-contract";
import {
  SessionCatalogService,
  SessionCategory as GeneratedSessionCategory,
  SessionGroup as GeneratedSessionGroup,
  type SessionGroupEntry as GeneratedSessionGroupEntry,
  type SessionGroupInfo as GeneratedSessionGroupInfo,
  type SessionSummaryValid,
} from "@app/server-api-contract/gen/kent/api/project/session_catalog_pb";
import {
  sessionCatalogPageSize,
  type SessionCatalogPage,
  type SessionCatalogSummary,
  type SessionCategory,
  type SessionGroup,
  type SessionGroupEntry,
  type SessionGroupEntryVersion,
  type SessionGroupInfo,
} from "./models";
import { requireUnarySuccess } from "./protobufRpc";
import type { RpcTransport } from "./transport";
import { timestampMillis } from "./clientTime";

export function requireCatalogProject(method: string, expected: string, actual: string): void {
  if (actual !== expected) throw CatalogContractError.projectMismatch(method, expected, actual);
}

export type SessionPageQuery = Readonly<{
  projectID: string;
  category: SessionCategory;
  offset: number;
  group?: SessionGroup;
}>;

export async function listSessionPage(
  transport: RpcTransport,
  query: SessionPageQuery,
): Promise<SessionCatalogPage> {
  const { projectID, category, offset, group } = query;
  const method = SessionCatalogService.method.page;
  const operation = operationName(method);
  const success = requireUnarySuccess(
    method,
    await transport.callDescriptor(
      method,
      create(method.input, {
        projectId: projectID,
        category: sessionCategoryToGenerated(category),
        offset,
        limit: sessionCatalogPageSize,
        ...(group === undefined ? {} : { group: sessionGroupToGenerated(group) }),
      }),
    ),
  );
  if (success.sessions.length > sessionCatalogPageSize) {
    throw CatalogContractError.malformedResponse(
      operation,
      new ContractError(`Session page exceeds the requested ${String(sessionCatalogPageSize)} rows.`),
    );
  }
  const groupInfo = success.groupInfo === undefined ? undefined : sessionGroupInfo(success.groupInfo);
  if ((group === undefined) !== (groupInfo === undefined)) {
    throw CatalogContractError.malformedResponse(
      operation,
      new ContractError("Session page group metadata does not match the requested window."),
    );
  }
  if (groupInfo !== undefined && groupInfo.group !== group) {
    throw CatalogContractError.malformedResponse(
      operation,
      new ContractError("Session page group does not match the requested window."),
    );
  }
  const response: SessionCatalogPage = {
    projectID: success.projectId,
    category: sessionCategoryFromGenerated(success.category),
    sessions: success.sessions.map(sessionSummary),
    nextOffset: success.nextOffset ?? null,
    ...(groupInfo === undefined ? {} : { groupInfo }),
  };
  requireCatalogProject(operation, projectID, response.projectID);
  if (response.category !== category) {
    throw CatalogContractError.sessionCategoryMismatch(operation, category, response.category);
  }
  return response;
}

function sessionGroupInfo(info: GeneratedSessionGroupInfo): SessionGroupInfo {
  const group = sessionGroupFromGenerated(info.group);
  const hasSessions = info.hasSessions;
  if (group === "needs_attention") {
    if (info.entryVersion === undefined) {
      throw new ContractError("Needs Attention group metadata omitted its entry version.");
    }
    return { group, hasSessions, entryVersion: sessionGroupEntryVersion(info.entryVersion) };
  }
  if (info.entryVersion !== undefined) {
    throw new ContractError("Session group metadata carries an unexpected entry version.");
  }
  return { group, hasSessions };
}

export function sessionGroupEntryFromGenerated(entry: GeneratedSessionGroupEntry): SessionGroupEntry {
  const category = sessionCategoryFromGenerated(entry.category);
  const group = sessionGroupFromGenerated(entry.group);
  if (group === "needs_attention") {
    if (entry.entryVersion === undefined) {
      throw new ContractError("Needs Attention group entry omitted its entry version.");
    }
    return { category, group, entryVersion: sessionGroupEntryVersion(entry.entryVersion) };
  }
  if (entry.entryVersion !== undefined) {
    throw new ContractError("Session group entry carries an unexpected entry version.");
  }
  return { category, group };
}

function sessionGroupEntryVersion(version: {
  readonly publisherId: string;
  readonly entries: bigint;
}): SessionGroupEntryVersion {
  return { publisherID: version.publisherId, entries: version.entries };
}

function sessionGroupToGenerated(group: SessionGroup): GeneratedSessionGroup {
  switch (group) {
    case "needs_attention":
      return GeneratedSessionGroup.NEEDS_ATTENTION;
    case "active":
      return GeneratedSessionGroup.ACTIVE;
    case "inactive":
      return GeneratedSessionGroup.INACTIVE;
  }
}

function sessionGroupFromGenerated(group: GeneratedSessionGroup): SessionGroup {
  switch (group) {
    case GeneratedSessionGroup.NEEDS_ATTENTION:
      return "needs_attention";
    case GeneratedSessionGroup.ACTIVE:
      return "active";
    case GeneratedSessionGroup.INACTIVE:
      return "inactive";
    case GeneratedSessionGroup.UNSPECIFIED:
      throw new ContractError("Session group is unspecified.");
  }
}

function sessionSummary(summary: SessionSummaryValid): SessionCatalogSummary {
  return {
    id: summary.sessionId,
    shortID: summary.shortId ?? null,
    category: sessionCategoryFromGenerated(summary.category),
    name: summary.name ?? null,
    firstPromptPreview: summary.firstPromptPreview ?? null,
    updatedAt: timestampMillis(summary.updatedAt),
  };
}

function sessionCategoryToGenerated(category: SessionCategory): GeneratedSessionCategory {
  switch (category) {
    case "main":
      return GeneratedSessionCategory.MAIN;
    case "subagent":
      return GeneratedSessionCategory.SUBAGENT;
  }
}

export function sessionCategoryFromGenerated(category: GeneratedSessionCategory): SessionCategory {
  switch (category) {
    case GeneratedSessionCategory.MAIN:
      return "main";
    case GeneratedSessionCategory.SUBAGENT:
      return "subagent";
    case GeneratedSessionCategory.UNSPECIFIED:
      throw new ContractError("Session category is unspecified.");
  }
}
