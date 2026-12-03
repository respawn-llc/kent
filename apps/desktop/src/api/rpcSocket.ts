import {
  create,
  decode,
  decodeEnvelope,
  operationName,
  subscriptionAssociations,
  type DescMessage,
  type DescMethod,
  type MessageShape,
  type MessageValidType,
} from "@app/server-api-contract";
import { ConnectionService } from "@app/server-api-contract/gen/kent/api/connection/connection_pb";
import type { AttachSessionError } from "@app/server-api-contract/gen/kent/api/connection/connection_pb";
import {
  binaryFrameBytes,
  binaryFramePayload,
  completeDescriptorResponse,
  decodeDescriptorResponse,
  descriptorResponseFromEnvelope,
  encodeDescriptorCall,
} from "./descriptorRpc";
import { ContractError, ProtocolMismatchError, ServerRootMismatchError, TransportError } from "./errors";
import { protobufRpcError } from "./protobufRpc";
import { requireProjectAttachment } from "./chatAttachment";
import { handleDescriptorSubscriptionFailure, InvalidTranscriptEventError } from "./subscriptionErrors";
import type {
  DescriptorSubscriptionInput,
  ProjectAttachment,
  SessionAttachment,
  SessionAttachmentTarget,
} from "./transport";

export const protocolVersion = __KENT_PROTOCOL_VERSION__;
type SocketResponse<Result> = Readonly<{ kind: "unmatched" }> | Readonly<{ kind: "matched"; result: Result }>;
type SocketRequestOptions = Readonly<{
  timeoutMilliseconds: number | null;
  signal?: AbortSignal;
}>;

export async function openSocket(
  endpoint: string,
  timeoutMilliseconds: number,
  signal?: AbortSignal,
): Promise<WebSocket> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted === true) {
      reject(new TransportError(`Connection to ${endpoint} was canceled.`));
      return;
    }
    const socket = new WebSocket(endpoint);
    socket.binaryType = "arraybuffer";
    const timeout = setTimeout(() => {
      fail(new TransportError(`Connection to ${endpoint} timed out.`));
    }, timeoutMilliseconds);
    const cleanup = () => {
      clearTimeout(timeout);
      socket.removeEventListener("open", open);
      socket.removeEventListener("error", error);
      socket.removeEventListener("close", close);
      signal?.removeEventListener("abort", abort);
    };
    const fail = (cause: Error) => {
      cleanup();
      socket.close();
      reject(cause);
    };
    const open = () => {
      cleanup();
      resolve(socket);
    };
    const error = () => {
      fail(new TransportError(`Unable to connect to ${endpoint}.`));
    };
    const close = () => {
      fail(new TransportError(`Connection to ${endpoint} closed before opening.`));
    };
    const abort = () => {
      fail(new TransportError(`Connection to ${endpoint} was canceled.`));
    };
    socket.addEventListener("open", open, { once: true });
    socket.addEventListener("error", error, { once: true });
    socket.addEventListener("close", close, { once: true });
    signal?.addEventListener("abort", abort, { once: true });
  });
}

export async function sendSocketDescriptorRequest<Method extends DescMethod>(
  socket: WebSocket,
  method: Method,
  request: MessageShape<Method["input"]>,
  options: SocketRequestOptions,
): Promise<MessageValidType<Method["output"]>> {
  const correlation = `${method.name}-${Date.now().toString()}`;
  const { operation, bytes } = encodeDescriptorCall(method, request, correlation);
  return sendSocketFrame(
    socket,
    { label: operation, frame: binaryFramePayload(bytes) },
    (event): SocketResponse<MessageValidType<Method["output"]>> => {
      const frame = binaryFrameBytes(event.data);
      if (frame === undefined) {
        return { kind: "unmatched" };
      }
      const response = decodeDescriptorResponse(frame);
      if (response.correlation !== correlation) {
        return { kind: "unmatched" };
      }
      return { kind: "matched", result: completeDescriptorResponse(method, correlation, response) };
    },
    options,
  );
}

export async function runSocketDescriptorSubscription<
  Method extends DescMethod,
  EventDescriptor extends DescMessage,
  CompletionDescriptor extends DescMessage,
