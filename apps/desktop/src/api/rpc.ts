import {
  binaryFrameBytes,
  binaryFramePayload,
  completeDescriptorResponse,
  decodeDescriptorResponse,
  descriptorResponsePhase,
  encodeDescriptorCall,
} from "./descriptorRpc";
import { InvalidResponseError, RequestTransportError, TransportError } from "./errors";
import {
  classifyResultFailure,
  decodeEnvelopeCorrelation,
  unaryConnectionPolicy,
  type DescMessage,
  type DescMethod,
  type MessageShape,
  type MessageValidType,
} from "@app/server-api-contract";
import { ConnectionService } from "@app/server-api-contract/gen/kent/api/connection/connection_pb";
import {
  openSocket,
  requestSessionAttachment,
  sendSocketDescriptorRequest,
  runSocketDescriptorSubscription,
  setupSocket,
  requireSessionAttachment,
  type SessionAttachmentAttempt,
} from "./rpcSocket";
import { TerminalSubscriptionError } from "./subscriptionErrors";
import { requireProjectAttachment } from "./chatAttachment";
import type {
  RpcCallOptions,
  DescriptorSubscriptionInput,
  AttachedProjectDescriptorCall,
  RpcDedicatedCallOptions,
  RpcSubscription,
  RpcTransport,
  ProjectAttachment,
  SessionAttachmentResult,
  SessionAttachmentTarget,
} from "./transport";

const socketOpenTimeoutMs = 10_000;
const rpcRequestTimeoutMs = 30_000;

type PendingRequestBase = Readonly<{
  label: string;
  timeout: ReturnType<typeof setTimeout> | null;
  reject(error: Error): void;
}>;

type PendingRequest = PendingRequestBase &
  Readonly<{
    complete(response: ReturnType<typeof decodeDescriptorResponse>): void;
    phase: InvalidResponseError["phase"];
  }>;

export function createRpcTransport(
  endpoint: string,
  reportInvalidResponse: (error: unknown) => void,
  expectedRootId = "",
): RpcTransport {
  return new RpcWebSocketTransport(endpoint, reportInvalidResponse, expectedRootId);
}

class RpcWebSocketTransport implements RpcTransport {
  #endpoint: string;
  #expectedRootId: string;
  #socket: WebSocket | null = null;
  #opening: Promise<WebSocket> | null = null;
  #nextID = 1;
  #pending = new Map<string, PendingRequest>();
  #reportInvalidResponse: (error: unknown) => void;

  constructor(endpoint: string, reportInvalidResponse: (error: unknown) => void, expectedRootId: string) {
    this.#endpoint = endpoint;
    this.#reportInvalidResponse = reportInvalidResponse;
    this.#expectedRootId = expectedRootId;
  }

