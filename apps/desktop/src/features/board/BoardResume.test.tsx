import { expect, it, vi } from "bun:test";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import * as Stream from "effect/Stream";
import type { BoardCard, SelectedWorkflowBoard, TaskResumeResponse } from "@/api";
import { ChatPromptPresenceProvider } from "@/app-facade";
import { appI18n } from "@/i18n";
import { TestAppProviders, createTestServices, startupRoutes } from "@/test-support/app-services";
import { deferred } from "@/test-support/chat-runtime";
import { installVirtualizedScrollGeometry } from "@/test-support/resize-observer";
import { TestSidebar } from "@/test-support/sidebar-rendering";
import { BoardRoute } from "./BoardRoute";

const workflow = {
  id: "workflow-1",
  name: "Workflow",
  description: "",
  version: 1,
  isProjectDefault: true,
  validForExecution: true,
  validationErrors: [],
};
const board: SelectedWorkflowBoard = {
  projectID: "project-1",
  projectKey: "KNT",
  projectName: "Project",
  defaultWorkspaceID: "workspace-1",
  attachedWorkspaceCount: 1,
  selectedWorkflow: workflow,
  workflows: [workflow],
  groups: [],
  columns: [
    {
      id: "node-1",
      key: "node",
      kind: "agent",
      name: "Doing",
      assigneeRole: "",
      outputFields: [],
      groupID: null,
      sortOrder: 0,
      isBacklog: false,
      isDone: false,
      taskCount: 2,
    },
  ],
};
const cards: readonly BoardCard[] = [
  "00000000-0000-4000-8000-000000002000",
  "00000000-0000-4000-8000-000000002001",
].map((id) => ({
  id,
  shortID: id,
  title: id,
  preview: { markdown: "", truncated: false },
  workflowID: workflow.id,
  activeNodeIDs: ["node-1"],
  sourceWorkspace: {
    id: "workspace-1",
    name: "Workspace",
    rootPath: "/workspace",
    availability: "available",
    isPrimary: true,
    updatedAt: 1,
  },
  status: { kind: "interrupted", nodeIDs: ["node-1"], attentionTypes: [] },
  actions: { canResume: true, canStart: false, canInterrupt: false, canDelete: true },
  labelIDs: [],
  dependencyProgress: null,
  prURL: null,
  updatedAt: 1,
}));

it("resumes another Board card while the first Resume remains pending", async () => {
  const services = createTestServices(startupRoutes);
  vi.spyOn(services.api, "getBoard").mockResolvedValue(board);
  vi.spyOn(services.api, "listBoardNodeCards").mockResolvedValue({
    projectID: board.projectID,
    workflowID: workflow.id,
    nodeID: "node-1",
    cards,
    nextOffset: null,
  });
  vi.spyOn(services.api, "subscribeProject").mockReturnValue(Stream.never);
  const a = deferred<TaskResumeResponse>();
  const b = deferred<TaskResumeResponse>();
  const resume = vi
    .spyOn(services.api, "resumeTask")
    .mockImplementation(async ({ taskID }) =>
      taskID === "00000000-0000-4000-8000-000000002000" ? a.promise : b.promise,
    );
  const originalIntersectionObserver = Object.getOwnPropertyDescriptor(globalThis, "IntersectionObserver");
  // Happy DOM doesn't report visible columns, so exercise the explicit no-observer path.
  Object.defineProperty(globalThis, "IntersectionObserver", {
    configurable: true,
    value: undefined,
    writable: true,
  });
  const geometry = installVirtualizedScrollGeometry(600);
  let view: ReturnType<typeof render> | undefined;
  try {
    view = render(
      <TestAppProviders services={services}>
        <ChatPromptPresenceProvider>
          <TestSidebar>
            <BoardRoute projectId={board.projectID} workflowId={workflow.id} selectedTaskId="" />
          </TestSidebar>
        </ChatPromptPresenceProvider>
      </TestAppProviders>,
    );
    geometry.resize(await screen.findByTestId("kanban-column-scroll-node-1"), 600);
    const buttons = await screen.findAllByRole("button", { name: appI18n.t("board.resume") });
    expect(buttons).toHaveLength(2);
    const [first, second] = buttons;
    if (!first || !second) throw new Error("Expected two Resume controls");
    fireEvent.click(first);
    await waitFor(() => {
      expect(resume).toHaveBeenCalledTimes(1);
    });
    expect(first).toHaveAttribute("aria-busy", "true");
    expect(second).toBeEnabled();
    fireEvent.click(second);
    await waitFor(() => {
      expect(resume.mock.calls.map(([input]) => input.taskID)).toEqual([
        "00000000-0000-4000-8000-000000002000",
        "00000000-0000-4000-8000-000000002001",
      ]);
    });
    const applied: TaskResumeResponse = { outcome: "applied" };
    await act(async () => {
      b.resolve(applied);
    });
    await waitFor(() => {
      expect(second).not.toHaveAttribute("aria-busy", "true");
    });
    expect(first).toHaveAttribute("aria-busy", "true");
    await act(async () => {
      a.resolve(applied);
    });
    await waitFor(() => {
      expect(first).not.toHaveAttribute("aria-busy", "true");
    });
  } finally {
    view?.unmount();
    geometry.restore();
    if (originalIntersectionObserver === undefined) {
      Reflect.deleteProperty(globalThis, "IntersectionObserver");
    } else {
      Object.defineProperty(globalThis, "IntersectionObserver", originalIntersectionObserver);
    }
  }
});
