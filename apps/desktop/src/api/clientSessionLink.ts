import { operationName, type Message } from "@app/server-api-contract";
import type { AttachSessionError } from "@app/server-api-contract/gen/kent/api/connection/connection_pb";

import { RpcError } from "./errors";
import type { SessionLinkResolution } from "./apiService";
import { ConnectionService } from "@app/server-api-contract/gen/kent/api/connection/connection_pb";
import type { RpcTransport } from "./transport";

const attachSessionOperation = operationName(ConnectionService.method.attachSession);

export async function resolveSessionLink(
  transport: RpcTransport,
  sessionID: string,
): Promise<SessionLinkResolution> {
  try {
    const attachment = await transport.attachSession({ sessionID });
    return {
      kind: "resolved",
      projectID: attachment.projectID,
      sessionID: attachment.sessionID,
    };
  } catch (error) {
    if (isUnavailableSessionAttachment(error)) return { kind: "unavailable" };
    throw error;
  }
}

function isUnavailableSessionAttachment(error: unknown): boolean {
  if (
    !(error instanceof RpcError) ||
    error.method !== attachSessionOperation ||
    error.data === undefined ||
    !isAttachSessionError(error.data)
  ) {
    return false;
  }
  if (error.data.code !== error.code) return false;
  return isUnavailableAttachmentFailure(error.data);
}

function isAttachSessionError(data: Message): data is AttachSessionError {
  return data.$typeName === "kent.api.connection.AttachSessionError";
}

function isUnavailableAttachmentFailure(failure: AttachSessionError): boolean {
  switch (failure.detail.case) {
    case "sessionNotFound":
      return failure.code === "session_not_found";
    case "projectNotFound":
      return failure.code === "project_not_found";
    case "workspaceNotRegistered":
      return failure.code === "workspace_not_registered";
    case "projectUnavailable":
      return failure.code === "project_unavailable";
    case "internalFailure":
    case "serverNotReady":
    case undefined:
      return false;
  }
}