>(
  input: DescriptorSubscriptionInput<Method, EventDescriptor, CompletionDescriptor> &
    Readonly<{
      socket: WebSocket;
      signal: AbortSignal;
    }>,
): Promise<void> {
  const { socket, method, request, eventDescriptor, completionDescriptor, onStart, handler, signal } = input;
  const associations = subscriptionAssociations(method);
  requireAssociatedDescriptor(associations.event.input, eventDescriptor, "event");
  requireAssociatedDescriptor(associations.completion.input, completionDescriptor, "completion");
  const correlation = `${method.name}-${Date.now().toString()}`;
  const { operation, bytes } = encodeDescriptorCall(method, request, correlation);
  return new Promise((resolve, reject) => {
    let acknowledged = false;
    let terminal = false;
    let completionFailure: Error | undefined;
    let settled = false;
    const timeout =
      input.establishmentTimeoutMs == null
        ? null
        : setTimeout(() => {
            finish(new TransportError(`${operation} subscription establishment timed out.`));
          }, input.establishmentTimeoutMs);
    const cleanup = () => {
      if (timeout !== null) clearTimeout(timeout);
      socket.removeEventListener("message", message);
      socket.removeEventListener("close", close);
      socket.removeEventListener("error", error);
      signal.removeEventListener("abort", abort);
    };
    const finish = (failure?: Error) => {
      if (settled) return;
      settled = true;
      cleanup();
      if (failure === undefined) resolve();
      else reject(failure);
    };
    const handleResponse = (envelope: ReturnType<typeof decodeEnvelope>) => {
      const response = descriptorResponseFromEnvelope(envelope);
      if (input.transcriptRejection !== undefined && (acknowledged || response.correlation !== correlation))
        throw new ContractError("Transcript subscription received an unexpected result.");
      if (response.correlation !== correlation) return;
      onStart(completeDescriptorResponse(method, correlation, response));
      acknowledged = true;
      if (timeout !== null) clearTimeout(timeout);
      if (!terminal) handler.onOpen?.();
      else finish(completionFailure);
    };
    const handleNotification = (
      notification: Readonly<{ operation: string; payload?: Uint8Array | undefined }>,
    ) => {
      if (notification.payload === undefined) {
        throw new TransportError(`${notification.operation} notification payload is required.`);
      }
      if (notification.operation === operationName(associations.event)) {
        let decoded: MessageValidType<EventDescriptor>;
        try {
          decoded = decode(eventDescriptor, notification.payload);
        } catch (cause) {
          if (input.transcriptRejection === undefined) throw cause;
          throw new InvalidTranscriptEventError(
            new ContractError("Transcript event is invalid.", [], 0, { cause }),
          );
        }
        handler.onEvent(decoded);
        return;
      }
      if (notification.operation === operationName(associations.completion)) {
        const completion = decode(completionDescriptor, notification.payload);
        completionFailure = handler.onComplete(completion) ?? undefined;
        terminal = true;
        if (acknowledged) {
          finish(completionFailure);
          socket.close();
        }
        return;
      }
      throw new TransportError(`${operation} received unexpected notification ${notification.operation}.`);
    };
    const message = (event: MessageEvent<unknown>) => {
      try {
        const frame = binaryFrameBytes(event.data);
        if (frame === undefined) {
          throw new TransportError(`${operation} subscription received a non-binary frame.`);
        }
        const envelope = decodeEnvelope(frame);
        switch (envelope.frame.case) {
          case "result":
          case "transportFailure":
            handleResponse(envelope);
            return;
          case "notificationEvent":
            handleNotification(envelope.frame.value);
            return;
          case "call":
          case undefined:
            throw new TransportError(`${operation} subscription received an unexpected envelope.`);
        }
      } catch (cause) {
        const failure = handleDescriptorSubscriptionFailure(
          cause,
          operation,
          (error) => {
            handler.onError(error);
          },
          input.transcriptRejection === undefined
            ? undefined
            : (error) => input.transcriptRejection?.onInvalidEvent(error),
        );
        if (failure === undefined) return;
        finish(failure);
        socket.close();
      }
    };
    const close = () => {
      if (signal.aborted) finish();
      else if (terminal && acknowledged) finish(completionFailure);
      else finish(new TransportError("Subscription socket closed."));
    };
    const error = () => {
      finish(new TransportError("Subscription socket failed."));
    };
    const abort = () => {
      socket.close();
      finish();
    };
    socket.addEventListener("message", message);
    socket.addEventListener("close", close, { once: true });
    socket.addEventListener("error", error, { once: true });
    signal.addEventListener("abort", abort, { once: true });
    try {
      socket.send(binaryFramePayload(bytes));
    } catch (cause) {
      finish(cause instanceof Error ? cause : new TransportError(`${operation} request failed to send.`));
    }
  });
}

function requireAssociatedDescriptor(
  associated: DescMessage,
  projected: DescMessage,
  kind: "event" | "completion",
): void {
  if (associated !== projected) {
    throw new TransportError(`Descriptor subscription ${kind} projector does not match its association.`);
  }
}

