import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { beforeEach, describe, expect, it, mock, vi } from "bun:test";
import { isValidElement, type ReactElement } from "react";
import type { SidebarDestination } from "@/app-facade";
import { createBrowserNativeBridge } from "@/test-support/native-bridge";
import { TestAppProviders, type TestAppServices } from "@/test-support/app-services";
import { createTaskDetailTestServices, taskDetailResponse } from "@/test-support/task-detail";
import { createTestSidebarNavigator } from "@/test-support/sidebar";
import { appI18n } from "@/i18n";
import { sidebarDestinationPolicy } from "./sidebarDestinationPolicy";
const actualAppFacade = await import("@/app-facade");
const { SidebarRootContext } = actualAppFacade;
const headerAction = vi.fn<(action: unknown) => void>();
type AsyncMock<Arguments extends unknown[]> = ReturnType<typeof vi.fn<(...args: Arguments) => Promise<void>>>;
type SyncMock<Arguments extends unknown[]> = ReturnType<typeof vi.fn<(...args: Arguments) => void>>;
interface SidebarFixture {
  copyText: AsyncMock<[unknown]>;
  openWindow: ReturnType<typeof vi.fn<(options: unknown) => Promise<"created" | "reused">>>;
  openProject: AsyncMock<[unknown]>;
  openWorkflowEditor: AsyncMock<[]>;
  openSessionChat: AsyncMock<[unknown]>;
  push: SyncMock<[unknown]>;
  services: TestAppServices | undefined;
  workflowEditorProps: SyncMock<[unknown]>;
  newTaskProps: SyncMock<[unknown]>;
}
const fixture: SidebarFixture = {
  copyText: vi.fn(async () => undefined),
  openWindow: vi.fn(async () => "created" as const),
  openProject: vi.fn(async () => undefined),
  openWorkflowEditor: vi.fn(async () => undefined),
  openSessionChat: vi.fn(async () => undefined),
  push: vi.fn(),
  services: undefined,
  workflowEditorProps: vi.fn<(props: unknown) => void>(),
  newTaskProps: vi.fn<(props: unknown) => void>(),
};
await mock.module("@/app-facade", () => ({
  ...actualAppFacade,
  sidebarTitle: () => "",
  useAppNavigation: () => ({
    openProject: fixture.openProject,
    openSessionChat: fixture.openSessionChat,
    openWorkflowEditor: fixture.openWorkflowEditor,
  }),
  useAppServices: () => {
    if (fixture.services === undefined) throw new Error("Test app services are not initialized.");
    return fixture.services;
  },
  usePublishSidebarHeaderAction: headerAction,
  useStatusController: () => ({ push: fixture.push }),
}));
await mock.module("@/features/project-edit", () => ({
  ProjectDeleteButton: () => <div />,
  ProjectEditRoute: () => <div />,
}));
await mock.module("@/features/home", () => ({
  SidebarInboxNav: () => <div />,
}));
await mock.module("@/features/tasks", () => ({
  NewTaskForm: (
    props: Readonly<{
      navigator: ReturnType<typeof createTestSidebarNavigator>;
      onCreated?: ((taskID: string) => void | Promise<void>) | undefined;
      onPendingChange?: (pending: boolean) => void;
    }>,
  ) => {
    fixture.newTaskProps(props);
    return (
      <>
        <button
          data-testid="new-task-pending"
          onClick={() => {
            props.onPendingChange?.(true);
          }}
        />
        <button
          data-testid="new-task-settled"
          onClick={() => {
            props.onPendingChange?.(false);
          }}
        />
        <button
          data-testid="new-task-success"
          onClick={() => {
            if (props.navigator.back() === "accepted")
              void props.onCreated?.("00000000-0000-4000-8000-000000002002");
          }}
        />
      </>
    );
  },
}));

await mock.module("@/features/workflows", () => ({
  LinkWorkflowSidebar: (
    props: Readonly<{
      onCreated: (workflowID: string) => void;
      onLinked: (workflowID: string) => void;
    }>,
  ) => (
    <>
      <button
        data-testid="workflow-created"
        onClick={() => {
          props.onCreated("workflow-created");
        }}
      />
      <button
        data-testid="workflow-linked"
        onClick={() => {
          props.onLinked("workflow-linked");
        }}
      />
    </>
  ),
  WorkflowCreateForm: (
    props: Readonly<{
      onCreated: (result: Readonly<{ workflow: Readonly<{ id: string }> }>) => void;
    }>,
  ) => (
    <button
      data-testid="workflow-create-success"
      onClick={() => {
        props.onCreated({ workflow: { id: "workflow-created" } });
      }}
    />
  ),
}));

