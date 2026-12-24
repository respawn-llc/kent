import {
  canonicalBoardFilter,
  defaultBoardNodeCardsSort,
  nonBlankString,
  type BoardFilterInput,
  type BoardNodeCardsSort,
  type ChatTranscriptCommittedRow,
  type SessionCategory,
  type WorkflowTaskListSort,
  type WorktreeScope,
  type ProcessScope,
} from "@/api";

const attentionKey = ["attention"] as const;
export type WorktreeListReadOwner = "sidebar" | "chat-label";

function boardFilterKey(filter: BoardFilterInput): readonly string[] {
  const canonical = canonicalBoardFilter(filter);
  const label = canonical.labelFilter;
  switch (label.kind) {
    case "none":
    case "unlabeled":
      return [label.kind, "dependency", dependencyFilterKey(canonical.dependencyFilter)];
    case "named":
      return [
        label.kind,
        label.mode,
        "included",
        ...label.labelIDs,
        "excluded",
        ...label.excludedLabelIDs,
        "dependency",
        dependencyFilterKey(canonical.dependencyFilter),
      ];
  }
}

function dependencyFilterKey(filter: boolean | null): string {
  return filter === null ? "dependency:null" : filter ? "dependency:true" : "dependency:false";
}

function worktreeFact(value: string, requireTrimmed = false): string {
  const parsed = nonBlankString.safeParse(value);
  if (!parsed.success || (requireTrimmed && value !== parsed.data))
    throw new TypeError("Worktree query fact is invalid.");
  return value;
}

const worktreeOperationKey = (
  sessionID: string,
  kind: "create-target-resolution" | "selector-resolution" | "delete-preview",
  value: string,
) => ["worktree", worktreeFact(sessionID), kind, value] as const;

