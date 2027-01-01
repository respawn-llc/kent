package app

import (
	"errors"
	"fmt"

	"core/cli/app/internal/runtimeattach"
	"core/cli/app/internal/worktreeui"
	"core/shared/protoapi"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeinput"
	"core/shared/worktreecontract"

	tea "github.com/charmbracelet/bubbletea"
)

func (m *uiModel) reconcileTranscriptWorktreeTransitionOutcome(outcome *transcriptpb.WorktreeTransitionOutcome) tea.Cmd {
	if m == nil {
		return nil
	}
	var statusCmd tea.Cmd
	if outcome.State == transcriptpb.WorktreeTransitionState_WORKTREE_TRANSITION_STATE_FAILED {
		failureText := ""
		if selector := outcome.GetSelectorError(); selector != nil {
			failureText = fmt.Sprintf("Worktree selector %q did not resolve to one available Worktree; choose an exact Worktree ID or path", selector.Input)
		} else {
			failureText = outcome.GetFailure().Detail
		}
		statusCmd = m.sendTransientStatusWithNoticeID(
			failureText,
			uiStatusNoticeError,
			transientStatusDuration,
			uiStatusNoticeReplace,
			"",
		)
	} else {
		statusCmd = m.sendTransientStatusWithNoticeID(
			"Worktree "+transcriptWorktreeTransitionLabel(outcome.Transition)+" completed",
			uiStatusNoticeSuccess,
			transientStatusDuration,
			uiStatusNoticeReplace,
			"",
		)
	}
	refresh := m.startRuntimeMainViewRefresh()
	if m.worktrees.open {
		return tea.Batch(statusCmd, refresh, m.requestWorktreeListCmd())
	}
	return tea.Batch(statusCmd, refresh)
}

func transcriptWorktreeTransitionLabel(kind transcriptpb.WorktreeTransitionKind) string {
	switch kind {
	case transcriptpb.WorktreeTransitionKind_WORKTREE_TRANSITION_KIND_ENTER:
		return "enter"
	case transcriptpb.WorktreeTransitionKind_WORKTREE_TRANSITION_KIND_LEAVE:
		return "leave"
	case transcriptpb.WorktreeTransitionKind_WORKTREE_TRANSITION_KIND_DELETE:
		return "delete"
	default:
		panic("invalid worktree transition kind")
	}
}

