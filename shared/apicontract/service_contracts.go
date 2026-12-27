package apicontract

import (
	"context"
	"io"

	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	capabilitypb "core/shared/protoapi/gen/kent/api/capability"
	chatpb "core/shared/protoapi/gen/kent/api/chat"
	chatcontextpb "core/shared/protoapi/gen/kent/api/chat_context"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	onboardingpb "core/shared/protoapi/gen/kent/api/onboarding"
	processpb "core/shared/protoapi/gen/kent/api/process"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	promptcommandpb "core/shared/protoapi/gen/kent/api/prompt_command"
	resourcepb "core/shared/protoapi/gen/kent/api/resource"
	runpromptpb "core/shared/protoapi/gen/kent/api/run_prompt"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	serverpb "core/shared/protoapi/gen/kent/api/server"
	sessionpb "core/shared/protoapi/gen/kent/api/session"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"
	speechpb "core/shared/protoapi/gen/kent/api/speech"
	taskimportpb "core/shared/protoapi/gen/kent/api/task_import"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	workflowpb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/serverapi"

	"google.golang.org/protobuf/types/known/emptypb"
)

// Interfaces in this package are in-process bindings for shared RPC routes.
// They intentionally describe method shapes only: no runtime handles,
// lifecycle orchestration, logging, timeout, or close policy belongs here.
type ApprovalViewService interface {
	ListPendingApprovalsBySession(ctx context.Context, req *promptpb.ListPendingRequest) (*promptpb.ListApprovalsSuccess, error)
}

type AskViewService interface {
	ListPendingAsksBySession(ctx context.Context, req *promptpb.ListPendingRequest) (*promptpb.ListQuestionsSuccess, error)
}

type AuthBootstrapService interface {
	GetBootstrapStatus(ctx context.Context, req *authpb.GetBootstrapStatusRequest) (*authpb.BootstrapStatus, error)
	StartBootstrap(ctx context.Context, req *authpb.StartBootstrapRequest) (*authpb.BootstrapStart, error)
	CompleteBootstrap(ctx context.Context, req *authpb.CompleteBootstrapRequest) (*authpb.BootstrapCompletion, error)
}

type ConnectionManagementService interface {
	GetConnections(ctx context.Context, req *authpb.GetConnectionsRequest) (*authpb.ConnectionCatalog, error)
	ConfigureConnection(ctx context.Context, req *authpb.ConfigureConnectionRequest) (*emptypb.Empty, error)
}

type AuthStatusService interface {
	GetStatus(ctx context.Context, req *authpb.GetStatusRequest) (*authpb.Status, error)
}

type CapabilityFactsService interface {
	GetFacts(ctx context.Context, req *capabilitypb.GetFactsRequest) (*capabilitypb.Facts, error)
}

type SpeechService interface {
	GetAvailability(context.Context, *emptypb.Empty) (*speechpb.Availability, error)
	Transcribe(context.Context, string, io.ReadCloser) *speechpb.UploadResult
}

type ChatContextService interface {
	GetChatContext(ctx context.Context, req *chatcontextpb.GetRequest) (*chatcontextpb.GetSuccess, error)
}

type ChatMutationService interface {
	Steer(ctx context.Context, req *chatpb.SteerRequest) (*chatpb.InputMutationSuccess, error)
	Queue(ctx context.Context, req *chatpb.QueueRequest) (*chatpb.InputMutationSuccess, error)
	Compact(ctx context.Context, req *chatpb.CompactRequest) (*chatpb.CompactionMutationSuccess, error)
	SetGoal(ctx context.Context, req *runtimepb.GoalSetRequest) (*runtimepb.GoalSetSuccess, error)
}

type PromptCommandCatalogService interface {
	GetPromptCommandCatalog(ctx context.Context, req *promptcommandpb.GetCatalogRequest) (*promptcommandpb.Catalog, error)
}

type OnboardingFinalizeService interface {
	Finalize(ctx context.Context, req *onboardingpb.FinalizeRequest) (*onboardingpb.FinalizeSuccess, error)
}

type ProcessControlService interface {
	KillProcess(ctx context.Context, req *processpb.KillRequest) (*emptypb.Empty, error)
	GetInlineOutput(ctx context.Context, req *processpb.InlineOutputRequest) (*processpb.InlineOutputSuccess, error)
}

