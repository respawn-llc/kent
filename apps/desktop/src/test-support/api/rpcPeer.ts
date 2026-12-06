import { create } from "@app/server-api-contract";
import {
  ConnectionService,
  HandshakeResultSchema,
} from "@app/server-api-contract/gen/kent/api/connection/connection_pb";
import { AttentionReadService } from "@app/server-api-contract/gen/kent/api/workflow_task/attention_pb";
import { protocolVersion } from "@/api/composition";
import { z } from "zod";
import { binaryAck } from "./rpcFrames";

export class MockWebSocket extends EventTarget {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSING = 2;
  static readonly CLOSED = 3;

  readonly sent: (string | Uint8Array)[] = [];
  binaryType: BinaryType = "blob";
  readyState = MockWebSocket.CONNECTING;

  constructor(readonly url: string) {
    super();
    sockets.push(this);
  }

  send(data: string | ArrayBufferLike | Blob | ArrayBufferView): void {
    const text = z.string().safeParse(data);
    if (text.success) {
      this.sent.push(text.data);
    } else if (ArrayBuffer.isView(data)) {
      this.sent.push(new Uint8Array(data.buffer, data.byteOffset, data.byteLength).slice());
    } else if (data instanceof ArrayBuffer) {
      this.sent.push(new Uint8Array(data).slice());
    } else {
      throw new Error("Mock WebSocket does not support Blob sends.");
    }
    this.dispatchEvent(new Event("sent"));
  }

  close(): void {
    this.readyState = MockWebSocket.CLOSED;
    this.dispatchEvent(new Event("close"));
  }

  open(): void {
    this.readyState = MockWebSocket.OPEN;
    this.dispatchEvent(new Event("open"));
  }

  async setup(): Promise<void> {
    this.open();
    await waitForSent(this, 1);
    this.ackHandshake();
    await waitForSent(this, 2);
  }

  ackHandshake(): void {
    binaryAck(this, 0, ConnectionService.method.handshake, { result: handshakeResult() });
  }

  receive(data: string | ArrayBuffer): void {
    this.dispatchEvent(new MessageEvent("message", { data }));
  }
}

export const sockets: MockWebSocket[] = [];

export function installRpcPeer(): () => void {
  const original = Object.getOwnPropertyDescriptor(globalThis, "WebSocket");
  sockets.length = 0;
  Object.defineProperty(globalThis, "WebSocket", {
    configurable: true,
    value: MockWebSocket,
    writable: true,
  });
  return () => {
    if (original === undefined) Reflect.deleteProperty(globalThis, "WebSocket");
    else Object.defineProperty(globalThis, "WebSocket", original);
  };
}

export function handshakeResult(persistenceRootId?: string) {
  return create(HandshakeResultSchema, {
    outcome: {
      case: "success",
      value: {
        identity: {
          protocolVersion,
          serverId: "server-1",
          pid: 1,
          ...(persistenceRootId === undefined ? {} : { persistenceRootId }),
        },
      },
    },
  });
}

export async function waitForSent(socket: MockWebSocket, count: number): Promise<void> {
  if (socket.sent.length >= count) return;
  await new Promise<void>((resolve) => {
    const sent = () => {
      if (socket.sent.length < count) return;
      socket.removeEventListener("sent", sent);
      resolve();
    };
    socket.addEventListener("sent", sent);
    sent();
  });
}

export function replyAttentionCount(socket: MockWebSocket, index: number, taskCount: number): void {
  const method = AttentionReadService.method.countTasks;
  binaryAck(socket, index, method, {
    result: create(method.output, {
      outcome: { case: "success", value: { taskCount } },
    }),
  });
}

export function failAttentionCount(socket: MockWebSocket, index: number): void {
  const method = AttentionReadService.method.countTasks;
  binaryAck(socket, index, method, {
    result: create(method.output, {
      outcome: {
        case: "error",
        value: { code: "internal_failure", detail: { case: "internalFailure", value: {} } },
      },
    }),
  });
}
