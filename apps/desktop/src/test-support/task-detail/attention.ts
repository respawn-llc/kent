import { create } from "@app/server-api-contract";
import * as taskAttention from "@app/server-api-contract/gen/kent/api/workflow_task/attention_pb";

export const attentionBase = {
  projectId: "project-1",
  workflowId: "11111111-1111-4111-8111-111111111111",
  taskId: "00000000-0000-4000-8000-000000000001",
  taskShortId: "T-1",
  taskTitle: "Resolve blocker",
  occurredAt: { seconds: 0n, nanos: 1_000_000 },
};

export const questionAttention = create(taskAttention.AttentionItemSchema, {
  ...attentionBase,
  id: "attention-question",
  detail: {
    case: "question",
    value: {
      currentNode: { nodeId: "node-1" },
      sessionName: "Session one",
      question: {
        question: {
          case: "ask",
          value: {
            sessionId: "33333333-3333-4333-8333-333333333333",
            stepId: "22222222-2222-4222-8222-222222222222",
            toolCallId: "ask-1",
            question: "Choose snack",
            createdAt: { seconds: 0n, nanos: 1_000_000 },
            recommendedOptionIndex: 1,
            suggestions: ["Trail mix", "Dark chocolate"],
          },
        },
      },
    },
  },
});

export function taskApprovalPage(output: Readonly<{ name: string; value: string }>) {
  return create(taskAttention.TaskAttentionListSuccessSchema, {
    items: [
      {
        ...attentionBase,
        id: "attention-approval",
        detail: {
          case: "approval",
          value: {
            approvalId: "approval-1",
            approvalSnapshot: {
              sourceNodeDisplayName: "Review",
              targets: [{ displayName: "Merge" }],
              choiceAvailability: taskAttention.ApprovalChoiceAvailability.AVAILABLE,
              outputValues: [output],
            },
          },
        },
      },
    ],
  });
}

export function taskQuestionPage(prompts: readonly (readonly [string, number])[]) {
  return create(taskAttention.TaskAttentionListSuccessSchema, {
    items: prompts.map(([askID, optionCount]) =>
      create(taskAttention.AttentionItemSchema, {
        ...attentionBase,
        id: `attention-${askID}`,
        detail: {
          case: "question",
          value: {
            currentNode: { nodeId: "node-1" },
            sessionName: "Session one",
            question: {
              question: {
                case: "ask",
                value: {
                  sessionId: "33333333-3333-4333-8333-333333333333",
                  stepId: "22222222-2222-4222-8222-222222222222",
                  toolCallId: askID,
                  question: askID,
                  createdAt: { seconds: 0n, nanos: 1_000_000 },
                  recommendedOptionIndex: 1,
                  suggestions: Array.from(
                    { length: optionCount },
                    (_, index) => `option-${String(index + 1)}`,
                  ),
                },
              },
            },
          },
        },
      }),
    ),
  });
}
