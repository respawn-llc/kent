import { beforeAll, describe, expect, it } from "bun:test";

import type { AttentionNotification } from "@/api";
import { appI18n, initializeI18n } from "@/i18n";
import {
  advancesAttentionNotificationRevision,
  attentionDelivery,
  attentionNotificationIDKey,
  attentionToastID,
  taskDetailInitialFocus,
  notificationBody,
  notificationTitle,
} from "./attentionNotificationSurfaces";

const taskTarget = {
  kind: "workflow_task",
  workflowID: "workflow-1",
  taskID: "00000000-0000-4000-8000-000000000001",
  taskShortID: "KENT-859",
  taskTitle: "Review workspace",
  focus: { kind: "question", askIDs: ["ask-1"] },
} as const;
const base = {
  occurredAt: "2026-12-26T15:00:00Z",
  revision: 1,
  approval: null,
  question: null,
  interruptedCurrentNode: null,
  workflowApproval: null,
  target: taskTarget,
} satisfies Partial<AttentionNotification>;

describe("attention notification surfaces", () => {
  beforeAll(initializeI18n);

  it("applies only the first or a newer revision for one notification ID", () => {
    expect(advancesAttentionNotificationRevision(undefined, 1)).toBe(true);
    expect(advancesAttentionNotificationRevision(1, 1)).toBe(false);
    expect(advancesAttentionNotificationRevision(2, 1)).toBe(false);
    expect(advancesAttentionNotificationRevision(1, 2)).toBe(true);
  });

  it("keeps Automatic focus-dependent while Native and In-app stay fixed", () => {
    expect(attentionDelivery("automatic", true, true)).toBe("inApp");
    expect(attentionDelivery("automatic", false, true)).toBe("native");
    expect(attentionDelivery("automatic", false, false)).toBe("inApp");
    expect(attentionDelivery("native", true, true)).toBe("native");
    expect(attentionDelivery("native", false, true)).toBe("native");
    expect(attentionDelivery("native", false, false)).toBe("inApp");
    expect(attentionDelivery("inApp", true, true)).toBe("inApp");
    expect(attentionDelivery("inApp", false, true)).toBe("inApp");
    expect(attentionDelivery("inApp", false, false)).toBe("inApp");
  });

  it("keeps notification identity distinct for each kind and UUID", () => {
    const question = attentionNotificationIDKey({ kind: "question", uuid: "shared" });
    const approval = attentionNotificationIDKey({ kind: "approval", uuid: "shared" });
    const otherQuestion = attentionNotificationIDKey({ kind: "question", uuid: "other" });

    expect(question).not.toBe(approval);
    expect(question).not.toBe(otherQuestion);
    expect(attentionNotificationIDKey({ kind: "question", uuid: "shared" })).toBe(question);
    expect(attentionToastID(question)).not.toBe(question);
  });

  it("carries the whole addressed Task focus into Task Detail", () => {
    expect(taskDetailInitialFocus({ kind: "question", askIDs: ["ask-2", "ask-1"] })).toEqual({
      kind: "question",
      askIDs: ["ask-2", "ask-1"],
    });
    expect(taskDetailInitialFocus({ kind: "approval", approvalID: "approval-b" })).toEqual({
      kind: "approval",
      approvalID: "approval-b",
    });
    expect(taskDetailInitialFocus({ kind: "interrupted_current_node" })).toEqual({
      kind: "interrupted_current_node",
    });
  });

  it("titles a Task Question with the Task identity and preserves the preview", () => {
    const question = {
      ...base,
      id: { kind: "question", uuid: "question-1" },
      question: { displayCount: 2, preview: "Which review should run?" },
    } satisfies AttentionNotification;
    expect(notificationTitle(question, appI18n.t)).toBe(
      appI18n.t("app.attention.taskTitle", { shortID: taskTarget.taskShortID, title: taskTarget.taskTitle }),
    );
    expect(notificationBody(question, appI18n.t)).toBe(question.question.preview);
  });

  it("summarizes a Task file approval by file count instead of its Question preview", () => {
    const approval = {
      ...base,
      id: { kind: "question", uuid: "question-1" },
      question: { displayCount: 1, preview: "/private/path", accessFileCount: 3 },
    } satisfies AttentionNotification;
    expect(notificationBody(approval, appI18n.t)).toBe(
      appI18n.t("app.attention.filesApproval", { fileCount: 3 }),
    );
  });

  it("titles a standalone file approval with the Session short ID", () => {
    const approval = {
      ...base,
      id: { kind: "approval", uuid: "approval-1" },
      target: { kind: "session_prompt", projectID: "project-1", sessionID: "session-1", shortID: 42n },
      approval: { accessTargets: [{ requestedPath: "/outside", resolvedPath: "/outside" }] },
    } satisfies AttentionNotification;
    expect(notificationTitle(approval, appI18n.t)).toBe(approval.target.shortID.toString());
    expect(notificationBody(approval, appI18n.t)).toBe(appI18n.t("app.attention.fileApproval"));
  });

  it("summarizes a transition using the first target and the number of additional targets", () => {
    const target = { ...taskTarget, focus: { kind: "approval", approvalID: "approval-1" } } as const;
    const approval = {
      ...base,
      id: { kind: "workflow_approval", uuid: "approval-1" },
      target,
      workflowApproval: { sourceNodeName: "Planning", targetNodeNames: ["Implementation"] },
    } satisfies AttentionNotification;
    expect(notificationBody(approval, appI18n.t)).toBe(
      appI18n.t("app.attention.transitionApproval", { source: "Planning", target: "Implementation" }),
    );
    expect(
      notificationBody(
        {
          ...approval,
          workflowApproval: {
            sourceNodeName: "Implementation",
            targetNodeNames: ["Code Review", "QA", "Docs"],
          },
        },
        appI18n.t,
      ),
    ).toBe(
      appI18n.t("app.attention.parallelApproval", {
        source: "Implementation",
        target: "Code Review",
        remaining: 2,
      }),
    );
    expect(
      notificationBody(
        { ...approval, workflowApproval: { sourceNodeName: "Planning", targetNodeNames: [] } },
        appI18n.t,
      ),
    ).toBe(appI18n.t("app.attention.transitionUnavailable", { source: "Planning" }));
  });

  it("summarizes a Task interruption using its short ID", () => {
    const interruption = {
      ...base,
      id: { kind: "interrupted_current_node", uuid: "node-1" },
      target: { ...taskTarget, focus: { kind: "interrupted_current_node" } },
      interruptedCurrentNode: { message: "diagnostic" },
    } satisfies AttentionNotification;
    expect(notificationBody(interruption, appI18n.t)).toBe(
      appI18n.t("app.attention.taskInterrupted", { shortID: taskTarget.taskShortID }),
    );
  });
});
