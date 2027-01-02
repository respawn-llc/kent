package app

import (
	"context"
	"errors"
	"io"
	"strings"

	"core/cli/app/internal/worktreeui"
	tuiinput "core/cli/tui/input"
	"core/shared/protoapi"
	chatpb "core/shared/protoapi/gen/kent/api/chat"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/worktreecontract"

	tea "github.com/charmbracelet/bubbletea"
	"google.golang.org/protobuf/proto"
)

const (
	worktreeOverlayHeaderLines = 3
	worktreeOverlayFooterLines = 1
	worktreeOverlayRowLines    = 3
)

type uiWorktreeOverlayPhase string

const (
	uiWorktreeOverlayPhaseList          uiWorktreeOverlayPhase = "list"
	uiWorktreeOverlayPhaseCreate        uiWorktreeOverlayPhase = "create"
	uiWorktreeOverlayPhaseDeleteConfirm uiWorktreeOverlayPhase = "delete_confirm"
)

type uiWorktreeOpenIntent struct {
	OpenCreate         bool
	OpenDelete         bool
	DeleteTarget       uiWorktreeDeleteIntentTarget
	PreferDeleteBranch bool
}

type uiWorktreeDeleteIntentTargetKind uint8

const (
	uiWorktreeDeleteIntentTargetCurrent uiWorktreeDeleteIntentTargetKind = iota
	uiWorktreeDeleteIntentTargetSelector
	uiWorktreeDeleteIntentTargetIdentity
)

type uiWorktreeDeleteIntentTarget struct {
	kind     uiWorktreeDeleteIntentTargetKind
	selector string
	identity worktreeui.SelectionIdentity
}

type uiWorktreeCreateField = worktreeui.Field

const (
	uiWorktreeCreateFieldBranchTarget = worktreeui.FieldBranchTarget
	uiWorktreeCreateFieldBaseRef      = worktreeui.FieldBaseRef
	uiWorktreeCreateFieldActions      = worktreeui.FieldActions
)

type uiWorktreeCreateAction = worktreeui.CreateFormAction

const (
	uiWorktreeCreateActionCreate = worktreeui.CreateFormActionCreate
	uiWorktreeCreateActionCancel = worktreeui.CreateFormActionCancel
)

type uiWorktreeCreateDialogState struct {
	baseRef          tuiinput.Editor
	branchTarget     tuiinput.Editor
	focus            uiWorktreeCreateField
	action           uiWorktreeCreateAction
	errorText        string
	baseRefErrorText string
	resolving        bool
	submitPending    bool
	resolveToken     uint64
	resolution       *worktreepb.CreateTargetResolution
	setupProgress    *uiWorktreeSetupProgressState
	setupEvent       *worktreepb.SetupEvent
}

type uiWorktreeSetupProgressState struct {
	cancel  context.CancelFunc
	service worktreeui.Service
	events  chan worktreeSetupEventMsg
}

type uiWorktreeDeleteAction = worktreeui.DeleteAction

const (
	uiWorktreeDeleteActionCancel       = worktreeui.DeleteActionCancel
	uiWorktreeDeleteActionDelete       = worktreeui.DeleteActionDelete
	uiWorktreeDeleteActionDeleteBranch = worktreeui.DeleteActionDeleteBranch
)

type uiWorktreeDeleteTargetAuthority uint8

const (
	uiWorktreeDeleteTargetAuthorityListed uiWorktreeDeleteTargetAuthority = iota
	uiWorktreeDeleteTargetAuthorityResolvedSelector
)

type uiWorktreeDeleteDialogState struct {
	target             worktreeui.Item
	targetAuthority    uiWorktreeDeleteTargetAuthority
	selectedAction     uiWorktreeDeleteAction
	preferDeleteBranch bool
	errorText          string
	deletion           *worktreeDeletion
	forceFolderRemoval bool
}

type uiWorktreeOverlayState struct {
	open             bool
	list             *worktreeListDestination
	deletePreview    *worktreeDeletePreview
	phase            uiWorktreeOverlayPhase
	selection        int
	target           *worktreepb.SessionExecutionTarget
	entries          []worktreeui.Item
	errorText        string
	selectedIdentity worktreeui.SelectionIdentity
	intent           uiWorktreeOpenIntent
	create           uiWorktreeCreateDialogState
	deleteConfirm    uiWorktreeDeleteDialogState
	inputCursor      uiInputFieldCursor
}