export async function setupSocket(
  socket: WebSocket,
  options: Readonly<{
    timeoutMilliseconds: number;
    expectedRootId: string;
    signal?: AbortSignal;
    sessionID?: string;
    projectSelector?: Readonly<{
      projectID: string;
      workspace: Readonly<{ workspaceID: string } | { workspaceRoot: string }>;
    }>;
  }>,
): Promise<ProjectAttachment | SessionAttachmentSetup | null> {
  const requestOptions =
    options.signal === undefined
      ? { timeoutMilliseconds: options.timeoutMilliseconds }
      : { timeoutMilliseconds: options.timeoutMilliseconds, signal: options.signal };
  const handshake = await sendSocketDescriptorRequest(
    socket,
    ConnectionService.method.handshake,
    create(ConnectionService.method.handshake.input, { protocolVersion }),
    requestOptions,
  );
  requireDescriptorSuccess(ConnectionService.method.handshake, handshake);
  const identity = handshake.outcome.case === "success" ? handshake.outcome.value.identity : undefined;
  assertReportedRoot(identity?.persistenceRootId, options.expectedRootId);
  let attachment: ProjectAttachment | SessionAttachment | null = null;
  if (options.projectSelector !== undefined) {
    const request = create(ConnectionService.method.attachProject.input, {
      projectId: options.projectSelector.projectID,
      workspace:
        "workspaceID" in options.projectSelector.workspace
          ? { case: "workspaceId", value: options.projectSelector.workspace.workspaceID }
          : { case: "workspaceRoot", value: options.projectSelector.workspace.workspaceRoot },
    });
    const result = await sendSocketDescriptorRequest(
      socket,
      ConnectionService.method.attachProject,
      request,
      requestOptions,
    );
    attachment = requireProjectAttachment(projectAttachmentFromResult(result), options.projectSelector);
  }
  if (options.sessionID !== undefined) {
    const attachment = await sendSocketDescriptorRequest(
      socket,
      ConnectionService.method.attachSession,
      create(ConnectionService.method.attachSession.input, {
        sessionId: { value: { case: "sessionId", value: options.sessionID } },
      }),
      requestOptions,
    );
    return sessionAttachmentFromResult(attachment);
  }
  return attachment;
}

function projectAttachmentFromResult(
  result: MessageShape<typeof ConnectionService.method.attachProject.output>,
): ProjectAttachment {
  requireDescriptorSuccess(ConnectionService.method.attachProject, result);
  if (result.outcome.case !== "success" || result.outcome.value.attachment.case !== "project")
    throw new ContractError("Project attachment returned an unexpected attachment arm.");
  const attachment = result.outcome.value.attachment.value;
  const workspaceSelection = attachment.workspaceSelection;
  if (workspaceSelection.case === undefined) {
    throw new ContractError("Project attachment omitted its workspace selection.");
  }
  return {
    projectID: attachment.projectId,
    workspaceID: attachment.workspaceId,
    workspaceRoot: attachment.workspaceRoot,
    workspaceSelection:
      workspaceSelection.case === "selectedById"
        ? { kind: "workspaceID", workspaceID: workspaceSelection.value.workspaceId }
        : {
            kind: "workspaceRoot",
            requestedRoot: workspaceSelection.value.requestedRoot,
            canonicalRoot: workspaceSelection.value.canonicalRoot,
          },
  };
}

type SessionAttachmentSetup = SessionAttachment | Readonly<{ kind: "unavailable"; error: Error }>;

function sessionAttachmentFromResult(
  result: MessageShape<typeof ConnectionService.method.attachSession.output>,
): SessionAttachmentSetup {
  switch (result.outcome.case) {
    case "error": {
      const error = protobufRpcError(ConnectionService.method.attachSession, result.outcome.value);
      if (isUnavailableSessionAttachment(result.outcome.value)) return { kind: "unavailable", error };
      throw error;
    }
    case undefined:
      throw new TransportError(
        `${operationName(ConnectionService.method.attachSession)} returned no outcome.`,
      );
    case "success": {
      if (result.outcome.value.attachment.case !== "session") {
        throw new TransportError("Session attachment returned an unexpected attachment arm.");
      }
      const attachment = result.outcome.value.attachment.value;
      return {
        projectID: attachment.projectId,
        workspaceID: attachment.workspaceId,
        workspaceRoot: attachment.workspaceRoot,
        sessionID: attachment.sessionId,
      };
    }
  }
}