export const queryKeys = {
  speechAvailability: ["speech", "availability"],
  subscriptionCatalog: () => ["subscription", "catalog"] as const,
  subscriptionBinding: (sessionID: string) => ["subscription", "binding", sessionID] as const,
  subscriptionUsage: (connectionID: string) => ["subscription", "usage", connectionID] as const,
  startup: ["startup"],
  readiness: ["startup", "readiness"],
  projects: ["projects"],
  allProjectEdits: ["project-edit"],
  projectEdit: (projectID: string) => ["project-edit", projectID],
  allProjectCatalogs: ["project-catalog"],
  projectCatalog: (projectID: string) => ["project-catalog", projectID],
  projectSessionCatalogs: (projectID: string) => ["project-catalog", projectID, "sessions"],
  projectSessionCatalog: (projectID: string, category: SessionCategory) => [
    "project-catalog",
    projectID,
    "sessions",
    category,
  ],
  projectWorkspaceCatalog: (projectID: string) => ["project-catalog", projectID, "workspaces"],
  projectWorkspace: (projectID: string, workspaceID: string) => [
    "project-catalog",
    projectID,
    "workspace",
    workspaceID,
  ],
  attention: attentionKey,
  allAttention: attentionKey,
  allBoards: ["board"],
  allWorkflows: ["workflow"],
  allWorkflowDefinitions: ["workflow-definition"],
  allWorkflowValidations: ["workflow-validation"],
  allWorkflowGraphLayouts: ["workflow-graph-layout"],
  allProjectWorkflowLinks: ["project-workflow-links"],
  allTasks: ["task"],
  allTaskLists: ["task-list"],
  allTaskSearches: ["task-search"],
  globalTaskSearches: ["task-search", null],
  allBoardNodeCards: ["board-node-cards"],
  allProjectLabels: ["project-labels"],
  allTaskLabels: ["task-labels"],
  allActivity: ["activity"],
  allComments: ["comments"],
  allPendingAsks: ["pending-asks"],
  allProcesses: ["processes"],
  chatMainView: (sessionID: string) => ["chat", sessionID, "main-view"] as const,
  viewedImage: (sessionID: string, locator: ChatTranscriptCommittedRow["locator"]) =>
    ["chat", sessionID, "viewed-image", locator.eventSequence.toString(), locator.rowOrdinal] as const,
  viewedPDF: (sessionID: string, target: Readonly<{ path: string; basePath: string | null }>) =>
    ["chat", sessionID, "viewed-pdf", target.basePath, target.path] as const,
  boardWorkflowRoot: (projectID: string, workflowID: string | undefined) => ["board", projectID, workflowID],
  projectBoardsRoot: (projectID: string) => ["board", projectID],
  board: (projectID: string, workflowID: string | undefined, filter: BoardFilterInput) => [
    "board",
    projectID,
    workflowID,
    ...boardFilterKey(filter),
  ],
  workflows: (query: string) => ["workflow", query],
  workflowDefinition: (workflowID: string) => ["workflow-definition", workflowID],
  workflowDraftValidation: (
    workflowID: string,
    sourceVersion: number | null,
    version: number | null,
    metadataSignature: string | null,
  ) => ["workflow-draft-validation", workflowID, sourceVersion, version, metadataSignature],
  workflowDraftDerivedWiring: (
    workflowID: string,
    sourceVersion: number | null,
    graphSignature: string | null,
  ) => ["workflow-draft-derived-wiring", workflowID, sourceVersion, graphSignature],
  workflowValidation: (workflowID: string, mode: string) => ["workflow-validation", workflowID, mode],
  workflowScriptPathValidation: (workflowID: string, nodeID: string, scriptPath: string) => [
    "workflow-script-path-validation",
    workflowID,
    nodeID,
    scriptPath,
  ],
  workflowGraphLayout: (
    workflowID: string,
    version: number | null,
    valid: boolean | null,
    errors: readonly unknown[] | null,
  ) => ["workflow-graph-layout", workflowID, version, valid, errors],
  projectWorkflowLinks: (projectID: string | null) => ["project-workflow-links", projectID],
  projectTaskWorkflows: (projectID: string) => ["project-workflow-links", projectID, "task-list"],
  projectLabels: (projectID: string) => ["project-labels", projectID],
  taskLabels: (taskID: string) => ["task-labels", taskID],
  projectBoardNodeCardsRoot: (projectID: string) => ["board-node-cards", projectID],
  boardNodeCardsWorkflowRoot: (projectID: string, workflowID: string) => [
    "board-node-cards",
    projectID,
    workflowID,
  ],
  boardNodeCardsRoot: (projectID: string, workflowID: string, filter: BoardFilterInput) => [
    "board-node-cards",
    projectID,
    workflowID,
    ...boardFilterKey(filter),
  ],
  boardNodeCards: ({
    projectID,
    workflowID,
    nodeID,
    filter,
    sort = defaultBoardNodeCardsSort,
  }: Readonly<{
    projectID: string;
    workflowID: string;
    nodeID: string;
    filter: BoardFilterInput;
    sort?: BoardNodeCardsSort;
  }>) => [
    "board-node-cards",
    projectID,
    workflowID,
    ...boardFilterKey(filter),
    nodeID,
    sort.field,
    sort.direction,
  ],
  projectTaskListsRoot: (projectID: string) => ["task-list", projectID],
  projectTaskGroupCounts: (projectID: string) => ["task-list", projectID, "counts"],
  projectTaskGroupRoot: (projectID: string, group: "active" | "backlog" | "done") => [
    "task-list",
    projectID,
    "group",
    group,
  ],
  projectTaskGroup: (projectID: string, group: "active" | "backlog" | "done", sort: WorkflowTaskListSort) => [
    ...queryKeys.projectTaskGroupRoot(projectID, group),
    sort.field,
    sort.direction,
  ],
  projectTaskSearches: (projectID: string) => ["task-search", projectID],
  taskSearch: (projectID: string | null, query: string) => ["task-search", projectID, query],
  task: (taskID: string) => ["task", taskID],
  taskDependencies: (taskID: string, direction?: string) => ["task-dependencies", taskID, direction ?? null],
  taskAttention: (taskID: string) => ["task-attention", taskID],
  activity: (taskID: string) => ["activity", taskID],
  comments: (taskID: string) => ["comments", taskID],
  pendingAsks: (sessionID: string | null) => ["pending-asks", sessionID],
  processes: (scope: ProcessScope) =>
    scope.kind === "project"
      ? ["processes", scope.kind, scope.projectID]
      : ["processes", scope.kind, scope.projectID, scope.sessionID],
  worktreeStatus: (sessionID: string) => ["worktree", worktreeFact(sessionID), "status"] as const,
  worktreeList: (scope: WorktreeScope, owner: WorktreeListReadOwner = "sidebar") =>
    [
      "worktree",
      scope.kind === "session"
        ? { kind: scope.kind, sessionID: scope.sessionID }
        : { kind: scope.kind, projectID: scope.projectID, workspaceID: scope.workspaceID },
      "list",
      owner,
    ] as const,
  worktreeSelectorResolution: (sessionID: string, selector: string) =>
    worktreeOperationKey(sessionID, "selector-resolution", selector),
};