type worktreeListDestination struct {
	workspace uiWorkspaceContext
	inFlight  int
}

type worktreeListDoneMsg struct {
	destination *worktreeListDestination
	workspace   *worktreepb.WorkspaceListSuccess
	err         error
}

type worktreeDeletePreview struct {
	workspace          uiWorkspaceContext
	selector           string
	preferDeleteBranch bool
}

type worktreeDeleteTargetResolvedMsg struct {
	request *worktreeDeletePreview
	preview *worktreepb.DeletePreviewSuccess
	err     error
}

type worktreeCreateDoneMsg struct {
	setup          *uiWorktreeSetupProgressState
	resp           *worktreepb.CreateSuccess
	err            error
	session        *chatpb.ExistingSessionTarget
	sessionID      runtimeids.SessionID
	createdSession bool
}

type worktreeSetupEventMsg struct {
	setup *uiWorktreeSetupProgressState
	event *worktreepb.SetupEvent
	err   error
}

type worktreeSwitchDoneMsg struct {
	ack *worktreepb.ScheduledAcknowledgement
	err error
}

type worktreeDeletion struct {
	workspace    uiWorkspaceContext
	target       worktreeui.Item
	force        bool
	branchPolicy worktreepb.BranchCleanupMode
}

type worktreeDeleteDoneMsg struct {
	deletion *worktreeDeletion
	resp     *worktreepb.DeleteSuccess
	err      error
}

func newWorktreeCreateDialog(suggestedBranch string) uiWorktreeCreateDialogState {
	dialog := uiWorktreeCreateDialogState{
		baseRef:      newSingleLineEditor(strings.TrimSpace("HEAD")),
		branchTarget: newSingleLineEditor(strings.TrimSpace(suggestedBranch)),
		focus:        uiWorktreeCreateFieldBranchTarget,
		action:       uiWorktreeCreateActionCreate,
	}
	dialog.syncFocus()
	return dialog
}

func (s uiWorktreeOverlayState) visibleErrorText() string {
	if !s.open {
		return ""
	}
	switch s.phase {
	case uiWorktreeOverlayPhaseCreate:
		return strings.TrimSpace(s.create.errorText)
	case uiWorktreeOverlayPhaseDeleteConfirm:
		return strings.TrimSpace(s.deleteConfirm.errorText)
	default:
		return strings.TrimSpace(s.errorText)
	}
}

func (s uiWorktreeOverlayState) isLoading() bool {
	return (s.list != nil && s.list.inFlight > 0) || s.deletePreview != nil
}

func (s uiWorktreeOverlayState) hasPendingOperation() bool {
	return s.isLoading() || s.hasPendingMutation()
}

func (s uiWorktreeOverlayState) hasPendingMutation() bool {
	return s.create.setupProgress != nil || s.deleteConfirm.deletion != nil
}

func (m *uiModel) openWorktreeOverlay(intent uiWorktreeOpenIntent) {
	if m == nil {
		return
	}
	if m.worktrees.list != nil && m.worktrees.list.workspace != m.workspaceContext {
		m.worktrees.entries = nil
	}
	m.worktrees.list = &worktreeListDestination{workspace: m.workspaceContext}
	m.invalidateWorktreeDeleteTargetResolution()
	m.worktrees.open = true
	m.worktrees.phase = uiWorktreeOverlayPhaseList
	m.worktrees.errorText = ""
	m.worktrees.intent = intent
	m.worktrees.create = uiWorktreeCreateDialogState{}
	m.worktrees.deleteConfirm = uiWorktreeDeleteDialogState{}
	m.setInputMode(uiInputModeWorktree)
	if len(m.worktrees.entries) == 0 {
		m.worktrees.selection = 0
	}
}

func (m *uiModel) closeWorktreeOverlay() {
	if m == nil {
		return
	}
	if m.worktreeSwitch != nil {
		return
	}
	m.dismissWorktreeOverlay()
}

func (m *uiModel) dismissWorktreeOverlay() {
	if m.worktrees.create.setupProgress != nil && m.worktrees.create.setupProgress.cancel != nil {
		m.worktrees.create.setupProgress.cancel()
	}
	m.worktrees = uiWorktreeOverlayState{}
	m.restorePrimaryInputMode()
}