type ProcessViewService interface {
	ListProcesses(ctx context.Context, req *processpb.ListRequest) (*processpb.ListSuccess, error)
	GetProcess(ctx context.Context, req *processpb.GetRequest) (*processpb.GetSuccess, error)
}

type ProcessObservationService interface {
	ObserveProcesses(context.Context, *processpb.ObserveRequest) (serverapi.ProcessObservationSubscription, error)
}

type ResourceService interface {
	ClaimResource(context.Context, *resourcepb.ClaimRequest) (*resourcepb.ClaimSuccess, error)
	ReleaseResource(context.Context, *resourcepb.ReleaseRequest) (*resourcepb.ReleaseSuccess, error)
	CancelResourceClaim(context.Context, *resourcepb.CancelRequest) (*resourcepb.CancelSuccess, error)
	ListResources(context.Context, *emptypb.Empty) (*resourcepb.ListSuccess, error)
	InspectResource(context.Context, *resourcepb.InspectRequest) (*resourcepb.InspectSuccess, error)
}

type ProjectViewService interface {
	ListProjects(ctx context.Context, req *projectpb.ProjectListRequest) (*projectpb.ProjectListSuccess, error)
	ListProjectHome(ctx context.Context, req *projectpb.ProjectHomeListRequest) (*projectpb.ProjectHomeListSuccess, error)
	ResolveProjectKey(ctx context.Context, req *projectpb.ResolveKeyRequest) (*projectpb.ResolveKeySuccess, error)
	ResolveProjectPath(ctx context.Context, req *projectpb.ResolvePathRequest) (*projectpb.ResolvePathSuccess, error)
	PlanWorkspaceBinding(ctx context.Context, req *projectpb.PlanWorkspaceBindingRequest) (*projectpb.PlanWorkspaceBindingSuccess, error)
	CreateProject(ctx context.Context, req *projectpb.CreateProjectRequest) (*projectpb.CreateProjectSuccess, error)
	GetProjectEdit(ctx context.Context, req *projectpb.ProjectEditGetRequest) (*projectpb.GetProjectEditSuccess, error)
	UpdateProject(ctx context.Context, req *projectpb.UpdateProjectRequest) (*projectpb.UpdateProjectSuccess, error)
	SetDefaultWorkspace(ctx context.Context, req *projectpb.SetDefaultWorkspaceRequest) (*projectpb.SetDefaultWorkspaceSuccess, error)
	ListProjectWorkspaces(ctx context.Context, req *projectpb.ProjectWorkspaceListRequest) (*projectpb.ListProjectWorkspacesSuccess, error)
	GetProjectWorkspace(ctx context.Context, req *projectpb.GetProjectWorkspaceRequest) (*projectpb.GetProjectWorkspaceSuccess, error)
	UnlinkWorkspaceFromProject(ctx context.Context, req *projectpb.UnlinkWorkspaceRequest) (*projectpb.UnlinkWorkspaceSuccess, error)
	DeleteProject(ctx context.Context, req *projectpb.DeleteProjectRequest) (*projectpb.DeleteProjectSuccess, error)
	AttachWorkspaceToProject(ctx context.Context, req *projectpb.AttachWorkspaceRequest) (*projectpb.AttachWorkspaceSuccess, error)
	RebindWorkspace(ctx context.Context, req *projectpb.RebindWorkspaceRequest) (*projectpb.RebindWorkspaceSuccess, error)
	ListSessionPage(ctx context.Context, req *projectpb.SessionPageRequest) (*projectpb.SessionPageSuccess, error)
}

type AttentionNotificationService interface {
	SubscribeAttentionNotifications(ctx context.Context, req *emptypb.Empty) (AttentionNotificationSubscription, error)
	SubscribeSessionAttentionNotifications(ctx context.Context, req *attentionpb.SubscribeRequest) (serverapi.SessionAttentionNotificationSubscription, error)
}

type AttentionNotificationSubscription interface {
	Next(context.Context) (*taskpb.AttentionNotificationEvent, error)
	Close() error
}

