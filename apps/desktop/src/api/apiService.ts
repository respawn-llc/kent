import type { AttentionNotificationLifecycle } from "./attentionNotifications";
import type { SpeechAvailable } from "./speech";
import type * as Stream from "effect/Stream";
import type { ProjectObservation } from "./projectEvents";
import type {
  BoardNodeCardsInput,
  PromptAnswerBatchInput,
  PromptAnswerBatchResponse,
  TaskEditInput,
  TaskMoveInput,
  TaskResumeInput,
  TaskStartInput,
  TaskMutationInput,
  ProjectTaskGroupCountsInput,
  TaskListInput,
  WorkflowCreateAndLinkInput,
  WorkflowCreateInput,
  WorkflowDeleteInput,
  WorkflowGraphDeriveWiringInput,
  WorkflowGraphSaveInput,
  WorkflowGraphSavePreviewInput,
  WorkflowGraphValidateDraftInput,
  WorkflowListInput,
  WorkflowProjectLinkInput,
  WorkflowScriptPathValidateInput,
} from "./clientInputs";
import type {
  ActivityPage,
  AttentionPage,
  BindingPlan,
  BoardNodeCardsPage,
  CommentPage,
  CreatedTaskSummary,
  PendingAsk,
  ProjectMutationBinding,
  ProjectDeleteResponse,
  ProjectEdit,
  ProjectMutationResponse,
  ProjectWorkspaceAttachResponse,
  ProjectWorkspaceResult,
  ProjectPage,
  ProjectWorkflowLink,
  ServerReadiness,
  SessionCatalogPage,
  SessionCategory,
  TaskAttention,
  TaskApproveResponse,
  TaskComment,
  TaskDetail,
  TaskDeleteResponse,
  TaskDependencyDirection,
  TaskDependencyListResponse,
  TaskDependencyMutationResponse,
  TaskMoveResponse,
  TaskResumeResponse,
  TaskMovePreviewResponse,
  TaskStartResponse,
  WorkflowBoard,
  WorkflowDefinition,
  WorkflowDeleteImpact,
  WorkflowDeleteResponse,
  WorkflowDerivedWiring,
  WorkflowGraphSavePreview,
  WorkflowGraphSaveResult,
  WorkflowGraphValidateDraftResult,
  WorkflowPage,
  WorkflowRecord,
  WorkflowValidation,
  WorkspaceCatalogPage,
  WorkspaceUnlinkResponse,
} from "./models";
import type {
  ProjectLabel,
  ProjectLabelCatalog,
  ProjectTaskGroupCounts,
  TaskLabelAssignment,
  TaskListPage,
} from "./workflowLabels";
import type { BoardFilter } from "./workflowBoardFilters";
import type { SetupOperationID } from "./setupOperationID";
import type * as worktree from "./schemas/worktree";
import type { WorktreeSetupEventHandler } from "./worktreeSetup";
import type {
  CreateSuccess,
  CreateTargetResolveSuccess,
  DeleteSuccess,
  ScheduledAcknowledgement,
  SelectorResolveSuccessValid as SelectorResolveSuccess,
  StatusSuccess,
} from "@app/server-api-contract/gen/kent/api/worktree/worktree_pb";
import type { WorkflowProjectEventHandler } from "./workflowProjectEvents";
import type { TaskSearchInput, TaskSearchResponse } from "./taskSearch";
import type { ChatApi } from "./chat";
import type { PendingPrompt } from "./promptModels";
import type { DesktopProcess, ProcessObservationError, ProcessScope } from "./processes";
import type { SubscriptionConnection, SubscriptionBinding, SubscriptionUsage } from "./subscriptionUsage";

export type ApiSubscription = Readonly<{
  close(): void;
}>;

export type SessionLinkResolution =
  Readonly<{ kind: "resolved"; projectID: string; sessionID: string }> | Readonly<{ kind: "unavailable" }>;

export interface ApiService {
  speechAvailability(): Promise<SpeechAvailable | null>;
  getSubscriptionConnections(): Promise<readonly SubscriptionConnection[]>;
  getSubscriptionBinding(sessionID: string): Promise<SubscriptionBinding | null>;
  getSubscriptionUsage(connectionID: string): Promise<SubscriptionUsage | null>;
  readonly chat: ChatApi;