func (m *uiModel) requestWorktreeListCmd() tea.Cmd {
	if m == nil {
		return nil
	}
	destination := m.worktrees.list
	if destination == nil || destination.workspace != m.workspaceContext {
		if destination != nil {
			m.worktrees.entries = nil
			m.worktrees.selection = 0
		}
		destination = &worktreeListDestination{workspace: m.workspaceContext}
		m.worktrees.list = destination
	}
	destination.inFlight++
	m.worktrees.errorText = ""
	service := m.worktreeMutationService()
	return func() tea.Msg {
		resp, err := service.ListWorkspace()
		return worktreeListDoneMsg{destination: destination, workspace: resp, err: err}
	}
}

func (m *uiModel) openCreateWorktreeDialog() tea.Cmd {
	if m == nil {
		return nil
	}
	m.invalidateWorktreeDeleteTargetResolution()
	m.worktrees.phase = uiWorktreeOverlayPhaseCreate
	m.worktrees.errorText = ""
	m.worktrees.create = newWorktreeCreateDialog(m.suggestedWorktreeBranchFromEntries())
	return m.scheduleWorktreeCreateTargetResolution()
}

func (m *uiModel) openDeleteWorktreeDialog(
	target worktreeui.Item,
	preferDeleteBranch bool,
	targetAuthority uiWorktreeDeleteTargetAuthority,
) {
	if m == nil {
		return
	}
	m.invalidateWorktreeDeleteTargetResolution()
	m.worktrees.phase = uiWorktreeOverlayPhaseDeleteConfirm
	m.worktrees.errorText = ""
	m.worktrees.deleteConfirm = uiWorktreeDeleteDialogState{
		target:             target,
		targetAuthority:    targetAuthority,
		preferDeleteBranch: preferDeleteBranch,
	}
	m.worktrees.deleteConfirm.clampSelection()
}

func (m *uiModel) closeWorktreeDialog() {
	if m == nil {
		return
	}
	if m.worktrees.create.setupProgress != nil && m.worktrees.create.setupProgress.cancel != nil {
		m.worktrees.create.setupProgress.cancel()
	}
	m.worktrees.phase = uiWorktreeOverlayPhaseList
	m.worktrees.create = uiWorktreeCreateDialogState{}
	m.worktrees.deleteConfirm = uiWorktreeDeleteDialogState{}
	m.worktrees.errorText = ""
}

func (m *uiModel) applyWorktreeEntries(worktrees []*worktreepb.ListEntry) error {
	entries, err := worktreeui.ProjectItems(worktrees)
	if err != nil {
		m.worktrees.entries = nil
		return err
	}
	m.worktrees.entries = entries
	current := m.currentExecutionTarget()
	for i := range m.worktrees.entries {
		item := &m.worktrees.entries[i]
		item.IsCurrent = item.IsMainWorkspace && current.GetWorktree() == nil
		if current.GetWorktree() != nil && item.WorktreeID != nil {
			item.IsCurrent = *item.WorktreeID == current.Worktree.Id
		}
	}
	if target := m.newChatTarget(); target != nil {
		for i := range m.worktrees.entries {
			item := &m.worktrees.entries[i]
			item.IsCurrent = item.IsMainWorkspace && target.WorktreeSelector == nil
			if target.WorktreeSelector != nil {
				selector := worktreeui.StableMutationSelector(*item)
				item.IsCurrent = selector == *target.WorktreeSelector
			}
		}
	}
	if err := m.restoreWorktreeSelection(); err != nil {
		return err
	}
	m.clampWorktreeSelection()
	if m.worktrees.phase == uiWorktreeOverlayPhaseDeleteConfirm {
		targetIdentity := worktreeui.SelectionIdentityForItem(m.worktrees.deleteConfirm.target)
		item, idx, ok, err := worktreeui.FindByIdentity(m.worktrees.entries, targetIdentity)
		if err != nil {
			return err
		}
		if ok {
			if m.worktrees.deleteConfirm.targetAuthority == uiWorktreeDeleteTargetAuthorityResolvedSelector {
				target := m.worktrees.deleteConfirm.target
				target.IsCurrent = item.IsCurrent
				m.worktrees.entries[idx] = target
				m.worktrees.deleteConfirm.target = target
			} else {
				m.worktrees.deleteConfirm.target = item
			}
			m.worktrees.deleteConfirm.clampSelection()
			return nil
		}
		if m.worktrees.deleteConfirm.targetAuthority == uiWorktreeDeleteTargetAuthorityResolvedSelector {
			return nil
		}
		m.closeWorktreeDialog()
	}
	return nil
}