func (m *uiModel) reduceWorktreeMessage(msg tea.Msg) uiFeatureUpdateResult {
	switch msg := msg.(type) {
	case worktreeListDoneMsg:
		msg.destination.inFlight--
		if !m.worktrees.open || msg.destination != m.worktrees.list || msg.destination.workspace != m.workspaceContext {
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, nil)
		}
		if msg.err != nil {
			m.worktrees.errorText = runtimeattach.FormatSubmissionError(msg.err)
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, m.reconcileSpinnerTicking(false))
		}
		m.worktrees.errorText = ""
		m.recordWorktreeSelection()
		listErr := m.applyWorktreeEntries(msg.workspace.Worktrees)
		if listErr != nil {
			m.worktrees.errorText = runtimeattach.FormatSubmissionError(listErr)
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, m.reconcileSpinnerTicking(false))
		}
		cmd := m.applyWorktreeIntent()
		m.layout().syncViewport()
		return handledUIFeatureUpdate(m, tea.Batch(cmd, m.reconcileSpinnerTicking(false)))
	case worktreeDeleteTargetResolvedMsg:
		if !m.worktrees.open ||
			m.worktrees.phase != uiWorktreeOverlayPhaseList ||
			msg.request != m.worktrees.deletePreview {
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, nil)
		}
		m.worktrees.deletePreview = nil
		if msg.request.workspace != m.workspaceContext {
			return handledUIFeatureUpdate(m, m.reconcileSpinnerTicking(false))
		}
		if msg.err != nil {
			m.worktrees.errorText = runtimeattach.FormatSubmissionError(msg.err)
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, m.reconcileSpinnerTicking(false))
		}
		target, err := worktreeui.ProjectDeletePreview(msg.preview)
		if err != nil {
			m.worktrees.errorText = runtimeattach.FormatSubmissionError(err)
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, m.reconcileSpinnerTicking(false))
		}
		if err := worktreeui.ValidateDeletionTarget(target); err != nil {
			m.worktrees.errorText = runtimeattach.FormatSubmissionError(err)
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, m.reconcileSpinnerTicking(false))
		}
		targetIdentity := worktreeui.SelectionIdentityForItem(target)
		listedTarget, idx, ok, err := worktreeui.FindByIdentity(m.worktrees.entries, targetIdentity)
		if err != nil {
			m.worktrees.errorText = runtimeattach.FormatSubmissionError(err)
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, m.reconcileSpinnerTicking(false))
		}
		if ok {
			target.IsCurrent = listedTarget.IsCurrent
			m.worktrees.entries[idx] = target
			m.worktrees.selection = idx + 1
			m.recordWorktreeSelection()
		}
		m.openDeleteWorktreeDialog(
			target,
			msg.request.preferDeleteBranch,
			uiWorktreeDeleteTargetAuthorityResolvedSelector,
		)
		m.layout().syncViewport()
		return handledUIFeatureUpdate(m, m.reconcileSpinnerTicking(false))
	case worktreeCreateDoneMsg:
		var adoption tea.Cmd
		if msg.createdSession {
			adoption = m.applyNewSessionActionDone(newSessionActionDoneMsg{origin: m, chatActionResult: chatActionResult{session: msg.session}})
		}
		msg.setup.cancel()
		ownsDialog := m.worktrees.create.setupProgress == msg.setup
		if ownsDialog {
			m.worktrees.create.setupProgress = nil
		}
		if msg.err != nil {
			if !ownsDialog {
				status := runtimeattach.FormatSubmissionError(msg.err)
				m.layout().syncViewport()
				return handledUIFeatureUpdate(m, tea.Batch(adoption, m.sendTransientStatusWithNoticeID(status, uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, "")))
			}
			m.applyWorktreeCreateError(msg.err)
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, tea.Batch(adoption, m.reconcileSpinnerTicking(false)))
		}
		var overlayCmd tea.Cmd
		if ownsDialog {
			overlayCmd = m.restoreTranscriptSurface()
			m.dismissWorktreeOverlay()
		}
		created, err := worktreeui.ProjectItem(msg.resp.Worktree)
		if err != nil {
			status := "invalid created worktree response: " + err.Error()
			feedbackCmd := m.sendTransientStatusWithNoticeID(status, uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, "")
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, tea.Batch(adoption, overlayCmd, feedbackCmd, m.reconcileSpinnerTicking(false)))
		}
		status := "Created worktree " + worktreeui.DisplayName(created)
		feedbackCmd := m.sendTransientStatusWithNoticeID(status, uiStatusNoticeSuccess, transientStatusDuration, uiStatusNoticeReplace, "")
		targetToken := worktreeui.StableMutationSelector(created)
		service := msg.setup.service
		if msg.createdSession {
			service.SessionTarget = protoapi.SessionSelectorToProto(msg.sessionID)
		}
		enterCmd := m.enqueueWorktreeSwitch(worktreeTransitionRequest{
			transition: runtimeinput.PendingWorkWorktreeTransition{
				Transition: runtimeinput.PendingWorkWorktreeTransitionEnter, Selector: &targetToken,
			},
			service: service, sessionID: msg.sessionID,
		})
		m.layout().syncViewport()
		return handledUIFeatureUpdate(m, tea.Batch(adoption, overlayCmd, feedbackCmd, enterCmd, m.startRuntimeMainViewRefresh(), m.reconcileSpinnerTicking(false)))
	case worktreeSetupEventMsg:
		if msg.setup != m.worktrees.create.setupProgress {
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, nil)
		}
		if msg.err != nil {
			m.applyWorktreeCreateError(msg.err)
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, m.reconcileSpinnerTicking(false))
		}
		event := msg.event
		m.worktrees.create.setupEvent = event
		m.layout().syncViewport()
		if event.GetCompleted() != nil || event.GetFailed() != nil {
			return handledUIFeatureUpdate(m, nil)
		}
		return handledUIFeatureUpdate(m, msg.setup.nextEventCmd())
	case worktreeSwitchDoneMsg:
		request := m.worktreeSwitch
		m.worktreeSwitch = nil
		session, ok := m.presentationTarget.(uiKnownSessionTarget)
		if !ok || request.sessionID != session.id {
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, m.startNextWorktreeSwitch())
		}
		ownsPicker := request.picker != nil && request.picker == m.worktrees.list && m.worktrees.phase == uiWorktreeOverlayPhaseList
		if msg.err != nil {
			followUp := m.startNextWorktreeSwitch()
			if !ownsPicker {
				status := runtimeattach.FormatSubmissionError(msg.err)
				m.layout().syncViewport()
				return handledUIFeatureUpdate(m, tea.Batch(m.sendTransientStatusWithNoticeID(status, uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, ""), followUp))
			}
			m.worktrees.errorText = runtimeattach.FormatSubmissionError(msg.err)
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, tea.Batch(followUp, m.reconcileSpinnerTicking(false)))
		}
		var pendingWorkRefreshCmd, overlayCmd tea.Cmd
		if msg.ack != nil {
			pendingWorkRefreshCmd = m.requestPendingWorkRefresh(request.sessionID)
		}
		if ownsPicker {
			overlayCmd = m.restoreTranscriptSurface()
			m.closeWorktreeOverlay()
		}
		status := "Scheduled worktree leave"
		if request.transition.Transition == runtimeinput.PendingWorkWorktreeTransitionEnter {
			status = "Scheduled worktree switch to " + *request.transition.Selector
		}
		feedbackCmd := m.sendTransientStatusWithNoticeID(status, uiStatusNoticeSuccess, transientStatusDuration, uiStatusNoticeReplace, "")
		followUp := m.startNextWorktreeSwitch()
		m.layout().syncViewport()
		return handledUIFeatureUpdate(m, tea.Batch(overlayCmd, feedbackCmd, pendingWorkRefreshCmd, m.startRuntimeMainViewRefresh(), followUp, m.reconcileSpinnerTicking(false)))
	case worktreeDeleteDoneMsg:
		if msg.deletion.workspace != m.workspaceContext {
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, nil)
		}
		ownsDialog := msg.deletion == m.worktrees.deleteConfirm.deletion
		if ownsDialog {
			m.worktrees.deleteConfirm.deletion = nil
		}
		if msg.err != nil {
			if !ownsDialog {
				status := runtimeattach.FormatSubmissionError(msg.err)
				m.layout().syncViewport()
				return handledUIFeatureUpdate(m, m.sendTransientStatusWithNoticeID(status, uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, ""))
			}
			var precondition *worktreecontract.DeletePreconditionError
			if errors.As(msg.err, &precondition) {
				m.worktrees.deleteConfirm.forceFolderRemoval = true
				m.worktrees.deleteConfirm.errorText = worktreeDeleteForceConfirmation(precondition.Details.DirtyState)
				m.layout().syncViewport()
				return handledUIFeatureUpdate(m, m.reconcileSpinnerTicking(false))
			}
			m.worktrees.deleteConfirm.errorText = runtimeattach.FormatSubmissionError(msg.err)
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, m.reconcileSpinnerTicking(false))
		}
		var listCmd tea.Cmd
		if ownsDialog {
			m.closeWorktreeDialog()
			m.worktrees.selectedIdentity = worktreeui.SelectionIdentity{
				Kind: worktreeui.SelectionIdentityKindCreateRow,
			}
		}
		if m.worktrees.open {
			listCmd = m.requestWorktreeListCmd()
		}
		feedbackCmd := m.sendTransientStatusWithNoticeID(worktreeDeleteSuccessStatus(worktreeui.DisplayName(msg.deletion.target), msg.resp), uiStatusNoticeSuccess, transientStatusDuration, uiStatusNoticeReplace, "")
		m.layout().syncViewport()
		return handledUIFeatureUpdate(m, tea.Batch(feedbackCmd, listCmd, m.startRuntimeMainViewRefresh(), m.reconcileSpinnerTicking(false)))
	case worktreeCreateTargetResolveDebounceMsg:
		if !m.worktrees.open || m.worktrees.phase != uiWorktreeOverlayPhaseCreate {
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, nil)
		}
		state, outcome := worktreeui.DebounceReady(m.worktrees.create.resolveState(), msg.token, m.worktrees.create.branchTarget.Text())
		m.worktrees.create.applyResolveState(state)
		if outcome.Ignored || !outcome.Start {
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, nil)
		}
		m.layout().syncViewport()
		return handledUIFeatureUpdate(m, m.worktreeCreateTargetResolveCmd(outcome.Query, outcome.Token))
	case worktreeCreateTargetResolveDoneMsg:
		if !m.worktrees.open || m.worktrees.phase != uiWorktreeOverlayPhaseCreate {
			m.layout().syncViewport()
			return handledUIFeatureUpdate(m, nil)
		}
		errorText := ""
		if msg.err != nil {
			errorText = runtimeattach.FormatSubmissionError(msg.err)
		}
		state, outcome := worktreeui.Done(m.worktrees.create.resolveState(), worktreeui.DoneInput{
			Token:         msg.token,
			CurrentQuery:  m.worktrees.create.branchTarget.Text(),
			ResponseQuery: msg.query,
			Resolution:    msg.resp.GetResolution(),
			HasError:      msg.err != nil,
			ErrorText:     errorText,
		})
		m.worktrees.create.applyResolveState(state)
		m.layout().syncViewport()
		if outcome.Submit {
			req, err := worktreeui.Request(m.worktrees.create.branchTarget.Text(), m.worktrees.create.baseRef.Text(), outcome.SubmitKind)
			if err != nil {
				m.applyWorktreeCreateError(err)
				m.layout().syncViewport()
				return handledUIFeatureUpdate(m, nil)
			}
			createCmd := m.worktreeCreateCmd(req)
			return handledUIFeatureUpdate(m, tea.Batch(createCmd, m.reconcileSpinnerTicking(false)))
		}
		return handledUIFeatureUpdate(m, nil)
	}
	return uiFeatureUpdateResult{}
}

