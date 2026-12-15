import { create } from "@app/server-api-contract";
import * as pb from "@app/server-api-contract/gen/kent/api/workflow_task/attention_pb";
import type { FakeRpcTransport } from "./index";

const service = pb.AttentionNotificationService.method;
export function attentionSubscriptionRoute() {
  return {
    subscriptionDescriptor: service.subscribe,
    startResult: create(pb.AttentionNotificationStartResultSchema, {
      outcome: { case: "success", value: {} },
    }),
  };
}

export function emitAttentionPending(
  transport: FakeRpcTransport,
  notification: pb.AttentionNotification,
  sequence = 1n,
): void {
  transport.emitDescriptor(
    service.subscribe,
    service.event,
    create(pb.AttentionNotificationEventSchema, {
      sequence,
      type: pb.AttentionNotificationEventType.ATTENTION_NOTIFICATION_EVENT_PENDING,
      payload: { case: "pending", value: notification },
    }),
  );
}

export function emitAttentionResolved(
  transport: FakeRpcTransport,
  id: pb.AttentionNotificationID,
  sequence = 1n,
): void {
  transport.emitDescriptor(
    service.subscribe,
    service.event,
    create(pb.AttentionNotificationEventSchema, {
      sequence,
      type: pb.AttentionNotificationEventType.ATTENTION_NOTIFICATION_EVENT_RESOLVED,
      payload: {
        case: "resolved",
        value: { id, kind: id.kind, occurredAt: { seconds: 1_789_578_000n, nanos: 0 } },
      },
    }),
  );
}

export function emitSessionTurnEnd(
  transport: FakeRpcTransport,
  value: Readonly<{
    projectID: string;
    sessionID: string;
    sessionName: string;
    sequence?: bigint;
    shortID?: bigint;
    assistantContent?: string;
  }>,
): void {
  transport.emitDescriptor(
    service.subscribe,
    service.event,
    create(pb.AttentionNotificationEventSchema, {
      sequence: value.sequence ?? 1n,
      type: pb.AttentionNotificationEventType.ATTENTION_NOTIFICATION_EVENT_SESSION_TURN_END,
      payload: {
        case: "sessionTurnEnd",
        value: {
          projectId: value.projectID,
          sessionId: value.sessionID,
          shortId: value.shortID ?? 1n,
          sessionName: value.sessionName,
          assistantContent: value.assistantContent ?? "Completed work",
          completedAt: { seconds: 1_789_578_000n, nanos: 0 },
        },
      },
    }),
  );
}

export function questionAttentionID(uuid: string): pb.AttentionNotificationID {
  return create(pb.AttentionNotificationIDSchema, {
    kind: pb.AttentionNotificationKind.QUESTION,
    uuid,
  });
}

export function sessionQuestionNotification(
  value: Readonly<{
    uuid: string;
    projectID: string;
    sessionID: string;
    revision: bigint;
  }>,
): pb.AttentionNotification {
  return questionNotification({
    uuid: value.uuid,
    target: sessionAttentionTarget(value.projectID, value.sessionID),
    revision: value.revision,
    askIDs: [value.uuid],
    preview: "Preview",
  });
}

export function workflowTaskQuestionNotification(
  value: Readonly<{
    uuid: string;
    projectID: string;
    workflowID: string;
    taskID: string;
    taskShortID: string;
    taskTitle: string;
    sessionID: string;
    currentNodeID: string;
    revision: bigint;
    askIDs?: readonly string[];
  }>,
): pb.AttentionNotification {
  const askIDs = value.askIDs ?? ["ask-1"];
  return questionNotification({
    uuid: value.uuid,
    target: taskAttentionTarget(
      value,
      create(pb.AttentionNotificationTaskFocusSchema, {
        kind: pb.AttentionNotificationFocusKind.ATTENTION_NOTIFICATION_FOCUS_QUESTION,
        focus: { case: "question", value: { askIds: [...askIDs] } },
      }),
    ),
    revision: value.revision,
    askIDs,
    preview: "Preview",
  });
}

export function sessionApprovalNotification(
  value: Readonly<{
    uuid: string;
    projectID: string;
    sessionID: string;
    revision: bigint;
  }>,
): pb.AttentionNotification {
  return create(pb.AttentionNotificationSchema, {
    id: { kind: pb.AttentionNotificationKind.APPROVAL, uuid: value.uuid },
    kind: pb.AttentionNotificationKind.APPROVAL,
    revision: value.revision,
    occurredAt: { seconds: 1_789_578_000n, nanos: 0 },
    target: sessionAttentionTarget(value.projectID, value.sessionID),
    state: {
      case: "approval",
      value: { accessTargets: [{ requestedPath: "/tmp/a", resolvedPath: "/tmp/a" }] },
    },
  });
}

