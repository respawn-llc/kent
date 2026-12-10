import { create } from "@app/server-api-contract";
import {
  AttentionReadService,
  ApprovalChoiceAvailability,
  type AttentionItemValid as GeneratedAttentionItem,
  type InterruptedCurrentNodeDetails,
} from "@app/server-api-contract/gen/kent/api/workflow_task/attention_pb";
import type { ObservationQuestionValid } from "@app/server-api-contract/gen/kent/api/prompt/prompt_pb";
import { timestampMillis } from "./clientTime";
import { taskCurrentNode } from "./clientTaskProjection";
import { ContractError } from "./errors";
import { approvalPrompt, questionPrompt } from "./promptPresentation";
import { requireUnarySuccess } from "./protobufRpc";
import { taskUnavailableTargetCause, workflowExecutionTargetMode } from "./workflowProtoValues";
import type { AttentionItem } from "./attention";
import type { AttentionPage, TaskAttention } from "./models";
import type { PendingPrompt } from "./promptModels";
import type { RpcTransport } from "./transport";
import { requireTaskBoundItems } from "./clientParse";

export async function listAttention(
  transport: RpcTransport,
  pageToken: string | null,
): Promise<AttentionPage> {
  const method = AttentionReadService.method.list;
  const response = requireUnarySuccess(
    method,
    await transport.callDescriptor(
      method,
      create(method.input, {
        pageSize: 40,
        pageToken: pageToken ?? undefined,
      }),
    ),
  );
  return {
    items: response.items.map(attentionItem),
    nextPageToken: response.nextPageToken ?? null,
  };
}

export async function countAttentionTasks(transport: RpcTransport): Promise<number> {
  const method = AttentionReadService.method.countTasks;
  // Scheduled reads must not accumulate behind one handshake and dispatch in a burst.
  const response = requireUnarySuccess(
    method,
    await transport.callDescriptor(method, create(method.input), { controlOpening: "rejectConcurrent" }),
  );
  return response.taskCount;
}

export async function listTaskAttention(transport: RpcTransport, taskId: string): Promise<TaskAttention> {
  const method = AttentionReadService.method.listTask;
  const response = requireUnarySuccess(
    method,
    await transport.callDescriptor(method, create(method.input, { taskId })),
  );
  const items = response.items.map(attentionItem);
  requireTaskBoundItems(taskId, items);
  return { items };
}

export function attentionItem(value: GeneratedAttentionItem): AttentionItem {
  const base = {
    id: value.id,
    projectID: value.projectId,
    workflowID: value.workflowId,
    taskID: value.taskId,
    taskShortID: value.taskShortId,
    taskTitle: value.taskTitle,
    occurredAt: timestampMillis(value.occurredAt),
  };
  switch (value.detail.case) {
    case "question": {
      const detail = value.detail.value;
      const question = attentionQuestion(detail.question);
      return {
        ...base,
        kind: "question" as const,
        currentNode: taskCurrentNode(detail.currentNode),
        sessionName: detail.sessionName ?? null,
        question,
      };
    }
    case "approval": {
      const detail = value.detail.value;
      const snapshot = detail.approvalSnapshot;
      return {
        ...base,
        kind: "approval",
        approvalID: detail.approvalId,
        message: detail.message ?? null,
        approvalSnapshot: {
          sourceNodeName: snapshot.sourceNodeDisplayName,
          targets: snapshot.targets.map((target) => ({ displayName: target.displayName })),
          commentary: snapshot.commentary ?? "",
          outputValues: Object.fromEntries(
            snapshot.outputValues.map((output) => [output.name, output.value]),
          ),
          choiceAvailability: approvalChoiceAvailability(snapshot.choiceAvailability),
        },
      };
    }
    case "interruptedCurrentNode": {
      const detail = value.detail.value;
      return {
        ...base,
        kind: "interrupted_current_node",
        message: detail.message ?? null,
        currentNode: taskCurrentNode(detail.currentNode),
        sessionID: detail.sessionId ?? null,
        detailJSON: detail.details === undefined ? null : interruptionDiagnosticJSON(detail.details),
      };
    }
    case undefined:
      throw new ContractError("Attention item has no detail.");
  }
}

function approvalChoiceAvailability(value: ApprovalChoiceAvailability): "available" | "unavailable" {
  switch (value) {
    case ApprovalChoiceAvailability.AVAILABLE:
      return "available";
    case ApprovalChoiceAvailability.UNAVAILABLE:
      return "unavailable";
    case ApprovalChoiceAvailability.UNSPECIFIED:
    default:
      throw new ContractError("Unknown Approval choice availability");
  }
}

function attentionQuestion(question: ObservationQuestionValid): PendingPrompt {
  switch (question.question.case) {
    case "ask":
      return questionPrompt(question.question.value);
    case "approval":
      return approvalPrompt(question.question.value);
    case undefined:
      throw new ContractError("Attention question has no prompt.");
  }
}

export function interruptionDiagnosticJSON(value: InterruptedCurrentNodeDetails): string {
  const base = {
    Code: value.code,
    Fields: Object.fromEntries(value.fields.map((field) => [field.name, field.value])),
  };
  switch (value.detail.case) {
    case "generic":
      return JSON.stringify(base);
    case "configuredExecutionTargetUnavailable": {
      const detail = value.detail.value;
      return JSON.stringify({
        ...base,
        configured_execution_target_unavailable: {
          mode: workflowExecutionTargetMode.decode(detail.mode),
          requested_ref: detail.requestedRef,
          cause: taskUnavailableTargetCause.decode(detail.cause),
        },
      });
    }
    case "originalExecutionTargetUnavailable":
      return JSON.stringify({
        ...base,
        original_execution_target_unavailable: { cause: value.detail.value.cause },
      });
    case undefined:
      throw new ContractError("Interruption has no detail.");
  }
}