await mock.module("@/features/workflow-editor", () => ({
  WorkflowEditorRoute: (props: unknown) => {
    fixture.workflowEditorProps(props);
    return <div />;
  },
  WorkflowDeleteButton: ({
    onDeleted,
    workflowID,
  }: Readonly<{ onDeleted?: () => void; workflowID: string }>) => (
    <button data-testid={`workflow-delete-${workflowID}`} onClick={onDeleted} />
  ),
  WorkflowInspectorHeader: ({
    onDeleted,
    workflowID,
  }: Readonly<{ onDeleted: () => void; workflowID: string }>) => (
    <button data-testid={`workflow-inspector-delete-${workflowID}`} onClick={onDeleted} />
  ),
  WorkflowInspectorSidebar: ({ onMissingSelectedNode }: Readonly<{ onMissingSelectedNode: () => void }>) => (
    <button data-testid="workflow-inspector-missing" onClick={onMissingSelectedNode} />
  ),
}));

const { SidebarDestinationView } = await import("./sidebarDestinations");

function mountDestination(destination: SidebarDestination, pageNavigator = createTestSidebarNavigator()) {
  const browserBridge = createBrowserNativeBridge();
  const nativeBridge = {
    ...browserBridge,
    capabilities: {
      ...browserBridge.capabilities,
      clipboard: { ...browserBridge.capabilities.clipboard, writeText: true },
      dialogWindows: true,
    },
    clipboard: { ...browserBridge.clipboard, writeText: fixture.copyText },
    dialogs: { ...browserBridge.dialogs, openWindow: fixture.openWindow },
  };
  const services = createTaskDetailTestServices(taskDetailResponse, { nativeBridge });
  fixture.services = services;
  render(
    <TestAppProviders services={services}>
      <SidebarRootContext.Provider value={{ open: vi.fn(), toggle: vi.fn() }}>
        <SidebarDestinationView destination={destination} navigator={pageNavigator} />
      </SidebarRootContext.Provider>
    </TestAppProviders>,
  );
  return pageNavigator;
}

function renderHeaderAction(action: ReactElement) {
  if (fixture.services === undefined) throw new Error("Test app services are not initialized.");
  return render(<TestAppProviders services={fixture.services}>{action}</TestAppProviders>);
}

