import { fireEvent, render, screen, within } from "@testing-library/react";
import { useAtomSet } from "@effect/atom-react";
import { QueryClient } from "@tanstack/react-query";
import { beforeAll, beforeEach, expect, it, vi } from "bun:test";
import { useCallback } from "react";

import type { ApprovalAttentionItem, AttentionItem, InterruptedCurrentNodeAttentionItem } from "@/api";
import type { SessionChatTarget } from "@/app-facade";
import { appI18n, initializeI18n } from "@/i18n";
import { AttentionRow } from "./AttentionRow";
import { createHomeViewModel } from "./HomeViewModel";
import { createTestServices, TestAppProviders } from "@/test-support/app-services";
import { createTestSidebarController } from "@/test-support/sidebar";

const fixture = {
  openSessionChat: vi.fn(async () => undefined),
};

beforeAll(async () => initializeI18n());
beforeEach(() => {
  fixture.openSessionChat.mockClear();
});

function renderAttention(item: AttentionItem) {
  const openSidebar = vi.fn(createTestSidebarController().open);
  const services = createTestServices([]);
  const model = createHomeViewModel({
    services,
    client: new QueryClient(),
    push: vi.fn(),
    t: appI18n.t,
    openProject: vi.fn(async () => undefined),
  });
  function Row({ item: rowItem }: Readonly<{ item: AttentionItem }>) {
    const task = useAtomSet(model.attentionTask);
    const chat = useAtomSet(model.attentionChat);
    const onTaskDetail = useCallback(
      (selected: AttentionItem) => {
        task({ item: selected, open: openSidebar });
      },
      [task],
    );
    const onSessionChat = useCallback(
      (target: SessionChatTarget) => {
        chat({ target, open: fixture.openSessionChat });
      },
      [chat],
    );
    return <AttentionRow item={rowItem} onTaskDetail={onTaskDetail} onSessionChat={onSessionChat} />;
  }
  const renderRow = (rowItem: AttentionItem) => (
    <TestAppProviders services={services}>
      <Row item={rowItem} />
    </TestAppProviders>
  );
  const view = render(renderRow(item));
  return {
    openSidebar,
    view,
    rerender: (nextItem: AttentionItem) => {
      view.rerender(renderRow(nextItem));
    },
  };
}

it("opens Task Detail from the attention row and Chat only from its separate action", () => {
  const { openSidebar } = renderAttention(questionAttention);
  const row = screen.getByTestId("attention-row");

  expect(within(row).getAllByRole("button")).toHaveLength(2);
  fireEvent.click(screen.getByRole("button", { name: appI18n.t("task.openChat", { name: base.taskTitle }) }));
  fireEvent.click(screen.getByRole("button", { name: `${base.taskShortID} ${base.taskTitle}` }));

  expect(fixture.openSessionChat).toHaveBeenCalledWith({
    projectID: "project-1",
    sessionID: "session-1",
  });
  expect(openSidebar).toHaveBeenCalledTimes(1);
});

it("updates the preview when canonical Question copy changes", () => {
  const { rerender } = renderAttention(questionAttention);
  expect(screen.getByText("Choose")).toBeInTheDocument();

  rerender({
    ...questionAttention,
    question: { ...questionAttention.question, question: "Continue?" },
  });

  expect(screen.queryByText("Choose")).not.toBeInTheDocument();
  expect(screen.getByText("Continue?")).toBeInTheDocument();
});

it("summarizes an access approval by its file count", () => {
  const item = {
    ...questionAttention,
    question: {
      ...questionAttention.question,
      kind: "approval",
      question: null,
      approvalDecisions: ["allow_once", "deny"],
      accessTargets: [
        { requestedPath: "../outside", resolvedPath: "/outside" },
        { requestedPath: "/other", resolvedPath: "/other" },
      ],
    },
  } satisfies AttentionItem;
  const { rerender } = renderAttention(item);
  expect(screen.getByText(appI18n.t("app.attention.filesApproval", { fileCount: 2 }))).toBeInTheDocument();
  expect(screen.queryByText("/outside", { exact: false })).not.toBeInTheDocument();
  rerender({
    ...item,
    question: { ...item.question, accessTargets: item.question.accessTargets.slice(0, 1) },
  });
  expect(screen.getByText(appI18n.t("app.attention.fileApproval"))).toBeInTheDocument();
});

const base = {
  id: "attention-1",
  occurredAt: 1,
  projectID: "project-1",
  taskID: "00000000-0000-4000-8000-000000000001",
  taskShortID: "T-1",
  taskTitle: "Resolve blocker",
  workflowID: "workflow-1",
} as const;

const currentNode = {
  effectiveAssignee: null,
  effectiveThinking: null,
  nodeID: "node-1",
  sessionID: "session-2",
  transitionBranchKey: null,
} as const;

const interruptedWithSession = {
  ...base,
  currentNode,
  detailJSON: null,
  kind: "interrupted_current_node",
  message: null,
} satisfies InterruptedCurrentNodeAttentionItem;

const interruptedWithoutSession = {
  ...interruptedWithSession,
  currentNode: { ...currentNode, sessionID: null },
} satisfies InterruptedCurrentNodeAttentionItem;

const approval = {
  ...base,
  approvalID: "approval-1",
  approvalSnapshot: {
    choiceAvailability: "available",
    commentary: "",
    outputValues: {},
    sourceNodeName: "Implement",
    targets: [],
  },
  kind: "approval",
  message: null,
} satisfies ApprovalAttentionItem;

const questionAttention = {
  ...base,
  currentNode: { ...currentNode, sessionID: null },
  kind: "question",
  question: {
    kind: "ordinary",
    question: "Choose",
    createdAt: "2026-11-08T00:00:00.000Z",
    toolCallID: "prompt-1",
    recommendedOptionIndex: null,
    sessionID: "session-1",
    stepID: "step-1",
    suggestions: ["One"],
  },
  sessionName: null,
} satisfies AttentionItem;

it.each([
  ["interrupted Session", interruptedWithSession, { projectID: "project-1", sessionID: "session-2" }],
  ["interrupted attention without Session", interruptedWithoutSession, null],
  ["Task Approval", approval, null],
] as const)("keeps the typed Chat affordance for %s", (_name, item, expectedTarget) => {
  const { openSidebar } = renderAttention(item);
  const chatHeader = screen.queryByRole("button", {
    name: appI18n.t("task.openChat", { name: item.taskTitle }),
  });

  expect(chatHeader !== null).toBe(expectedTarget !== null);
  if (expectedTarget !== null) {
    if (chatHeader === null) throw new Error("Expected Chat header.");
    fireEvent.click(chatHeader);
    expect(fixture.openSessionChat).toHaveBeenCalledWith(expectedTarget);
  } else {
    expect(screen.getAllByRole("button")).toHaveLength(1);
    fireEvent.click(screen.getByRole("button"));
    expect(openSidebar).toHaveBeenCalledTimes(1);
  }
});

it("opens the question Session in Chat", () => {
  const { openSidebar } = renderAttention(questionAttention);
  const row = screen.getByTestId("attention-row");

  expect(within(row).queryByTestId("attention-chat-header")).not.toBeInTheDocument();
  fireEvent.click(
    screen.getByRole("button", { name: appI18n.t("task.openChat", { name: questionAttention.taskTitle }) }),
  );
  expect(fixture.openSessionChat).toHaveBeenCalledWith({ projectID: "project-1", sessionID: "session-1" });
  expect(openSidebar).not.toHaveBeenCalled();
});