type PromptControlService interface {
	AnswerPromptBatch(ctx context.Context, req *promptpb.AnswerBatchRequest) (*promptpb.AnswerBatchSuccess, error)
	SubscribeFollowUp(ctx context.Context, req *promptpb.FollowUpWatchRequest) (serverapi.PromptFollowUpSubscription, error)
}

type RunPromptService interface {
	RunPrompt(ctx context.Context, req *runpromptpb.Request, progress serverapi.RunPromptProgressSink) (*runpromptpb.Success, error)
}

type TaskImportService interface {
	ImportTasks(ctx context.Context, req *taskimportpb.Request, progress serverapi.TaskImportProgressSink) (*taskimportpb.Success, error)
}

type ServerStatusService interface {
	GetReadiness(ctx context.Context, req *emptypb.Empty) (*serverpb.GetReadinessSuccess, error)
	GetUpdateStatus(ctx context.Context, req *emptypb.Empty) (*serverpb.GetUpdateStatusSuccess, error)
}

type RuntimeControlService interface {
	SetSessionName(ctx context.Context, req *runtimepb.SetSessionNameRequest) error
	ReportOperatorFeedback(ctx context.Context, req *transcriptpb.ReportOperatorFeedbackRequest) error
	SubmitUserTurn(ctx context.Context, req *runtimepb.SubmitUserTurnRequest) (*runtimepb.SubmitUserTurnSuccess, error)
	CompactContext(ctx context.Context, req *runtimepb.CompactContextRequest) error
	RecordPromptHistory(ctx context.Context, req *promptpb.RecordHistoryRequest) error
	ShowGoal(ctx context.Context, req *runtimepb.GoalShowRequest) (*runtimepb.GoalShowSuccess, error)
	PauseGoal(ctx context.Context, req *runtimepb.GoalMutationRequest) (*runtimepb.GoalMutationSuccess, error)
	ResumeGoal(ctx context.Context, req *runtimepb.GoalMutationRequest) (*runtimepb.GoalMutationSuccess, error)
	CompleteGoal(ctx context.Context, req *runtimepb.GoalMutationRequest) (*runtimepb.GoalMutationSuccess, error)
	ClearGoal(ctx context.Context, req *runtimepb.GoalClearRequest) (*runtimepb.GoalMutationSuccess, error)
}

type RuntimePendingWorkService interface {
	ListPendingWork(ctx context.Context, req *runtimepb.ListPendingWorkRequest) (*runtimepb.ListPendingWorkSuccess, error)
	RemovePendingWork(ctx context.Context, req *runtimepb.RemovePendingWorkRequest) (*runtimepb.RemovePendingWorkSuccess, error)
}

type RuntimeLiveControlService interface {
	LiveSteer(ctx context.Context, req *runtimepb.LiveSteerRequest) (*runtimepb.LiveSteerSuccess, error)
	LiveStop(ctx context.Context, req *runtimepb.LiveStopRequest) (*runtimepb.LiveStopSuccess, error)
	LiveWait(ctx context.Context, req *runtimepb.LiveWaitRequest) (*runtimepb.LiveWaitSuccess, error)
	LiveWatch(ctx context.Context, req *promptpb.LiveWatchRequest) (*promptpb.LiveWatchSuccess, error)
}

type SessionTranscriptService interface {
	SubscribeSessionTranscript(ctx context.Context, req *transcriptpb.SubscribeRequest) (serverapi.TranscriptSubscription, error)
}

type GoalObservationService interface {
	SubscribeGoalObservation(ctx context.Context, req *runtimepb.GoalObserveRequest) (serverapi.GoalObservationSubscription, error)
}

type SessionLaunchService interface {
	PlanSession(ctx context.Context, req *sessionlaunchpb.SessionPlanRequest) (*sessionlaunchpb.SessionPlanSuccess, error)
}

type ChatSettingsService interface {
	ReadChatSettings(ctx context.Context, req *chatsettingspb.ReadRequest) (*chatsettingspb.ReadSuccess, error)
	MutateChatSettings(ctx context.Context, req *chatsettingspb.MutationRequest) (*chatsettingspb.MutationSuccess, error)
	SubscribeChatSettings(ctx context.Context, req *chatsettingspb.SubscribeRequest) (ChatSettingsSubscription, error)
}

