import { operationName } from "@app/server-api-contract";
import { ChatService } from "@app/server-api-contract/gen/kent/api/chat/chat_pb";
import { GoalService, TurnService } from "@app/server-api-contract/gen/kent/api/runtime/runtime_pb";
import { SessionLifecycleService } from "@app/server-api-contract/gen/kent/api/session_launch/session_lifecycle_pb";
import { SessionLaunchService } from "@app/server-api-contract/gen/kent/api/session_launch/session_launch_pb";
import { TaskLifecycleService } from "@app/server-api-contract/gen/kent/api/workflow_task/lifecycle_pb";

import type { FakeRpcTransport } from "./index";

export function sessionLinkWorkStartingOperationNames(): readonly string[] {
  return [
    ChatService.method.steer,
    ChatService.method.queue,
    TurnService.method.submitUserTurn,
    SessionLaunchService.method.plan,
    GoalService.method.resume,
    TaskLifecycleService.method.start,
    TaskLifecycleService.method.resume,
    SessionLifecycleService.method.promote,
  ].map(operationName);
}

export function sessionLinkRpcOperationNames(transport: FakeRpcTransport): readonly string[] {
  return [
    ...transport.descriptorCalls.map(({ descriptor }) => operationName(descriptor)),
    ...transport.attachedProjectDescriptorCalls.map(({ descriptor }) => operationName(descriptor)),
    ...transport.attachedSessionCalls.map(({ method }) => method),
    ...transport.descriptorSubscriptionStarts.map(({ descriptor }) => operationName(descriptor)),
  ];
}