func (m *uiModel) applyWorktreeIntent() tea.Cmd {
	if m == nil {
		return nil
	}
	intent := m.worktrees.intent
	m.worktrees.intent = uiWorktreeOpenIntent{}
	if intent.OpenCreate {
		return m.openCreateWorktreeDialog()
	}
	if !intent.OpenDelete {
		return nil
	}
	if intent.DeleteTarget.kind == uiWorktreeDeleteIntentTargetSelector {
		return m.worktreeDeleteTargetResolveCmd(intent.DeleteTarget.selector, intent.PreferDeleteBranch)
	}
	var target worktreeui.Item
	var found bool
	if intent.DeleteTarget.kind == uiWorktreeDeleteIntentTargetIdentity {
		var err error
		target, _, found, err = worktreeui.FindByIdentity(m.worktrees.entries, intent.DeleteTarget.identity)
		if err != nil {
			m.worktrees.errorText = err.Error()
			return nil
		}
	} else if intent.DeleteTarget.kind == uiWorktreeDeleteIntentTargetCurrent {
		for _, item := range m.worktrees.entries {
			if item.IsCurrent {
				target, found = item, true
				break
			}
		}
	}
	if !found {
		m.worktrees.errorText = worktreecontract.ErrWorktreeNotFound.Error()
		return nil
	}
	selector := worktreeui.StableMutationSelector(target)
	return m.worktreeDeleteTargetResolveCmd(selector, intent.PreferDeleteBranch)
}

func (m *uiModel) worktreeDeleteTargetResolveCmd(selector string, preferDeleteBranch bool) tea.Cmd {
	if m == nil {
		return nil
	}
	request := &worktreeDeletePreview{
		workspace: m.workspaceContext, selector: selector, preferDeleteBranch: preferDeleteBranch,
	}
	m.worktrees.deletePreview = request
	m.worktrees.errorText = ""
	service := m.worktreeMutationService()
	return func() tea.Msg {
		preview, err := service.PreviewDelete(request.selector)
		return worktreeDeleteTargetResolvedMsg{request: request, preview: preview, err: err}
	}
}

func (m *uiModel) invalidateWorktreeDeleteTargetResolution() {
	if m == nil {
		return
	}
	m.worktrees.deletePreview = nil
}

func (m *uiModel) suggestedWorktreeBranchFromEntries() string {
	if m == nil {
		return ""
	}
	if name := m.suggestedWorktreeSessionName(); name != nil {
		if sessionBranch := worktreecontract.SanitizeBranchSuggestion(*name); sessionBranch != nil {
			return *sessionBranch
		}
	}
	return ""
}

func (m *uiModel) worktreeCreateCmd(req *worktreepb.CreateRequest) tea.Cmd {
	if m == nil {
		return nil
	}
	if m.newSessionTarget() != nil && !m.newSessionConnectionReady() {
		return nil
	}
	var target *chatpb.NewChatTarget
	if m.newChatTarget() != nil {
		target = proto.Clone(m.newChatTarget()).(*chatpb.NewChatTarget)
		m.pendingNewChatActions++
	}
	draft := m.mainEditor.Text()
	createSession := m.createSession
	if _, err := worktreecontract.ParseSetupOperationID(req.SetupOperationId); err != nil {
		req.SetupOperationId = worktreecontract.NewSetupOperationID().String()
	}
	m.worktrees.create.errorText = ""
	m.worktrees.create.baseRefErrorText = ""
	m.worktrees.create.setupEvent = nil
	setupCtx, cancel := context.WithCancel(context.Background())
	setupReady := make(chan error, 1)
	session, _ := m.presentationTarget.(uiKnownSessionTarget)
	setup := &uiWorktreeSetupProgressState{
		cancel: cancel, service: m.worktreeMutationService(),
		events: make(chan worktreeSetupEventMsg, 8),
	}
	m.worktrees.create.setupProgress = setup
	subscribeCmd := func() tea.Msg {
		go setup.subscribe(setupCtx, req.SetupOperationId, setupReady)
		return nil
	}
	createCmd := func() tea.Msg {
		service := setup.service
		result := worktreeCreateDoneMsg{setup: setup, createdSession: target != nil, sessionID: session.id}
		if err := <-setupReady; err != nil {
			result.err = err
			return result
		}
		if target != nil {
			workspace := &worktreepb.TransitionWorkspace{WorkspaceId: service.WorkspaceID, WorkspaceRoot: service.WorkspaceRoot}
			if result.err = protoapi.Validate(workspace); result.err != nil {
				return result
			}
			result.session, result.err = createSession(context.Background(), target, draft)
			if result.err != nil {
				return result
			}
			id, err := runtimeids.ParseSessionID(result.session.SessionId)
			if err != nil {
				result.err = err
				return result
			}
			result.sessionID = id
			service.SessionTarget = protoapi.SessionSelectorToProto(id)
		}
		result.resp, result.err = service.Create(req)
		return result
	}
	return tea.Batch(subscribeCmd, createCmd, setup.nextEventCmd())
}