type ChatSettingsSubscription interface {
	Next(context.Context) (*chatsettingspb.SettingsSnapshot, error)
	Close() error
}

type SessionLifecycleService interface {
	GetInitialInput(ctx context.Context, req *sessionlaunchpb.SessionInitialInputRequest) (*sessionlaunchpb.SessionInitialInputSuccess, error)
	PersistInputDraft(ctx context.Context, req *sessionlaunchpb.SessionPersistInputDraftRequest) (*emptypb.Empty, error)
	Promote(ctx context.Context, req *sessionlaunchpb.SessionPromoteRequest) (*emptypb.Empty, error)
	RetargetSessionWorkspace(ctx context.Context, req *sessionlaunchpb.SessionRetargetWorkspaceRequest) (*sessionlaunchpb.SessionRetargetWorkspaceSuccess, error)
	ResolveTransition(ctx context.Context, req *sessionlaunchpb.SessionResolveTransitionRequest) (*sessionlaunchpb.SessionDirective, error)
	ArchiveSession(ctx context.Context, req *sessionlaunchpb.SessionArchiveRequest) (*sessionlaunchpb.SessionArchiveSuccess, error)
	DeleteSession(ctx context.Context, req *sessionlaunchpb.SessionDeleteRequest) (*sessionlaunchpb.SessionDeleteSuccess, error)
}

type SessionViewService interface {
	GetSessionIdentityLocation(ctx context.Context, req *sessionpb.IdentityLocationRequest) (*sessionpb.IdentityLocationSuccess, error)
	GetPromptHistory(ctx context.Context, req *sessionpb.PromptHistoryRequest) (*sessionpb.PromptHistorySuccess, error)
	GetSessionMainView(ctx context.Context, req *sessionpb.MainViewRequest) (*sessionpb.MainViewSuccess, error)
	GetSessionTranscriptPage(ctx context.Context, req *transcriptpb.PageRequest) (*transcriptpb.PageSuccess, error)
	GetLatestCommittedAssistantFinalAnswer(ctx context.Context, req *transcriptpb.LatestFinalAnswerRequest) (*transcriptpb.LatestFinalAnswerSuccess, error)
	SubscribeQuestionHistory(ctx context.Context, req *sessionpb.QuestionHistorySubscribeRequest) (serverapi.QuestionHistorySubscription, error)
}

type WorktreeService interface {
	GetWorktreeStatus(ctx context.Context, req *worktreepb.StatusRequest) (*worktreepb.StatusSuccess, error)
	ListWorktrees(ctx context.Context, req *worktreepb.ListRequest) (*worktreepb.ListSuccess, error)
	ListWorkspaceWorktrees(ctx context.Context, req *worktreepb.WorkspaceListRequest) (*worktreepb.WorkspaceListSuccess, error)
	ResolveWorktreeSelector(ctx context.Context, req *worktreepb.SelectorResolveRequest) (*worktreepb.SelectorResolveSuccess, error)
	PreviewWorktreeDelete(ctx context.Context, req *worktreepb.DeletePreviewRequest) (*worktreepb.DeletePreviewSuccess, error)
	ResolveWorktreeCreateTarget(ctx context.Context, req *worktreepb.CreateTargetResolveRequest) (*worktreepb.CreateTargetResolveSuccess, error)
	CreateWorktree(ctx context.Context, req *worktreepb.CreateRequest) (*worktreepb.CreateSuccess, error)
	EnterWorktree(ctx context.Context, req *worktreepb.EnterRequest) (*worktreepb.ScheduledAcknowledgement, error)
	LeaveWorktree(ctx context.Context, req *worktreepb.LeaveRequest) (*worktreepb.ScheduledAcknowledgement, error)
	DeleteWorktree(ctx context.Context, req *worktreepb.DeleteRequest) (*worktreepb.DeleteSuccess, error)
	SubscribeWorktreeSetup(ctx context.Context, req *worktreepb.SetupSubscribeRequest) (WorktreeSetupSubscription, error)
}

type WorktreeSetupSubscription interface {
	Next(context.Context) (*worktreepb.SetupEvent, error)
	Close() error
}

