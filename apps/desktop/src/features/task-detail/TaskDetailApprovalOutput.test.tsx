import { expect, it, vi } from "bun:test";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { create } from "@app/server-api-contract";
import {
  ApprovalChoiceAvailability,
  AttentionItemSchema,
  TaskAttentionListSuccessSchema,
} from "@app/server-api-contract/gen/kent/api/workflow_task/attention_pb";

import { appI18n } from "@/i18n";
import { createBrowserNativeBridge } from "@/test-support/native-bridge";
import { mountTaskDetailSurface, questionAttention, taskDetailResponse } from "@/test-support/task-detail";

it("copies the selected Parameter's original value including Markdown syntax and whitespace", async () => {
  const value = "  **Changes**\n\n- Review [the report](https://example.com)\n";
  const copy = vi.fn(async () => undefined);
  const bridge = createBrowserNativeBridge();
  const surface = mountTaskDetailSurface(taskDetailResponse, {
    attention: create(TaskAttentionListSuccessSchema, {
      items: [
        create(AttentionItemSchema, {
          projectId: questionAttention.projectId,
          workflowId: questionAttention.workflowId,
          taskId: questionAttention.taskId,
          taskShortId: questionAttention.taskShortId,
          taskTitle: questionAttention.taskTitle,
          occurredAt: questionAttention.occurredAt,
          id: "attention-approval",
          detail: {
            case: "approval",
            value: {
              approvalId: "approval-1",
              approvalSnapshot: {
                sourceNodeDisplayName: "Review",
                targets: [{ displayName: "Merge" }],
                choiceAvailability: ApprovalChoiceAvailability.AVAILABLE,
                outputValues: [{ name: "summary", value }],
              },
            },
          },
        }),
      ],
    }),
    nativeBridge: {
      ...bridge,
      capabilities: {
        ...bridge.capabilities,
        clipboard: { ...bridge.capabilities.clipboard, writeText: true },
      },
      clipboard: { ...bridge.clipboard, writeText: copy },
    },
  });
  try {
    const approval = await screen.findByLabelText(appI18n.t("task.approval"));
    const button = within(approval).getByRole("button", { name: appI18n.t("task.copyOutputValue") });
    await userEvent.click(button);
    await waitFor(() => expect(copy).toHaveBeenCalledWith(value));
  } finally {
    surface.unmountTaskDetail();
  }
});