function isUnavailableSessionAttachment(failure: AttachSessionError): boolean {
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

export function prepareSessionAttachmentTarget(target: SessionAttachmentTarget): SessionAttachmentTarget {
  const sessionID = target.sessionID.trim();
  if (sessionID.length === 0) {
    throw new TransportError("Session attachment requires a Session ID.");
  }
  return { sessionID };
}

export function isSessionAttachmentUnavailable(
  attachment: ProjectAttachment | SessionAttachmentSetup | null,
): attachment is Extract<SessionAttachmentSetup, { kind: "unavailable" }> {
  return attachment !== null && "kind" in attachment;
}

export function requireSessionAttachment(
  attachment: ProjectAttachment | SessionAttachmentSetup | null,
  target: SessionAttachmentTarget,
): SessionAttachment {
  if (isSessionAttachmentUnavailable(attachment)) {
    throw attachment.error;
  }
  if (attachment === null || !("sessionID" in attachment)) {
    throw new ContractError("Session attachment was not established.");
  }
  if (attachment.sessionID !== target.sessionID) {
    throw new TransportError("Session attachment does not match its requested Session.");
  }
  return attachment;
}

async function sendSocketFrame<Result>(
  socket: WebSocket,
  request: Readonly<{ label: string; frame: ArrayBuffer }>,
  decodeResponse: (event: MessageEvent<unknown>) => SocketResponse<Result>,
  options: SocketRequestOptions,
): Promise<Result> {
  const { frame, label } = request;
  const { signal, timeoutMilliseconds } = options;
  return new Promise((resolve, reject) => {
    if (signal?.aborted === true) {
      reject(new TransportError(`${label} request was canceled.`));
      return;
    }
    const timeout =
      timeoutMilliseconds === null
        ? null
        : setTimeout(() => {
            fail(new TransportError(`${label} request timed out.`));
          }, timeoutMilliseconds);
    const cleanup = () => {
      if (timeout !== null) {
        clearTimeout(timeout);
      }
      socket.removeEventListener("message", listener);
      socket.removeEventListener("close", close);
      socket.removeEventListener("error", error);
      signal?.removeEventListener("abort", abort);
    };
    const fail = (cause: Error) => {
      cleanup();
      reject(cause);
    };
    const listener = (event: MessageEvent<unknown>) => {
      try {
        const response = decodeResponse(event);
        if (response.kind === "unmatched") {
          return;
        }
        cleanup();
        resolve(response.result);
      } catch (cause) {
        fail(cause instanceof Error ? cause : new TransportError(`${label} response decoding failed.`));
      }
    };
    const close = () => {
      fail(new TransportError(`${label} request closed before response.`));
    };
    const error = () => {
      fail(new TransportError(`${label} request failed before response.`));
    };
    const abort = () => {
      fail(new TransportError(`${label} request was canceled.`));
    };
    socket.addEventListener("message", listener);
    socket.addEventListener("close", close, { once: true });
    socket.addEventListener("error", error, { once: true });
    signal?.addEventListener("abort", abort, { once: true });
    try {
      socket.send(frame);
    } catch (cause) {
      fail(cause instanceof Error ? cause : new TransportError(`${label} request failed to send.`));
    }
  });
}

function requireDescriptorSuccess(
  method:
    | typeof ConnectionService.method.handshake
    | typeof ConnectionService.method.attachProject
    | typeof ConnectionService.method.attachSession,
  result:
    | MessageShape<typeof ConnectionService.method.handshake.output>
    | MessageShape<typeof ConnectionService.method.attachProject.output>
    | MessageShape<typeof ConnectionService.method.attachSession.output>,
): void {
  switch (result.outcome.case) {
    case "success":
      return;
    case "error":
      if (
        method === ConnectionService.method.handshake &&
        result.outcome.value.code === "protocol_version_mismatch"
      ) {
        const detail = result.outcome.value.detail;
        if (detail.case !== "protocolVersionMismatch") {
          throw protobufRpcError(method, result.outcome.value);
        }
        throw new ProtocolMismatchError(detail.value.requiredProtocolVersion, protocolVersion);
      }
      throw protobufRpcError(method, result.outcome.value);
    case undefined:
      throw new TransportError(`${operationName(method)} returned no outcome.`);
  }
}

function assertReportedRoot(reported: string | undefined, expectedRootId: string): void {
  if (expectedRootId.length === 0) {
    return;
  }
  if ((reported ?? "") !== expectedRootId) {
    throw new ServerRootMismatchError(
      "The Kent server on this endpoint serves a different persistence root than the one this app is configured for. Start a server for the selected root (kent serve --persistence-root <root>) or check KENT_PERSISTENCE_ROOT.",
    );
  }
}