type WorkflowEventSubscription interface {
	Next(context.Context) (*workflowpb.ProjectEvent, error)
	Close() error
}

type WorkflowService interface {
	CreateWorkflow(ctx context.Context, req *workflowpb.CreateRequest) (*workflowpb.CreateSuccess, error)
	CreateAndLinkWorkflowToProject(ctx context.Context, req *workflowpb.CreateAndLinkProjectRequest) (*workflowpb.CreateAndLinkProjectSuccess, error)
	UpdateWorkflow(ctx context.Context, req *workflowpb.UpdateRequest) (*workflowpb.GetSuccess, error)
	ListWorkflows(ctx context.Context, req *workflowpb.ListRequest) (*workflowpb.ListSuccess, error)
	GetWorkflow(ctx context.Context, req *workflowpb.GetRequest) (*workflowpb.GetSuccess, error)
	LinkWorkflowToProject(ctx context.Context, req *workflowpb.LinkProjectRequest) (*workflowpb.LinkProjectSuccess, error)
	ListProjectWorkflowLinks(ctx context.Context, req *workflowpb.ListProjectLinksRequest) (*workflowpb.ListProjectLinksSuccess, error)
	SetDefaultProjectWorkflowLink(ctx context.Context, req *workflowpb.SetDefaultProjectLinkRequest) (*workflowpb.SetDefaultProjectLinkSuccess, error)
	UnlinkWorkflowFromProject(ctx context.Context, req *workflowpb.UnlinkProjectRequest) (*workflowpb.UnlinkProjectSuccess, error)
	PreviewWorkflowDelete(ctx context.Context, req *workflowpb.DeletePreviewRequest) (*workflowpb.DeletePreviewSuccess, error)
	DeleteWorkflow(ctx context.Context, req *workflowpb.DeleteRequest) (*workflowpb.DeleteSuccess, error)
	ValidateWorkflow(ctx context.Context, req *workflowpb.ValidateRequest) (*workflowpb.ValidateResponse, error)
	ValidateWorkflowScriptPath(ctx context.Context, req *workflowpb.ScriptPathValidateRequest) (*workflowpb.ValidateResponse, error)
	ValidateWorkflowGraphDraft(ctx context.Context, req *workflowpb.GraphValidateDraftRequest) (*workflowpb.GraphValidateDraftSuccess, error)
	DeriveWorkflowGraphWiring(ctx context.Context, req *workflowpb.GraphDeriveWiringRequest) (*workflowpb.GraphDeriveWiringSuccess, error)
	PreviewWorkflowGraphSave(ctx context.Context, req *workflowpb.GraphSavePreviewRequest) (*workflowpb.GraphSavePreviewSuccess, error)
	SaveWorkflowGraph(ctx context.Context, req *workflowpb.GraphSaveRequest) (*workflowpb.GraphSaveSuccess, error)
	CreateWorkflowProjectLabel(ctx context.Context, req *workflowpb.ProjectLabelCreateRequest) (*workflowpb.ProjectLabelCreateSuccess, error)
	ListWorkflowProjectLabels(ctx context.Context, req *workflowpb.ProjectLabelCatalogRequest) (*workflowpb.ProjectLabelCatalogSuccess, error)
	RenameWorkflowProjectLabel(ctx context.Context, req *workflowpb.ProjectLabelRenameRequest) (*workflowpb.ProjectLabelRenameSuccess, error)
	DeleteWorkflowProjectLabel(ctx context.Context, req *workflowpb.ProjectLabelDeleteRequest) (*workflowpb.ProjectLabelDeleteSuccess, error)
	ReorderWorkflowProjectLabels(ctx context.Context, req *workflowpb.ProjectLabelReorderRequest) (*workflowpb.ProjectLabelReorderSuccess, error)
	GetWorkflowTaskLabels(ctx context.Context, req *taskpb.LabelsGetRequest) (*taskpb.LabelsGetSuccess, error)
	UpdateWorkflowTaskLabels(ctx context.Context, req *taskpb.LabelsUpdateRequest) (*taskpb.LabelsUpdateSuccess, error)
	CreateWorkflowTask(ctx context.Context, req *taskpb.CreateRequest) (*taskpb.CreateSuccess, error)
	AddWorkflowTaskDependency(ctx context.Context, req *taskpb.DependencyAddRequest) (*taskpb.DependencyMutationSuccess, error)
	RemoveWorkflowTaskDependency(ctx context.Context, req *taskpb.DependencyRemoveRequest) (*taskpb.DependencyMutationSuccess, error)
	ListWorkflowTaskDependencies(ctx context.Context, req *taskpb.DependencyListRequest) (*taskpb.DependencyListSuccess, error)
	UpdateWorkflowTask(ctx context.Context, req *taskpb.UpdateRequest) (*taskpb.UpdateSuccess, error)
	StartWorkflowTask(ctx context.Context, req *taskpb.StartRequest) (*taskpb.StartSuccess, error)
	InterruptWorkflowTask(ctx context.Context, req *taskpb.InterruptRequest) (*emptypb.Empty, error)
	ResumeWorkflowTask(ctx context.Context, req *taskpb.ResumeRequest) (*taskpb.ResumeSuccess, error)
	ApproveWorkflowTask(ctx context.Context, req *taskpb.ApproveRequest) (*taskpb.ApproveSuccess, error)
	PreviewWorkflowTaskMove(ctx context.Context, req *taskpb.MovePreviewRequest) (*taskpb.MovePreviewSuccess, error)
	MoveWorkflowTask(ctx context.Context, req *taskpb.MoveRequest) (*taskpb.MoveSuccess, error)
	CompleteWorkflowTask(ctx context.Context, req *taskpb.CompleteRequest) (*taskpb.CompleteSuccess, error)
	DeleteWorkflowTask(ctx context.Context, req *taskpb.DeleteRequest) (*taskpb.DeleteSuccess, error)
	ListWorkflowAttention(ctx context.Context, req *taskpb.AttentionListRequest) (*taskpb.AttentionListSuccess, error)
	ListWorkflowTaskAttention(ctx context.Context, req *taskpb.TaskAttentionListRequest) (*taskpb.TaskAttentionListSuccess, error)
	AddWorkflowTaskComment(ctx context.Context, req *taskpb.CommentAddRequest) (*taskpb.CommentAddSuccess, error)
	ListWorkflowTaskComments(ctx context.Context, req *taskpb.TaskOffsetPageRequest) (*taskpb.CommentListSuccess, error)
	ReplaceWorkflowTaskComment(ctx context.Context, req *taskpb.CommentReplaceRequest) (*emptypb.Empty, error)
	DeleteWorkflowTaskComment(ctx context.Context, req *taskpb.CommentDeleteRequest) (*emptypb.Empty, error)
	ListWorkflowTaskActivity(ctx context.Context, req *taskpb.TaskOffsetPageRequest) (*taskpb.ActivityListSuccess, error)
	ListWorkflowTaskSessions(ctx context.Context, req *taskpb.TaskOffsetPageRequest) (*taskpb.SessionListSuccess, error)
	ListWorkflowTasks(ctx context.Context, req *taskpb.ListRequest) (*taskpb.ListSuccess, error)
	GetWorkflowProjectTaskGroupCounts(ctx context.Context, req *taskpb.ProjectTaskGroupCountsRequest) (*taskpb.ProjectTaskGroupCountsSuccess, error)
	SearchWorkflowTasks(ctx context.Context, req *taskpb.SearchRequest) (*taskpb.SearchSuccess, error)
	SubscribeWorkflow(ctx context.Context, req *workflowpb.WorkflowSubscribeRequest) (WorkflowEventSubscription, error)
	SubscribeWorkflowProject(ctx context.Context, req *workflowpb.ProjectSubscribeRequest) (WorkflowEventSubscription, error)
	GetWorkflowBoard(ctx context.Context, req *taskpb.BoardGetRequest) (*taskpb.BoardGetSuccess, error)
	ListWorkflowBoardNodeCards(ctx context.Context, req *taskpb.BoardNodeCardsListRequest) (*taskpb.BoardNodeCardsListSuccess, error)
	GetWorkflowTask(ctx context.Context, req *taskpb.GetRequest) (*taskpb.GetSuccess, error)
	ObserveWorkflowTask(ctx context.Context, req *taskpb.ObserveRequest) (*taskpb.ObserveSuccess, error)
}