  async callDescriptor<Method extends DescMethod>(
    method: Method,
    request: MessageShape<Method["input"]>,
    options?: RpcDedicatedCallOptions,
  ): Promise<MessageValidType<Method["output"]>> {
    switch (unaryConnectionPolicy(method)) {
      case "multiplexed": {
        if (options?.signal !== undefined) {
          throw new TransportError("AbortSignal requires a dedicated operation descriptor.");
        }
        const socket = await this.#open();
        return this.#sendDescriptor(socket, method, request, options);
      }
      case "dedicated":
        return this.#withDedicatedSocket(options, async (socket, requestOptions) =>
          sendSocketDescriptorRequest(socket, method, request, requestOptions),
        );
    }
  }

  async callDescriptorAttachedProject<Method extends DescMethod>(
    input: AttachedProjectDescriptorCall<Method>,
    options?: RpcDedicatedCallOptions,
  ): Promise<Readonly<{ result: MessageValidType<Method["output"]>; attachment: ProjectAttachment }>> {
    const { projectID, selector, method, createRequest } = input;
    return this.#withDedicatedSocket(
      options,
      async (socket, requestOptions, attachment) => {
        const validatedAttachment = requireProjectAttachment(attachment, { projectID, workspace: selector });
        return {
          result: await sendSocketDescriptorRequest(
            socket,
            method,
            createRequest(validatedAttachment),
            requestOptions,
          ),
          attachment: validatedAttachment,
        };
      },
      { projectID, workspace: selector },
    );
  }

  async callDescriptorAttachedSession<Method extends DescMethod>(
    target: SessionAttachmentTarget,
    method: Method,
    request: MessageShape<Method["input"]>,
    options?: RpcDedicatedCallOptions,
  ): Promise<MessageValidType<Method["output"]>> {
    return this.#withDedicatedSessionSocket(target, options, async (socket, requestOptions, attempt) => {
      requireSessionAttachment(attempt);
      return sendSocketDescriptorRequest(socket, method, request, requestOptions);
    });
  }

  async attachSession(target: SessionAttachmentTarget): Promise<SessionAttachmentResult> {
    return this.#withDedicatedSessionSocket(target, undefined, async (_socket, _requestOptions, attempt) => {
      if (attempt.kind === "attached") {
        return {
          kind: "attached",
          attachment: attempt.attachment,
          projectID: attempt.projectID,
        };
      }
      if (
        classifyResultFailure(ConnectionService.method.attachSession.output, attempt.failure).kind ===
        "generic"
      ) {
        throw attempt.error;
      }
      switch (attempt.failure.detail.case) {
        case "sessionNotFound":
        case "projectNotFound":
        case "workspaceNotRegistered":
        case "projectUnavailable":
          return { kind: "unavailable" };
        case "internalFailure":
        case "serverNotReady":
        case undefined:
          throw attempt.error;
      }
    });
  }

  async #withDedicatedSessionSocket<Result>(
    target: SessionAttachmentTarget,
    options: RpcDedicatedCallOptions | undefined,
    run: (
      socket: WebSocket,
      requestOptions: Readonly<{ timeoutMilliseconds: number | null; signal?: AbortSignal }>,
      attempt: SessionAttachmentAttempt,
    ) => Promise<Result>,
  ): Promise<Result> {
    return this.#withDedicatedSocket(options, async (socket, requestOptions) => {
      const attempt = await requestSessionAttachment(
        socket,
        target,
        sessionAttachmentRequestOptions(options?.signal),
      );
      return run(socket, requestOptions, attempt);
    });
  }

  async #withDedicatedSocket<Result>(
    options: RpcDedicatedCallOptions | undefined,
    run: (
      socket: WebSocket,
      requestOptions: Readonly<{ timeoutMilliseconds: number | null; signal?: AbortSignal }>,
      attachment: Awaited<ReturnType<typeof setupSocket>>,
    ) => Promise<Result>,
    attachmentTarget?: Readonly<{
      projectID: string;
      workspace: Readonly<{ workspaceID: string } | { workspaceRoot: string }>;
    }>,
  ): Promise<Result> {
    const socket = await openSocket(this.#endpoint, socketOpenTimeoutMs, options?.signal);
    try {
      const setupAttachment = await setupSocket(
        socket,
        socketSetupOptions(this.#expectedRootId, options, attachmentTarget),
      );
      const timeoutMs = options?.timeoutMs === undefined ? rpcRequestTimeoutMs : options.timeoutMs;
      const requestOptions =
        options?.signal === undefined
          ? { timeoutMilliseconds: timeoutMs }
          : { timeoutMilliseconds: timeoutMs, signal: options.signal };
      return await run(socket, requestOptions, setupAttachment);
    } finally {
      socket.close();
    }
  }

  subscribeDescriptor<
    Method extends DescMethod,
    EventDescriptor extends DescMessage,
    CompletionDescriptor extends DescMessage,
  >(input: DescriptorSubscriptionInput<Method, EventDescriptor, CompletionDescriptor>): RpcSubscription {
    const controller = new AbortController();
    const { handler } = input;
    void this.#openSubscription(
      async (socket) =>
        runSocketDescriptorSubscription({
          socket,
          ...input,
          signal: controller.signal,
        }),
      handler.onError,
      controller.signal,
      input.attachment,
    );
    return {
      close: () => {
        controller.abort();
      },
    };
  }

  async #open(): Promise<WebSocket> {
    if (this.#socket?.readyState === WebSocket.OPEN) {
      return this.#socket;
    }
    if (this.#opening !== null) {
      return this.#opening;
    }
    this.#opening = this.#connectControl();
    try {
      return await this.#opening;
    } finally {
      this.#opening = null;
    }
  }

  async #connectControl(): Promise<WebSocket> {
    const socket = await openSocket(this.#endpoint, socketOpenTimeoutMs);
    socket.addEventListener("message", (event) => {
      this.#handleControlMessage(event);
    });
    socket.addEventListener("close", () => {
      this.#handleControlClose();
    });
    socket.addEventListener("error", () => {
      this.#handleControlError();
    });
    try {
      await setupSocket(socket, {
        timeoutMilliseconds: rpcRequestTimeoutMs,
        expectedRootId: this.#expectedRootId,
      });
    } catch (error) {
      socket.close();
      throw error;
    }
    this.#socket = socket;
    return socket;
  }

  async #sendDescriptor<Method extends DescMethod>(
    socket: WebSocket,
    method: Method,
    request: MessageShape<Method["input"]>,
    options?: RpcCallOptions,
  ): Promise<MessageValidType<Method["output"]>> {
    if (socket.readyState !== WebSocket.OPEN) {
      throw new TransportError("WebSocket is not open.");
    }
    const id = `gui-${this.#nextID.toString()}`;
    this.#nextID += 1;
    const { operation, bytes } = encodeDescriptorCall(method, request, id);
    return new Promise<MessageValidType<Method["output"]>>((resolve, reject) => {
      const timeoutMs = options?.timeoutMs === undefined ? rpcRequestTimeoutMs : options.timeoutMs;
      const timeout =
        timeoutMs === null
          ? null
          : setTimeout(() => {
              if (!this.#pending.delete(id)) {
                return;
              }
              reject(new RequestTransportError("reply_deadline", `${operation} request timed out.`));
            }, timeoutMs);
      this.#pending.set(id, {
        label: operation,
        timeout,
        phase: descriptorResponsePhase(method),
        complete: (response) => {
          resolve(completeDescriptorResponse(method, id, response));
        },
        reject,
      });
      try {
        socket.send(binaryFramePayload(bytes));
      } catch (error) {
        if (timeout !== null) {
          clearTimeout(timeout);
        }
        this.#pending.delete(id);
        reject(error instanceof Error ? error : new TransportError(`${operation} request failed to send.`));
      }
    });
  }

  #handleControlMessage(event: MessageEvent<unknown>): void {
    const bytes = binaryFrameBytes(event.data);
    if (bytes === undefined) {
      return;
    }
    this.#handleBinaryControlMessage(bytes);
  }

  #handleBinaryControlMessage(bytes: Uint8Array): void {
    try {
      const response = decodeDescriptorResponse(bytes);
      const pending = this.#pending.get(response.correlation);
      if (pending === undefined) {
        return;
      }
      try {
        pending.complete(response);
        this.#takePending(response.correlation);
      } catch (error) {
        this.#takePending(response.correlation);
        pending.reject(
          error instanceof Error ? error : new TransportError("Binary response completion failed."),
        );
      }
    } catch (error) {
      this.#reportInvalidResponse(error);
      const received = decodeEnvelopeCorrelation(bytes);
      if (received === undefined) {
        return;
      }
      const pending = this.#takePending(received.correlation);
      if (pending === undefined) return;
      pending.reject(
        received.frame === "call"
          ? error instanceof Error
            ? error
            : new TransportError("Binary response decoding failed.")
          : new InvalidResponseError(pending.phase, `${pending.label} response envelope was invalid.`, {
              cause: error,
            }),
      );
    }
  }

  #takePending(id: string): PendingRequest | undefined {
    const pending = this.#pending.get(id);
    if (pending === undefined) {
      return undefined;
    }
    this.#pending.delete(id);
    if (pending.timeout !== null) {
      clearTimeout(pending.timeout);
    }
    return pending;
  }

  #handleControlClose(): void {
    this.#socket = null;
    this.#rejectAll(new TransportError("Kent service connection closed."));
  }

  #handleControlError(): void {
    this.#socket = null;
    this.#rejectAll(new TransportError("Kent service connection failed."));
  }

  #rejectAll(error: Error): void {
    const pending = [...this.#pending.values()];
    this.#pending.clear();
    for (const request of pending) {
      if (request.timeout !== null) {
        clearTimeout(request.timeout);
      }
      request.reject(error);
    }
  }

  async #openSubscription(
    run: (socket: WebSocket) => Promise<void>,
    onError: (error: Error) => void,
    signal: AbortSignal,
    attachmentTarget?: DescriptorSubscriptionInput<DescMethod, DescMessage, DescMessage>["attachment"],
  ): Promise<void> {
    try {
      await this.#withSubscriptionSocket(signal, run, attachmentTarget);
    } catch (error) {
      if (abortSignalWasRequested(signal) || error instanceof TerminalSubscriptionError) {
        return;
      }
      onError(error instanceof Error ? error : new TransportError("Subscription failed."));
    }
  }

  async #withSubscriptionSocket(
    signal: AbortSignal,
    run: (socket: WebSocket) => Promise<void>,
    attachmentTarget?: DescriptorSubscriptionInput<DescMethod, DescMessage, DescMessage>["attachment"],
  ): Promise<void> {
    const socket = await openSocket(this.#endpoint, socketOpenTimeoutMs, signal);
    const abort = () => {
      socket.close();
    };
    signal.addEventListener("abort", abort, { once: true });
    try {
      const attachment = await setupSocket(
        socket,
        socketSetupOptions(
          this.#expectedRootId,
          { signal },
          attachmentTarget === undefined || "sessionID" in attachmentTarget ? undefined : attachmentTarget,
        ),
      );
      if (attachmentTarget !== undefined && "sessionID" in attachmentTarget) {
        const attempt = await requestSessionAttachment(
          socket,
          attachmentTarget,
          sessionAttachmentRequestOptions(signal),
        );
        requireSessionAttachment(attempt);
      } else if (attachmentTarget !== undefined) {
        requireProjectAttachment(attachment, attachmentTarget);
      }
      await run(socket);
    } finally {
      signal.removeEventListener("abort", abort);
      socket.close();
    }
  }
}

