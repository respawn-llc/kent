import { act, fireEvent, render as renderUI, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, mock, vi } from "bun:test";
import type { ComponentProps, ReactElement, ReactNode } from "react";
import { QueryClient } from "@tanstack/react-query";

import {
  RpcError,
  WorkflowTaskDependencyError,
  type ApiService,
  type TaskDependencyDirection,
  type WorkspaceCatalogPage,
  type WorkspaceCatalogRow,
} from "@/api";
import { queryKeys, type AppLogger, type SidebarPageNavigator, type TaskSearchResult } from "@/app-facade";
import type { PreparedTaskDependency } from "@/shared/task-dependencies";
import { createTestSidebarNavigator } from "@/test-support/sidebar";
import { createTestServices, TestAppProviders } from "@/test-support/app-services";
import { deferred } from "@/test-support/chat-runtime";
import type { SelectFieldPaging } from "@/ui";

interface TestSelectProps {
  onValueChange(value: string): void;
  options: readonly { label: ReactNode; value: string }[];
  paging?: SelectFieldPaging;
  value: string | undefined;
  disabled?: boolean;
}

interface TestState {
  select: TestSelectProps | undefined;
  create: ReturnType<typeof vi.fn<ApiService["createTask"]>>;
  loggerAppend: ReturnType<typeof vi.fn<AppLogger["append"]>>;
  labels: { labels: readonly { id: string; name: string }[] } | undefined;
  searchResults: readonly TaskSearchResult[];
  statusDismiss: ReturnType<typeof vi.fn>;
  statusPush: ReturnType<typeof vi.fn>;
}

const state: TestState = {
  select: undefined,
  create: vi.fn(async () => ({
    id: "00000000-0000-4000-8000-000000002002",
    shortID: "KENT-42",
    title: "Task",
    workflowID: "workflow-1",
  })),
  loggerAppend: vi.fn(async () => undefined),
  labels: { labels: [] },
  searchResults: [],
  statusDismiss: vi.fn(),
  statusPush: vi.fn(),
};

const actualReactI18next = await import("react-i18next");
const actualAppFacade = await import("@/app-facade");
const actualUi = await import("@/ui");

await mock.module("react-i18next", () => ({
  ...actualReactI18next,
  useTranslation: () => ({ t: (key: string) => key }),
}));
await mock.module("@/app-facade", () => ({
  ...actualAppFacade,
  useStatusController: () => ({ dismiss: state.statusDismiss, push: state.statusPush }),
  useTaskSearch: () => ({
    displayedQuery: null,
    normalizedTooShort: false,
    paginationUsesVisibleData: true,
    request: {
      data: undefined,
      error: null,
      fetchNextPage: vi.fn(),
      hasNextPage: false,
      isError: false,
      isFetchNextPageError: false,
      isFetching: false,
      isFetchingNextPage: false,
      refetch: vi.fn(),
    },
    results: state.searchResults,
    searchable: state.searchResults.length > 0,
  }),
  useTextFieldSubmitShortcut: () => undefined,
}));
await mock.module("@/shared/labels", () => ({
  LabelChooser: () => null,
  ProjectLabelsProvider: ({ children }: Readonly<{ children: ReactNode }>) => <>{children}</>,
  orderedAssignedLabels: () => [],
  useProjectLabelCatalog: () => ({ data: state.labels }),
}));
await mock.module("@/ui", () => ({
  ...actualUi,
  Badge: ({ children }: Readonly<{ children: ReactNode }>) => <>{children}</>,
  Button: ({ children, ...props }: ComponentProps<"button">) => <button {...props}>{children}</button>,
  Dialog: ({ children }: Readonly<{ children: ReactNode }>) => <>{children}</>,
  FieldShell: ({ children }: Readonly<{ children: ReactNode }>) => <>{children}</>,
  InfiniteListBoundary: ({
    state: boundary,
  }: {
    state: { state: string; onRetry?: (() => void) | undefined };
  }) => {
    const { onRetry } = boundary;
    return boundary.state === "error" ? <button onClick={onRetry}>exact-retry</button> : null;
  },
  LabelChooser: () => null,
  SelectField: (props: TestSelectProps) => {
    state.select = props;
    return (
      <>
        {props.options.map((option) => (
          <button
            disabled={props.disabled}
            key={option.value}
            onClick={() => {
              props.onValueChange(option.value);
            }}
          >
            {option.label}
          </button>
        ))}
        {props.paging?.nextBoundary?.state === "error" ? (
          <button onClick={props.paging.nextBoundary.onRetry}>edge-retry</button>
        ) : null}
      </>
    );
  },
  TextArea: (props: ComponentProps<"textarea"> & { label: string }) => (
    <textarea aria-label={props.label} {...props} />
  ),
  TextInput: ({ error, label, ...props }: ComponentProps<"input"> & { error?: ReactNode; label: string }) => (
    <>
      <input aria-label={label} {...props} />
      {error}
    </>
  ),
  cx: (...values: readonly (string | undefined)[]) => values.filter(Boolean).join(" "),
}));