type worktreeCreateErrorPlacement struct {
	owner      worktreecontract.CreateErrorOwner
	diagnostic string
}

func (m *uiModel) applyWorktreeCreateError(err error) {
	if m == nil {
		return
	}
	placement := classifyWorktreeCreateError(err)
	m.worktrees.create.baseRefErrorText = ""
	m.worktrees.create.errorText = ""
	if placement == nil {
		return
	}
	switch placement.owner {
	case worktreecontract.CreateErrorOwnerBaseRef:
		m.worktrees.create.baseRefErrorText = placement.diagnostic
	case worktreecontract.CreateErrorOwnerForm:
		m.worktrees.create.errorText = placement.diagnostic
	default:
		m.worktrees.create.errorText = placement.diagnostic
	}
}

func classifyWorktreeCreateError(err error) *worktreeCreateErrorPlacement {
	if err == nil {
		return nil
	}
	var typed *worktreecontract.CreateError
	if errors.As(err, &typed) {
		return &worktreeCreateErrorPlacement{
			owner:      typed.Owner,
			diagnostic: typed.Diagnostic,
		}
	}
	return &worktreeCreateErrorPlacement{
		owner:      worktreecontract.CreateErrorOwnerForm,
		diagnostic: runtimeattach.FormatSubmissionError(err),
	}
}
