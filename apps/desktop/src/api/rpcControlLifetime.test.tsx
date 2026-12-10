import { expect, it, vi } from "bun:test";
import { create } from "@app/server-api-contract";
import { AttentionReadService } from "@app/server-api-contract/gen/kent/api/workflow_task/attention_pb";
import {
  installMockWebSocket,
  MockWebSocket,
  mockRpcWebSockets,
  replyAttentionCount,
  setupMockSocket,
} from "@/test-support/api";
import { createRpcTransport } from "./rpc";

it("rejects untimed calls on a closing control socket without rejecting its replacement's calls", async () => {
  const restore = installMockWebSocket();
  const transport = createRpcTransport("ws://127.0.0.1:53082/rpc", vi.fn());
  const method = AttentionReadService.method.countTasks;
  try {
    const retiredCall = transport.callDescriptor(method, create(method.input), { timeoutMs: null });
    const retiredResult = retiredCall.catch((error: unknown) => error);
    const retired = mockRpcWebSockets[0];
    if (retired === undefined) throw new Error("Retired socket missing");
    await setupMockSocket(retired);
    retired.readyState = MockWebSocket.CLOSING;
    const currentCall = transport.callDescriptor(method, create(method.input));
    const current = mockRpcWebSockets[1];
    if (current === undefined) throw new Error("Replacement socket missing");
    await setupMockSocket(current);
    retired.close();
    expect(await retiredResult).toBeInstanceOf(Error);
    replyAttentionCount(current, 1, 2);
    expect(await currentCall).toMatchObject({ outcome: { case: "success", value: { taskCount: 2 } } });
  } finally {
    for (const socket of mockRpcWebSockets) socket.close();
    restore();
  }
});