describe("Sidebar destination completion ownership", () => {
  beforeEach(() => {
    fixture.copyText.mockClear();
    fixture.openWindow.mockClear();
    fixture.openProject.mockClear();
    fixture.openWorkflowEditor.mockClear();
    fixture.openSessionChat.mockClear();
    fixture.push.mockClear();
    fixture.workflowEditorProps.mockClear();
    fixture.newTaskProps.mockClear();
    headerAction.mockClear();
  });
  it("deduplicates only Task Detail destinations", () => {
    const task = { kind: "taskDetail", taskID: "00000000-0000-4000-8000-000000000001" } as const;
    const custom = { kind: "custom", title: "same", content: () => null } as const;
    expect(sidebarDestinationPolicy.equals(task, { ...task })).toBe(true);
    expect(sidebarDestinationPolicy.equals(custom, { ...custom })).toBe(false);
  });
  it("opens Workflow settings without mounting the graph surface", () => {
    const navigator = createTestSidebarNavigator();
    mountDestination({ kind: "workflowSettings", workflowID: "workflow-1" }, navigator);

    expect(fixture.workflowEditorProps).toHaveBeenCalledWith({
      navigator,
      projectID: "",
      surface: "settings",
      workflowID: "workflow-1",
    });
  });
  it("locks header exit only for a pending Task Detail-originated New Task", () => {
    const initialPreparedDependency = {
      direction: "blocks",
      taskID: "00000000-0000-4000-8000-000000000001",
      shortID: "KENT-1",
      title: "Origin",
      workflowID: "workflow-1",
      status: {
        kind: "backlog",
        nodeIDs: [],
        attentionTypes: [],
      },
    } as const;
    const pageNavigator = mountDestination({
      boardQueryWorkflowID: "workflow-1",
      initialPreparedDependency,
      kind: "newTask",
      projectID: "project-1",
      workflowID: "workflow-1",
    });

    fireEvent.click(screen.getByTestId("new-task-pending"));
    expect(pageNavigator.registerAvailability).toHaveBeenLastCalledWith({ back: false, close: false });
    fireEvent.click(screen.getByTestId("new-task-settled"));
    expect(pageNavigator.registerAvailability).toHaveBeenLastCalledWith({ back: true, close: true });
    expect(fixture.newTaskProps).toHaveBeenCalledWith(
      expect.objectContaining({
        initialPreparedDependency,
        navigator: pageNavigator,
      }),
    );
  });
  it.each([{}, { parentReturnDirection: "blocked-by" as const }])(
    "keeps root and stacked New Task exit available while pending",
    (context) => {
      const pageNavigator = mountDestination({
        boardQueryWorkflowID: "workflow-1",
        ...context,
        kind: "newTask",
        projectID: "project-1",
        workflowID: "workflow-1",
      });

      fireEvent.click(screen.getByTestId("new-task-pending"));
      expect(pageNavigator.registerAvailability).toHaveBeenLastCalledWith({ back: true, close: true });
    },
  );
  it("passes omitted Workflow only through a Project-scoped New Task destination", () => {
    const onCreated = vi.fn();
    const pageNavigator = mountDestination({
      boardQueryWorkflowID: undefined,
      kind: "newTask",
      onCreated,
      projectID: "project-1",
    });

    expect(fixture.newTaskProps).toHaveBeenLastCalledWith(
      expect.objectContaining({
        boardQueryWorkflowID: undefined,
        navigator: pageNavigator,
        projectID: "project-1",
      }),
    );
    expect(fixture.newTaskProps.mock.lastCall?.[0]).not.toHaveProperty("workflowID");
    fireEvent.click(screen.getByTestId("new-task-success"));
    expect(pageNavigator.back).toHaveBeenCalledTimes(1);
    expect(onCreated).toHaveBeenCalledWith("00000000-0000-4000-8000-000000002002");
  });
  it("publishes Link Workflow creation through scoped replace", () => {
    const destination = {
      kind: "linkWorkflow",
      onCompleted: vi.fn(),
      projectID: "project-1",
    } as const;
    const navigator = mountDestination(destination);
    const action = headerAction.mock.lastCall?.[0];
    if (!isValidElement(action)) throw new Error("Expected the Link Workflow header action.");
    renderHeaderAction(action);
    fireEvent.click(screen.getByRole("button", { name: appI18n.t("workflowLibrary.newWorkflow") }));
    expect(navigator.replace).toHaveBeenCalledWith({ ...destination, creating: true });
  });
  it("provides Chat entry for main-window Task Detail and suppresses it after a stale close", async () => {
    const destination = { kind: "taskDetail", taskID: "00000000-0000-4000-8000-000000000001" } as const;
    const navigator = mountDestination(destination);
    const flow = await screen.findByTestId("task-detail-action-flow");
    fireEvent.click(
      within(flow).getByRole("button", {
        name: appI18n.t("task.openInChat"),
      }),
    );
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Review chat" }));
    await waitFor(() => {
      expect(navigator.close).toHaveBeenCalledTimes(1);
      expect(fixture.openSessionChat).toHaveBeenCalledWith({
        projectID: "project-1",
        sessionID: "33333333-3333-4333-8333-333333333333",
      });
    });

    const stale = createTestSidebarNavigator({ close: vi.fn(() => "stale" as const) });
    mountDestination(destination, stale);
    await waitFor(() => {
      expect(screen.getAllByTestId("task-detail-action-flow")).toHaveLength(2);
    });
    const staleFlows = screen.getAllByTestId("task-detail-action-flow");
    const staleFlow = staleFlows.at(-1);
    if (staleFlow === undefined) throw new Error("Expected stale Task Detail action flow.");
    fireEvent.click(
      within(staleFlow).getByRole("button", {
        name: appI18n.t("task.openInChat"),
      }),
    );
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Review chat" }));
    expect(stale.close).toHaveBeenCalledTimes(1);
    expect(fixture.openSessionChat).toHaveBeenCalledTimes(1);
  });
  it.each([
    {
      destination: { kind: "workflowCreate", projectID: "project-1" } satisfies SidebarDestination,
      trigger: "workflow-create-success",
      follow: () => fixture.openWorkflowEditor,
    },
    {
      destination: {
        kind: "linkWorkflow",
        creating: true,
        onCompleted: async () => {
          await fixture.openWorkflowEditor();
        },
        projectID: "project-1",
      } satisfies SidebarDestination,
      trigger: "workflow-created",
      follow: () => fixture.openWorkflowEditor,
    },
    {
      destination: {
        kind: "linkWorkflow",
        onCompleted: fixture.openProject,
        projectID: "project-1",
      } satisfies SidebarDestination,
      trigger: "workflow-linked",
      follow: () => fixture.openProject,
    },
  ])("runs $trigger follow-up only after accepted scoped close", ({ destination, follow, trigger }) => {
    const acceptedNavigator = mountDestination(destination);
    fireEvent.click(screen.getByTestId(trigger));
    expect(acceptedNavigator.close).toHaveBeenCalledTimes(1);
    expect(follow()).toHaveBeenCalledTimes(1);

    const stale = createTestSidebarNavigator({ close: vi.fn(() => "stale" as const) });
    mountDestination(destination, stale);
    const staleTrigger = screen.getAllByTestId(trigger)[1];
    if (staleTrigger === undefined) throw new Error("Expected the stale destination trigger.");
    fireEvent.click(staleTrigger);
    expect(stale.close).toHaveBeenCalledTimes(1);
    expect(follow()).toHaveBeenCalledTimes(1);
  });

  it("runs caller-owned Link Workflow completion without global navigation and reports failure", async () => {
    const failure = new Error("follow-up failed");
    const onCompleted = vi.fn(async () => Promise.reject(failure));
    const navigator = mountDestination({
      kind: "linkWorkflow",
      onCompleted,
      projectID: "project-1",
    });

    fireEvent.click(screen.getByTestId("workflow-linked"));

    expect(navigator.close).toHaveBeenCalledTimes(1);
    expect(onCompleted).toHaveBeenCalledWith({ kind: "linked", workflowID: "workflow-linked" });
    expect(fixture.openProject).not.toHaveBeenCalled();
    await waitFor(() => {
      expect(fixture.push).toHaveBeenCalledWith(expect.objectContaining({ body: failure.message }));
    });
  });

  it("closes Workflow Inspector through its scoped navigator when the selected node is missing", () => {
    const navigator = mountDestination({
      kind: "workflowInspect",
      selection: { kind: "workflow" },
      workflowID: "workflow-1",
    });
    fireEvent.click(screen.getByTestId("workflow-inspector-missing"));
    expect(navigator.close).toHaveBeenCalledTimes(1);
  });
  it.each<Readonly<{ outcome: "accepted" | "stale" }>>([{ outcome: "accepted" }, { outcome: "stale" }])(
    "scopes Workflow Inspector deletion completion when close is $outcome",
    ({ outcome }) => {
      const navigator = createTestSidebarNavigator({ close: vi.fn(() => outcome) });
      mountDestination(
        { kind: "workflowInspect", selection: { kind: "workflow" }, workflowID: "workflow-1" },
        navigator,
      );
      fireEvent.click(screen.getByTestId("workflow-inspector-delete-workflow-1"));
      expect(navigator.close).toHaveBeenCalledTimes(1);
    },
  );

  it.each<Readonly<{ outcome: "accepted" | "stale" }>>([{ outcome: "accepted" }, { outcome: "stale" }])(
    "keeps pop-out completion scoped when close is $outcome",
    async ({ outcome }) => {
      const navigator = createTestSidebarNavigator({ close: vi.fn(() => outcome) });
      mountDestination({ kind: "taskDetail", taskID: "00000000-0000-4000-8000-000000000001" }, navigator);
      const action = headerAction.mock.lastCall?.[0];
      if (!isValidElement(action)) throw new Error("Expected the Task Detail header action.");
      renderHeaderAction(action);
      fireEvent.click(screen.getByRole("button", { name: appI18n.t("app.popOut") }));
      await waitFor(() => {
        expect(fixture.openWindow).toHaveBeenCalledTimes(1);
      });

      expect(fixture.openWindow).toHaveBeenCalledWith(
        expect.objectContaining({
          params: { taskID: "00000000-0000-4000-8000-000000000001" },
          route: "/native-dialog/task-detail",
        }),
      );
      expect(navigator.close).toHaveBeenCalledTimes(1);
    },
  );
});