function abortSignalWasRequested(signal: AbortSignal): boolean {
  return signal.aborted;
}

function sessionAttachmentRequestOptions(
  signal: AbortSignal | undefined,
): Readonly<{ timeoutMilliseconds: number; signal?: AbortSignal }> {
  return signal === undefined
    ? { timeoutMilliseconds: rpcRequestTimeoutMs }
    : { timeoutMilliseconds: rpcRequestTimeoutMs, signal };
}

function socketSetupOptions(
  expectedRootId: string,
  options: RpcDedicatedCallOptions | undefined,
  attachmentTarget:
    | Readonly<{
        projectID: string;
        workspace: Readonly<{ workspaceID: string } | { workspaceRoot: string }>;
      }>
    | undefined,
): Parameters<typeof setupSocket>[1] {
  const result: {
    timeoutMilliseconds: number;
    expectedRootId: string;
    signal?: AbortSignal;
    projectSelector?: Readonly<{
      projectID: string;
      workspace: Readonly<{ workspaceID: string } | { workspaceRoot: string }>;
    }>;
  } = {
    timeoutMilliseconds: rpcRequestTimeoutMs,
    expectedRootId,
  };
  if (options?.signal !== undefined) {
    result.signal = options.signal;
  }
  if (attachmentTarget !== undefined) {
    result.projectSelector = {
      projectID: attachmentTarget.projectID,
      workspace: attachmentTarget.workspace,
    };
  }
  return result;
}