  observeProcesses(target: ProcessScope): Stream.Stream<readonly DesktopProcess[], ProcessObservationError>;
  killProcess(processID: string): Promise<void>;
  getReadiness(): Promise<ServerReadiness>;
  resolveSessionLink(sessionID: string): Promise<SessionLinkResolution>;
  listProjects(pageToken: string | null): Promise<ProjectPage>;
  listSessionPage(projectID: string, category: SessionCategory, offset: number): Promise<SessionCatalogPage>;
  listWorkspaces(projectID: string, offset: number): Promise<WorkspaceCatalogPage>;
  getProjectWorkspace(
    projectID: string,
    selector: Readonly<{ workspaceID: string } | { workspaceRoot: string }>,
  ): Promise<ProjectWorkspaceResult>;
  getProjectEdit(projectID: string): Promise<ProjectEdit>;
  planWorkspace(path: string): Promise<BindingPlan>;
  createProject(
    displayName: string,
    projectKey: string,
    workspaceRoot: string,
  ): Promise<ProjectMutationBinding>;
  attachWorkspace(projectID: string, workspaceRoot: string): Promise<ProjectWorkspaceAttachResponse>;
  updateProject(projectID: string, displayName: string, projectKey?: string): Promise<void>;
  setDefaultWorkspace(projectID: string, workspaceID: string): Promise<ProjectMutationResponse>;
  unlinkWorkspace(projectID: string, workspaceID: string): Promise<WorkspaceUnlinkResponse>;
  deleteProject(projectID: string): Promise<ProjectDeleteResponse>;
  listProjectLabels(projectID: string): Promise<ProjectLabelCatalog>;
  createProjectLabel(projectID: string, name: string): Promise<ProjectLabel>;
  reorderProjectLabels(projectID: string, labelIDs: readonly string[]): Promise<ProjectLabelCatalog>;
  renameProjectLabel(projectID: string, labelID: string, name: string): Promise<ProjectLabel>;
  deleteProjectLabel(projectID: string, labelID: string): Promise<string>;
  getTaskLabels(taskID: string): Promise<TaskLabelAssignment>;
  updateTaskLabels(
    taskID: string,
    addLabelIDs: readonly string[],
    removeLabelIDs: readonly string[],
  ): Promise<TaskLabelAssignment>;
  getBoard(projectID: string, workflowID: string | undefined, filter: BoardFilter): Promise<WorkflowBoard>;
  getWorkflow(workflowID: string): Promise<WorkflowDefinition>;
  listWorkflows(input?: WorkflowListInput): Promise<WorkflowPage>;
  createWorkflow(input: WorkflowCreateInput): Promise<WorkflowRecord>;
  createAndLinkWorkflowToProject(
    input: WorkflowCreateAndLinkInput,
  ): Promise<Readonly<{ workflow: WorkflowRecord }>>;
  linkWorkflowToProject(input: WorkflowProjectLinkInput): Promise<ProjectWorkflowLink>;
  validateWorkflow(
    workflowID: string,
    mode: "draft" | "task_creation" | "execution",
  ): Promise<WorkflowValidation>;
  validateWorkflowScriptPath(input: WorkflowScriptPathValidateInput): Promise<WorkflowValidation>;
  validateWorkflowGraphDraft(
    input: WorkflowGraphValidateDraftInput,
  ): Promise<WorkflowGraphValidateDraftResult>;
  deriveWorkflowGraphWiring(input: WorkflowGraphDeriveWiringInput): Promise<WorkflowDerivedWiring>;
  previewWorkflowGraphSave(input: WorkflowGraphSavePreviewInput): Promise<WorkflowGraphSavePreview>;
  saveWorkflowGraph(input: WorkflowGraphSaveInput): Promise<WorkflowGraphSaveResult>;
  previewWorkflowDelete(workflowID: string): Promise<WorkflowDeleteImpact>;
  deleteWorkflow(input: WorkflowDeleteInput): Promise<WorkflowDeleteResponse>;
  listProjectWorkflowLinks(projectID: string): Promise<readonly ProjectWorkflowLink[]>;
  listBoardNodeCards(input: BoardNodeCardsInput): Promise<BoardNodeCardsPage>;
  listAttention(pageToken: string | null): Promise<AttentionPage>;
  listTaskAttention(taskID: string): Promise<TaskAttention>;
  createTask(input: TaskMutationInput): Promise<CreatedTaskSummary>;
  addTaskDependency(blockerTaskID: string, blockedTaskID: string): Promise<TaskDependencyMutationResponse>;
  removeTaskDependency(blockerTaskID: string, blockedTaskID: string): Promise<TaskDependencyMutationResponse>;
  listTaskDependencies(
    taskID: string,
    direction?: TaskDependencyDirection,
  ): Promise<TaskDependencyListResponse>;
  listTasks(input: TaskListInput): Promise<TaskListPage>;
  getProjectTaskGroupCounts(input: ProjectTaskGroupCountsInput): Promise<ProjectTaskGroupCounts>;
  searchTasks(input: TaskSearchInput, signal?: AbortSignal): Promise<TaskSearchResponse>;
  updateTask(input: TaskEditInput): Promise<string>;
  startTask(input: TaskStartInput): Promise<TaskStartResponse>;
  moveTask(input: TaskMoveInput): Promise<TaskMoveResponse>;
  previewMoveTask(taskID: string, targetNodeID: string): Promise<TaskMovePreviewResponse>;
  interruptTask(taskID: string, sessionID?: string): Promise<void>;
  resumeTask(input: TaskResumeInput): Promise<TaskResumeResponse>;
  approveApproval(approvalID: string): Promise<TaskApproveResponse>;
  deleteTask(taskID: string): Promise<TaskDeleteResponse>;
  getTask(taskID: string): Promise<TaskDetail>;
  listTaskActivity(taskID: string, offset: number): Promise<ActivityPage>;
  listTaskComments(taskID: string, offset: number): Promise<CommentPage>;
  addComment(taskID: string, body: string): Promise<TaskComment>;
  replaceComment(commentID: string, body: string): Promise<void>;
  deleteComment(commentID: string): Promise<void>;
  answerPromptBatch(input: PromptAnswerBatchInput): Promise<PromptAnswerBatchResponse>;
  listPendingAsks(sessionID: string): Promise<readonly PendingAsk[]>;
  listPendingPrompts(sessionID: string): Promise<readonly PendingPrompt[]>;
  subscribeProject(projectID: string): Stream.Stream<ProjectObservation>;
  subscribeWorkflow(workflowID: string, handler: WorkflowProjectEventHandler): ApiSubscription;
  subscribeAttentionNotifications(
    reportOverflow: () => Promise<void>,
  ): Stream.Stream<AttentionNotificationLifecycle>;
  getWorktreeStatus(sessionID: string): Promise<StatusSuccess>;
  listWorktrees(scope: worktree.WorktreeScope): Promise<worktree.WorktreeList>;
  resolveWorktreeSelector(sessionID: string, selector: string): Promise<SelectorResolveSuccess>;
  resolveWorktreeCreateTarget(
    scope: worktree.WorktreeScope,
    target: string,
  ): Promise<CreateTargetResolveSuccess>;
  previewWorktreeDelete(
    scope: worktree.WorktreeScope,
    selector: string,
  ): Promise<worktree.WorktreeDeletePreview>;
  createWorktree(input: worktree.WorktreeCreateInput): Promise<CreateSuccess>;
  switchWorktree(
    sessionID: string,
    operation: worktree.WorktreeTransition,
  ): Promise<ScheduledAcknowledgement>;
  deleteWorktree(
    scope: worktree.WorktreeScope,
    preview: worktree.WorktreeDeletePreview,
    confirmation: worktree.WorktreeDeleteConfirmationChoice,
  ): Promise<DeleteSuccess>;
  subscribeWorktreeSetup(
    setupOperationID: SetupOperationID,
    handler: WorktreeSetupEventHandler,
  ): ApiSubscription;
}