const { NewTaskForm } = await import("./NewTaskDialog");

const row = (id: string, isDefault = false): WorkspaceCatalogRow => ({
  id,
  isDefault,
  name: id,
  rootPath: `/${id}`,
});
const page = (workspaces = [row("default", true), row("other")]): WorkspaceCatalogPage => ({
  projectID: "project-1",
  offset: 0,
  workspaces,
  nextOffset: 100,
});
const props = {
  boardQueryWorkflowID: "workflow-1",
  initialSourceWorkspaceID: "source",
  navigator: createTestSidebarNavigator(),
  projectID: "project-1",
  workflowID: "workflow-1",
};
let services: ReturnType<typeof createTestServices>;
let client: QueryClient;
let listWorkspaces: ReturnType<typeof vi.fn<ApiService["listWorkspaces"]>>;
let getProjectWorkspace: ReturnType<typeof vi.fn<ApiService["getProjectWorkspace"]>>;
function render(element: ReactElement) {
  return renderUI(element, {
    wrapper: ({ children }) => (
      <TestAppProviders services={services} queryClient={client}>
        {children}
      </TestAppProviders>
    ),
  });
}
function loadCatalog(workspaces?: WorkspaceCatalogRow[]) {
  act(() => {
    client.setQueryData(queryKeys.projectWorkspaceCatalog("project-1"), {
      pages: [page(workspaces)],
      pageParams: [0],
    });
  });
}
function loadExact(data: Awaited<ReturnType<ApiService["getProjectWorkspace"]>>) {
  act(() => {
    client.setQueryData(queryKeys.projectWorkspace("project-1", "source"), data);
  });
}
function loadAttachedCatalog() {
  loadCatalog();
  loadExact({ kind: "attached", workspace: row("source") });
}
function rerender(view: ReturnType<typeof render>) {
  view.rerender(<NewTaskForm {...props} />);
}