export function workflowTaskApprovalNotification(
  value: Readonly<{
    uuid: string;
    approvalID: string;
    projectID: string;
    workflowID: string;
    taskID: string;
    taskShortID: string;
    taskTitle: string;
    sessionID: string;
    currentNodeID: string;
    revision: bigint;
  }>,
): pb.AttentionNotification {
  return create(pb.AttentionNotificationSchema, {
    id: { kind: pb.AttentionNotificationKind.WORKFLOW_APPROVAL, uuid: value.uuid },
    kind: pb.AttentionNotificationKind.WORKFLOW_APPROVAL,
    revision: value.revision,
    occurredAt: { seconds: 1_789_578_000n, nanos: 0 },
    target: taskAttentionTarget(
      value,
      create(pb.AttentionNotificationTaskFocusSchema, {
        kind: pb.AttentionNotificationFocusKind.ATTENTION_NOTIFICATION_FOCUS_APPROVAL,
        focus: { case: "approval", value: { approvalId: value.approvalID } },
      }),
    ),
    state: {
      case: "workflowApproval",
      value: { approvalId: value.approvalID },
    },
  });
}

export function workflowTaskInterruptedNotification(
  value: Readonly<{
    uuid: string;
    reason: string;
    projectID: string;
    workflowID: string;
    taskID: string;
    taskShortID: string;
    taskTitle: string;
    sessionID: string;
    currentNodeID: string;
    currentNodeBranchKey?: string;
    revision: bigint;
  }>,
): pb.AttentionNotification {
  return create(pb.AttentionNotificationSchema, {
    id: { kind: pb.AttentionNotificationKind.INTERRUPTED_CURRENT_NODE, uuid: value.uuid },
    kind: pb.AttentionNotificationKind.INTERRUPTED_CURRENT_NODE,
    revision: value.revision,
    occurredAt: { seconds: 1_789_578_000n, nanos: 0 },
    target: taskAttentionTarget(
      value,
      create(pb.AttentionNotificationTaskFocusSchema, {
        kind: pb.AttentionNotificationFocusKind.ATTENTION_NOTIFICATION_FOCUS_INTERRUPTED_CURRENT_NODE,
        focus: { case: "interruptedCurrentNode", value: {} },
      }),
    ),
    state: {
      case: "interruptedCurrentNode",
      value: { reason: value.reason },
    },
  });
}

function questionNotification(
  value: Readonly<{
    uuid: string;
    target: pb.AttentionNotificationTarget;
    revision: bigint;
    askIDs: readonly string[];
    preview?: string;
  }>,
): pb.AttentionNotification {
  return create(pb.AttentionNotificationSchema, {
    id: questionAttentionID(value.uuid),
    kind: pb.AttentionNotificationKind.QUESTION,
    revision: value.revision,
    occurredAt: { seconds: 1_789_578_000n, nanos: 0 },
    target: value.target,
    state: {
      case: "question",
      value: {
        preparedAskIds: [...value.askIDs],
        materializedAskIds: [...value.askIDs],
        currentUnresolvedAskIds: [...value.askIDs],
        displayCount: value.askIDs.length,
        materializedCount: value.askIDs.length,
        ...(value.preview === undefined ? {} : { preview: value.preview }),
      },
    },
  });
}

export function sessionAttentionTarget(projectID: string, sessionID: string): pb.AttentionNotificationTarget {
  return create(pb.AttentionNotificationTargetSchema, {
    kind: pb.AttentionNotificationTargetKind.ATTENTION_NOTIFICATION_TARGET_SESSION_PROMPT,
    target: { case: "sessionPrompt", value: { projectId: projectID, sessionId: sessionID } },
  });
}

export function taskAttentionTarget(
  value: Readonly<{
    projectID: string;
    workflowID: string;
    taskID: string;
    taskShortID: string;
    taskTitle: string;
    sessionID: string;
    currentNodeID: string;
    currentNodeBranchKey?: string;
  }>,
  focus: pb.AttentionNotificationTaskFocus,
): pb.AttentionNotificationTarget {
  return create(pb.AttentionNotificationTargetSchema, {
    kind: pb.AttentionNotificationTargetKind.ATTENTION_NOTIFICATION_TARGET_WORKFLOW_TASK,
    target: {
      case: "workflowTask",
      value: {
        projectId: value.projectID,
        workflowId: value.workflowID,
        taskId: value.taskID,
        taskShortId: value.taskShortID,
        taskTitle: value.taskTitle,
        sessionId: value.sessionID,
        currentNodeId: value.currentNodeID,
        ...(value.currentNodeBranchKey === undefined
          ? {}
          : { currentNodeBranchKey: value.currentNodeBranchKey }),
        focus,
      },
    },
  });
}

export function emitQuestionBatchRevision(transport: FakeRpcTransport, revision: number): void {
  emitAttentionPending(
    transport,
    questionNotification({
      uuid: "batch-1",
      revision: BigInt(revision),
      target: sessionAttentionTarget("project-1", "11111111-1111-4111-8111-111111111111"),
      askIDs: ["ask-1"],
    }),
    BigInt(revision),
  );
}