func (s *uiWorktreeSetupProgressState) subscribe(ctx context.Context, setupOperationID string, ready chan<- error) {
	defer close(s.events)
	worktreeClient := s.service.Client
	if worktreeClient == nil {
		ready <- worktreeui.ErrClientUnavailable
		return
	}
	subscription, err := worktreeClient.SubscribeWorktreeSetup(ctx, &worktreepb.SetupSubscribeRequest{SetupOperationId: setupOperationID})
	if err != nil {
		ready <- err
		return
	}
	defer func() { _ = subscription.Close() }()
	ready <- nil
	for {
		event, err := subscription.Next(ctx)
		if errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) {
			return
		}
		select {
		case s.events <- worktreeSetupEventMsg{setup: s, event: event, err: err}:
		case <-ctx.Done():
			return
		}
		if err != nil || event.GetCompleted() != nil || event.GetFailed() != nil {
			return
		}
	}
}

func (s *uiWorktreeSetupProgressState) nextEventCmd() tea.Cmd {
	return func() tea.Msg {
		msg, ok := <-s.events
		if !ok {
			return nil
		}
		return msg
	}
}

func (m *uiModel) worktreeSwitchCmd(target worktreeui.Item) tea.Cmd {
	if m == nil {
		return nil
	}
	if m.newSessionTarget() != nil && target.IsMainWorkspace {
		return m.worktreeTransitionCommand(runtimeinput.PendingWorkWorktreeTransition{Transition: runtimeinput.PendingWorkWorktreeTransitionLeave})
	}
	selector := worktreeui.StableMutationSelector(target)
	m.invalidateWorktreeDeleteTargetResolution()
	m.worktrees.errorText = ""
	return m.worktreeSwitchCommandForTarget(selector)
}

func (m *uiModel) worktreeDeleteCmd(target worktreeui.Item, deleteBranch bool) tea.Cmd {
	if m == nil {
		return nil
	}
	m.worktrees.deleteConfirm.errorText = ""
	service := m.worktreeMutationService()
	cleanupPolicy := worktreepb.BranchCleanupMode_WORKTREE_BRANCH_CLEANUP_MODE_AUTO_IF_KENT_CREATED
	if deleteBranch {
		cleanupPolicy = worktreepb.BranchCleanupMode_WORKTREE_BRANCH_CLEANUP_MODE_DELETE_SAFE
	}
	deletion := &worktreeDeletion{
		workspace: m.workspaceContext, target: target,
		force: m.worktrees.deleteConfirm.forceFolderRemoval, branchPolicy: cleanupPolicy,
	}
	m.worktrees.deleteConfirm.deletion = deletion
	return func() tea.Msg {
		resp, err := service.Delete(worktreeui.StableMutationSelector(deletion.target), deletion.force, deletion.branchPolicy)
		return worktreeDeleteDoneMsg{deletion: deletion, resp: resp, err: err}
	}
}

type uiWorkspaceContext struct {
	projectID   string
	workspaceID string
	root        string
}

func (m *uiModel) worktreeMutationService() worktreeui.Service {
	if m == nil {
		return worktreeui.Service{}
	}
	service := worktreeui.Service{
		Client:        m.worktreeClient,
		ProjectID:     m.workspaceContext.projectID,
		WorkspaceID:   m.workspaceContext.workspaceID,
		WorkspaceRoot: m.workspaceContext.root,
	}
	if m.newSessionTarget() == nil {
		service.SessionTarget = &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: m.currentRuntimeSessionID()}}
	}
	return service
}