describe("New Task Workspace catalog integration", () => {
  beforeEach(() => {
    services = createTestServices([]);
    client = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: Infinity }, mutations: { retry: false } },
    });
    listWorkspaces = vi
      .spyOn(services.api, "listWorkspaces")
      .mockImplementation(async () => new Promise(() => undefined));
    getProjectWorkspace = vi
      .spyOn(services.api, "getProjectWorkspace")
      .mockImplementation(async () => new Promise(() => undefined));
    vi.spyOn(services.api, "createTask").mockImplementation(state.create);
    vi.spyOn(services.logger, "append").mockImplementation(state.loggerAppend);
    state.create.mockClear();
    state.loggerAppend.mockClear();
    state.labels = { labels: [] };
    state.searchResults = [];
    state.statusDismiss.mockClear();
    state.statusPush.mockClear();
    state.select = undefined;
  });

  it.each(["catalog-first", "exact-first"])(
    "selects the initiating Workspace for %s response order",
    (order) => {
      if (order === "catalog-first") loadCatalog();
      else {
        loadExact({ kind: "attached", workspace: row("source") });
      }
      const view = render(<NewTaskForm {...props} />);
      if (order === "catalog-first") {
        loadExact({ kind: "attached", workspace: row("source") });
      } else loadCatalog();
      rerender(view);
      expect(state.select?.value).toBe("source");
    },
  );

  it.each(["catalog-first", "exact-first"])(
    "selects the default only after detached initiating and catalog results arrive %s",
    (order) => {
      if (order === "catalog-first") loadCatalog();
      else {
        loadExact({ kind: "not_attached" });
      }
      const view = render(<NewTaskForm {...props} />);
      expect(state.select?.value).toBeUndefined();

      if (order === "catalog-first") {
        loadExact({ kind: "not_attached" });
      } else loadCatalog();
      rerender(view);

      expect(state.select?.value).toBe("default");
    },
  );

  it("preserves Task drafts when a late initiating Workspace result commits selection", () => {
    loadCatalog();
    const view = render(<NewTaskForm {...props} />);
    fireEvent.change(screen.getByRole("textbox", { name: "task.name" }), {
      target: { value: "Draft title" },
    });
    fireEvent.change(screen.getByRole("textbox", { name: "task.body" }), {
      target: { value: "Draft body" },
    });
    expect(state.select?.value).toBeUndefined();

    loadExact({ kind: "attached", workspace: row("source") });
    rerender(view);

    expect(state.select?.value).toBe("source");
    expect(screen.getByRole("textbox", { name: "task.name" })).toHaveValue("Draft title");
    expect(screen.getByRole("textbox", { name: "task.body" })).toHaveValue("Draft body");
    expect(screen.getByRole("button", { name: "task.create" })).toBeEnabled();
  });

  it("restarts once from the default-first page when the retained catalog window starts after zero", async () => {
    client.setQueryData(queryKeys.projectWorkspaceCatalog("project-1"), {
      pages: [
        {
          projectID: "project-1",
          offset: 200,
          workspaces: [row("retained")],
          nextOffset: 300,
        },
      ],
      pageParams: [200],
    });
    loadExact({ kind: "not_attached" });
    listWorkspaces.mockResolvedValue(page());

    render(<NewTaskForm {...props} />);

    await waitFor(() => {
      expect(state.select?.value).toBe("default");
    });
    expect(listWorkspaces).toHaveBeenCalledTimes(1);
    expect(listWorkspaces).toHaveBeenCalledWith("project-1", 0);
  });

  it("keeps attached exact selection usable through first-page failure and Retry", async () => {
    loadExact({ kind: "attached", workspace: row("source") });
    listWorkspaces.mockRejectedValueOnce(new Error("catalog")).mockResolvedValue(page());
    render(<NewTaskForm {...props} />);
    expect(state.select?.value).toBe("source");
    await waitFor(() => {
      expect(state.select?.paging?.initialBoundary?.state).toBe("error");
    });
    const initialBoundary = state.select?.paging?.initialBoundary;
    if (initialBoundary?.state === "error") {
      act(() => {
        initialBoundary.onRetry();
      });
    }
    await waitFor(() => {
      expect(state.select?.paging?.initialBoundary).toBeUndefined();
    });
    expect(listWorkspaces).toHaveBeenCalledTimes(2);
    expect(state.select?.value).toBe("source");
  });

  it("retries exact failure without fallback and never overwrites an explicit choice", async () => {
    loadCatalog();
    getProjectWorkspace.mockRejectedValueOnce(new Error("exact"));
    const view = render(<NewTaskForm {...props} />);
    expect(state.select?.value).toBeUndefined();
    fireEvent.click(await screen.findByRole("button", { name: "exact-retry" }));
    await waitFor(() => {
      expect(getProjectWorkspace).toHaveBeenCalledTimes(2);
    });
    fireEvent.click(screen.getByRole("button", { name: "other" }));
    loadExact({ kind: "attached", workspace: row("source") });
    rerender(view);
    expect(state.select?.value).toBe("other");
  });

  it("keeps one loaded Workspace selectable while the exact read remains failed", async () => {
    loadCatalog([row("only", true)]);
    getProjectWorkspace.mockRejectedValueOnce(new Error("exact"));
    render(<NewTaskForm {...props} />);

    expect(state.select?.disabled).toBe(false);
    fireEvent.click(screen.getByRole("button", { name: "only" }));

    expect(state.select?.value).toBe("only");
    expect(screen.getByRole("button", { name: "task.create" })).toBeEnabled();
    expect(await screen.findByRole("button", { name: "exact-retry" })).toBeInTheDocument();
  });

  it("pins initiating and evicted selected rows once while fresh loaded rows replace snapshots", () => {
    loadCatalog([row("selected")]);
    loadExact({ kind: "attached", workspace: row("source") });
    const view = render(<NewTaskForm {...props} />);
    fireEvent.click(screen.getByRole("button", { name: "selected" }));
    act(() => {
      client.setQueryData(queryKeys.projectWorkspaceCatalog("project-1"), {
        pages: [{ projectID: "project-1", offset: 400, workspaces: [row("retained")], nextOffset: null }],
        pageParams: [400],
      });
    });
    rerender(view);
    expect(state.select?.options.map(({ value }) => value)).toEqual(["source", "selected", "retained"]);
  });

  it("falls back only after typed detachment and retries a failed page edge", async () => {
    loadCatalog();
    loadExact({ kind: "not_attached" });
    listWorkspaces.mockRejectedValueOnce(new Error("edge")).mockResolvedValue({
      projectID: "project-1",
      offset: 100,
      workspaces: [row("next")],
      nextOffset: null,
    });
    render(<NewTaskForm {...props} />);
    expect(state.select?.value).toBe("default");
    act(() => {
      state.select?.paging?.onLoadNext();
    });
    fireEvent.click(await screen.findByRole("button", { name: "edge-retry" }));
    await waitFor(() => {
      expect(state.select?.options.map(({ value }) => value)).toContain("next");
    });
    expect(listWorkspaces).toHaveBeenCalledTimes(2);
    expect(state.select?.value).toBe("default");
  });

  it("propagates missing Project and submits the displayed Workspace identity", async () => {
    loadCatalog();
    loadExact({ kind: "not_attached" });
    const navigator = createTestSidebarNavigator();
    const view = render(<NewTaskForm {...props} />);
    fireEvent.click(screen.getByRole("button", { name: "other" }));
    fireEvent.change(screen.getByRole("textbox", { name: "task.name" }), { target: { value: "Task" } });
    fireEvent.click(screen.getByRole("button", { name: "task.create" }));
    await waitFor(() => {
      expect(state.create).toHaveBeenCalledWith(expect.objectContaining({ sourceWorkspaceID: "other" }));
    });
    view.unmount();
    client.removeQueries({ queryKey: queryKeys.projectWorkspace("project-1", "source") });
    getProjectWorkspace.mockRejectedValueOnce(
      new RpcError({
        code: "project_not_found",
        message: "gone",
        method: "project.workspace.get",
      }),
    );
    render(<NewTaskForm {...props} navigator={navigator} />);
    await waitFor(() => {
      expect(navigator.back).toHaveBeenCalled();
    });
  });

  it("shows ordinary and Task Detail-originated prepared dependencies and delegates their actions", () => {
    loadAttachedCatalog();
    const view = render(<NewTaskForm {...props} />);
    expect(screen.getByText("task.dependencies")).toBeInTheDocument();
    expect(screen.queryByTestId(/^dependency-row-/)).not.toBeInTheDocument();
    view.unmount();
    const navigator = createTestSidebarNavigator();
    render(
      <NewTaskForm
        {...props}
        initialPreparedDependency={preparedDependency("blocks", "00000000-0000-4000-8000-000000002006")}
        navigator={navigator}
      />,
    );
    fireEvent.click(screen.getByTestId("dependency-row-00000000-0000-4000-8000-000000002006"));
    expect(navigator.push).toHaveBeenCalledWith({
      kind: "taskDetail",
      taskID: "00000000-0000-4000-8000-000000002006",
    });
    fireEvent.click(screen.getByTestId("dependency-remove-00000000-0000-4000-8000-000000002006"));
    expect(
      screen.queryByTestId("dependency-row-00000000-0000-4000-8000-000000002006"),
    ).not.toBeInTheDocument();
  });

  it("pushes a stacked child without an unsaved-parent relationship and captures the complete Draft", () => {
    loadAttachedCatalog();
    const registerCapture = vi.fn<SidebarPageNavigator["registerCapture"]>(() => () => undefined);
    const navigator = createTestSidebarNavigator({ registerCapture });
    render(<NewTaskForm {...props} navigator={navigator} />);
    fireEvent.change(screen.getByRole("textbox", { name: "task.name" }), {
      target: { value: "Parent title" },
    });
    fireEvent.change(screen.getByRole("textbox", { name: "task.body" }), {
      target: { value: "Parent body" },
    });
    fireEvent.change(screen.getByRole("textbox", { name: "task.sourceURL" }), {
      target: { value: "original ticket text" },
    });
    fireEvent.click(screen.getByTestId("dependency-add-blocks"));
    fireEvent.click(screen.getByRole("button", { name: "task.dependenciesCreateTask" }));

    expect(navigator.push).toHaveBeenCalledWith({
      boardQueryWorkflowID: "workflow-1",
      initialSourceWorkspaceID: "source",
      kind: "newTask",
      parentReturnDirection: "blocks",
      projectID: "project-1",
      workflowID: "workflow-1",
    });
    const capture = registerCapture.mock.lastCall?.[0];
    if (capture === undefined) throw new Error("Expected New Task Draft capture.");
    expect(capture()).toEqual({
      formValues: {
        body: "Parent body",
        sourceURL: "original ticket text",
        sourceWorkspaceID: "source",
        title: "Parent title",
      },
      preparedDependencies: [],
      selectedLabelIDs: [],
    });
  });

  it("restores the authored Draft with picker state closed and recomputes validation on submission", async () => {
    loadAttachedCatalog();
    state.labels = undefined;
    const retainedState = {
      formValues: {
        body: "Body",
        sourceURL: "arbitrary source text",
        sourceWorkspaceID: "source",
        title: "",
      },
      preparedDependencies: [preparedDependency("blocked-by", "task-restored")],
      selectedLabelIDs: ["label-restored"],
    };
    const view = render(<NewTaskForm {...props} retainedState={retainedState} />);
    expect(screen.getByRole("textbox", { name: "task.name" })).toHaveValue("");
    expect(screen.getByRole("textbox", { name: "task.body" })).toHaveValue("Body");
    expect(screen.getByRole("textbox", { name: "task.sourceURL" })).toHaveValue("arbitrary source text");
    expect(screen.getByTestId("dependency-row-task-restored")).toBeInTheDocument();
    expect(screen.queryByText("form.required")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "task.create" })).toBeDisabled();
    state.labels = { labels: [{ id: "label-restored", name: "Restored" }] };
    view.rerender(<NewTaskForm {...props} retainedState={retainedState} />);
    fireEvent.click(screen.getByRole("button", { name: "task.create" }));
    expect(await screen.findByText("form.required")).toBeInTheDocument();
    fireEvent.change(screen.getByRole("textbox", { name: "task.name" }), { target: { value: "Task" } });
    fireEvent.click(screen.getByRole("button", { name: "task.create" }));
    await waitFor(() => {
      expect(state.create).toHaveBeenCalledWith(
        expect.objectContaining({
          labelIDs: ["label-restored"],
          sourceURL: "arbitrary source text",
        }),
      );
    });
  });

  it("submits every prepared relationship atomically and returns through one Back operation", async () => {
    loadAttachedCatalog();
    const navigator = createTestSidebarNavigator();
    render(
      <NewTaskForm
        {...props}
        navigator={navigator}
        retainedState={{
          formValues: { body: "", sourceURL: "", sourceWorkspaceID: "source", title: "" },
          preparedDependencies: [
            preparedDependency("blocks", "00000000-0000-4000-8000-000000002006"),
            preparedDependency("blocked-by", "00000000-0000-4000-8000-000000002008"),
          ],
          selectedLabelIDs: [],
        }}
      />,
    );
    fireEvent.change(screen.getByRole("textbox", { name: "task.name" }), {
      target: { value: "Task" },
    });
    fireEvent.click(screen.getByRole("button", { name: "task.create" }));
    await waitFor(() => {
      expect(state.create).toHaveBeenCalledWith(
        expect.objectContaining({
          dependencyIntents: [
            { relatedTaskID: "00000000-0000-4000-8000-000000002006", newTaskRole: "blocker" },
            { relatedTaskID: "00000000-0000-4000-8000-000000002008", newTaskRole: "blocked" },
          ],
        }),
      );
    });
    expect(navigator.back).toHaveBeenCalledTimes(1);
    expect(navigator.close).not.toHaveBeenCalled();
    expect(navigator.replace).not.toHaveBeenCalled();
  });

  it("stages searched dependencies through the 49→50 limit and cannot select a 51st", async () => {
    loadAttachedCatalog();
    state.searchResults = [
      candidate("00000000-0000-4000-8000-000000000049"),
      candidate("00000000-0000-4000-8000-000000000050"),
      candidate("00000000-0000-4000-8000-000000000051"),
    ];
    const user = userEvent.setup({ delay: null });
    render(
      <NewTaskForm
        {...props}
        retainedState={{
          formValues: { body: "", sourceURL: "", sourceWorkspaceID: "source", title: "" },
          preparedDependencies: Array.from({ length: 48 }, (_, index) =>
            preparedDependency("blocked-by", `00000000-0000-4000-8000-${String(index).padStart(12, "0")}`),
          ),
          selectedLabelIDs: [],
        }}
      />,
    );
    await user.click(screen.getByTestId("dependency-add-blocked-by"));
    await user.click(screen.getByTestId("dependency-candidate-00000000-0000-4000-8000-000000000049"));
    expect(
      screen.getByTestId("dependency-candidate-00000000-0000-4000-8000-000000000050"),
    ).toBeInTheDocument();
    await user.click(screen.getByTestId("dependency-candidate-00000000-0000-4000-8000-000000000050"));
    expect(screen.getByTestId("dependency-row-00000000-0000-4000-8000-000000000049")).toBeInTheDocument();
    expect(screen.getByTestId("dependency-row-00000000-0000-4000-8000-000000000050")).toBeInTheDocument();
    expect(
      screen.queryByTestId("dependency-candidate-00000000-0000-4000-8000-000000000051"),
    ).not.toBeInTheDocument();
    expect(screen.getByTestId("dependency-add-blocked-by")).toBeDisabled();
  });

  it("returns an active stacked child summary with backlog status and keeps Back available while pending", async () => {
    loadAttachedCatalog();
    const navigator = createTestSidebarNavigator();
    render(<NewTaskForm {...props} navigator={navigator} parentReturnDirection="blocked-by" />);
    fireEvent.change(screen.getByRole("textbox", { name: "task.name" }), {
      target: { value: "Child" },
    });
    fireEvent.click(screen.getByRole("button", { name: "task.create" }));
    await waitFor(() => {
      expect(navigator.back).toHaveBeenCalledWith({
        kind: "newTaskCreated",
        direction: "blocked-by",
        task: {
          id: "00000000-0000-4000-8000-000000002002",
          shortID: "KENT-42",
          status: {
            kind: "backlog",
            nodeIDs: [],
            attentionTypes: [],
          },
          title: "Task",
          workflowID: "workflow-1",
        },
      });
    });
  });

  it("completes accepted creation after leaving without following stale parent navigation", async () => {
    loadAttachedCatalog();
    const response = deferred<Awaited<ReturnType<ApiService["createTask"]>>>();
    state.create.mockReturnValueOnce(response.promise);
    const back = vi.fn<SidebarPageNavigator["back"]>(() => "accepted");
    const navigator = createTestSidebarNavigator({ back });
    const onCreated = vi.fn();
    const view = render(
      <NewTaskForm
        {...props}
        navigator={navigator}
        onCreated={onCreated}
        parentReturnDirection="blocked-by"
      />,
    );
    fireEvent.change(screen.getByRole("textbox", { name: "task.name" }), { target: { value: "Child" } });
    fireEvent.click(screen.getByRole("button", { name: "task.create" }));
    await waitFor(() => {
      expect(state.create).toHaveBeenCalledTimes(1);
    });
    view.unmount();
    back.mockReturnValue("stale");
    await act(async () => {
      response.resolve({
        id: "00000000-0000-4000-8000-000000002002",
        shortID: "KENT-42",
        title: "Child",
        workflowID: "workflow-1",
      });
    });
    await waitFor(() => {
      expect(navigator.back).toHaveBeenCalledTimes(1);
    });
    expect(onCreated).not.toHaveBeenCalled();
  });

  it("presents reciprocal rejection as product copy and preserves authored dependencies", async () => {
    loadAttachedCatalog();
    state.searchResults = [candidate("00000000-0000-4000-8000-000000002010")];
    state.create.mockRejectedValueOnce(
      new WorkflowTaskDependencyError(
        new RpcError({
          code: "task_dependency",
          message: "workflow task dependency error: reciprocal_dependency",
          method: "test.create",
        }),
        {
          reason: "reciprocal_dependency",
          blockerTaskID: "00000000-0000-4000-8000-000000002002",
          blockedTaskID: "00000000-0000-4000-8000-000000002010",
          missingTaskID: null,
          currentCount: null,
          limit: null,
        },
      ),
    );
    const user = userEvent.setup({ delay: null });
    render(
      <NewTaskForm
        {...props}
        retainedState={{
          formValues: { body: "Keep body", sourceURL: "", sourceWorkspaceID: "source", title: "Keep title" },
          preparedDependencies: [preparedDependency("blocks", "00000000-0000-4000-8000-000000002010")],
          selectedLabelIDs: [],
        }}
      />,
    );
    const addDependency = screen.getByTestId("dependency-add-blocked-by");
    await user.click(addDependency);
    await user.click(screen.getByTestId("dependency-candidate-00000000-0000-4000-8000-000000002010"));
    fireEvent.submit(addDependency);
    await waitFor(() => {
      expect(state.statusPush).toHaveBeenCalledTimes(1);
    });
    expect(state.loggerAppend.mock.lastCall?.[2]).toHaveProperty("error");
    expect(state.loggerAppend.mock.lastCall?.[2]).toHaveProperty("reason", "reciprocal_dependency");
    expect(screen.getAllByTestId("dependency-row-00000000-0000-4000-8000-000000002010")).toHaveLength(2);
    const [removeDependency] = screen.getAllByTestId(
      "dependency-remove-00000000-0000-4000-8000-000000002010",
    );
    if (removeDependency === undefined) throw new Error("Expected a removable prepared dependency.");
    await user.click(removeDependency);
    fireEvent.submit(addDependency);
    await waitFor(() => {
      expect(state.statusDismiss).toHaveBeenCalledTimes(2);
    });
  });

  it("submits Project-scoped creation without inventing a Workflow selection", async () => {
    loadCatalog();
    loadExact({ kind: "not_attached" });
    render(<NewTaskForm {...props} boardQueryWorkflowID={undefined} workflowID={undefined} />);

    fireEvent.change(screen.getByRole("textbox", { name: "task.name" }), {
      target: { value: "Project-scoped task" },
    });
    fireEvent.click(screen.getByRole("button", { name: "task.create" }));

    await waitFor(() => {
      expect(state.create).toHaveBeenCalledWith({
        body: "",
        dependencyIntents: [],
        labelIDs: [],
        projectID: "project-1",
        sourceWorkspaceID: "default",
        title: "Project-scoped task",
      });
    });
  });
});

function preparedDependency(direction: TaskDependencyDirection, taskID: string): PreparedTaskDependency {
  return {
    direction,
    taskID,
    shortID: taskID,
    title: taskID,
    workflowID: "workflow-1",
    status: {
      kind: "backlog",
      nodeIDs: [],
      attentionTypes: [],
    },
  };
}

function candidate(taskID: string): TaskSearchResult {
  const dependency = preparedDependency("blocked-by", taskID);
  return {
    key: taskID,
    group: {
      totalHitCount: 1,
      hits: [
        {
          ordinal: 1,
          source: { kind: "title" },
          literal: { before: "", match: taskID, after: "", leftTruncated: false, rightTruncated: false },
        },
      ],
      ...dependency,
    },
  };
}
