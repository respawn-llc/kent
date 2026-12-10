import { create } from "@app/server-api-contract";
import {
  ConnectionService,
  HandshakeResultSchema,
} from "@app/server-api-contract/gen/kent/api/connection/connection_pb";
import { AttentionReadService } from "@app/server-api-contract/gen/kent/api/workflow_task/attention_pb";
import { protocolVersion } from "@/api/composition";
import { binaryAck } from "./rpcFrames";
import { type MockWebSocket, waitForMockWebSocketSent } from "./mockWebSocket";

export function ackHandshake(socket: MockWebSocket): void {
  binaryAck(socket, 0, ConnectionService.method.handshake, { result: handshakeResult() });
}

export async function setupMockSocket(socket: MockWebSocket): Promise<void> {
  socket.open();
  await waitForMockWebSocketSent(socket, 1);
  ackHandshake(socket);
  await waitForMockWebSocketSent(socket, 2);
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
