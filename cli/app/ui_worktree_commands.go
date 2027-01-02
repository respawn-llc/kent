package app

import runtimepb "core/shared/protoapi/gen/kent/api/runtime"

import (
	"core/cli/app/internal/worktreeui"
	"fmt"
	"strings"

	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"

	tea "github.com/charmbracelet/bubbletea"
)

const worktreeUsageText = "Usage: /wt | /wt status | /wt create | /wt new | /wt delete [target] | /wt remove [target] | /wt rm [target] | /wt switch <target> | /wt leave"

func (c uiInputController) handleWorktreeCommand(args string) (tea.Model, tea.Cmd) {
	m := c.model
	if m.worktreeClient == nil {
		errText := "worktree client is unavailable"
		return m, sequenceCmds(c.model.reportOperatorFeedback(feedbackCommandError, errText), c.model.sendTransientStatusWithNoticeID(errText, uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, ""))
	}
	parts := strings.Fields(strings.TrimSpace(args))
	if len(parts) == 0 {
		return m, c.startWorktreeOverlayCmd(uiWorktreeOpenIntent{})
	}
	subcommand := strings.ToLower(strings.TrimSpace(parts[0]))
	switch subcommand {
	case "status":
		if len(parts) != 1 {
			return m, sequenceCmds(c.model.reportOperatorFeedback(feedbackCommandError, worktreeUsageText), c.model.sendTransientStatusWithNoticeID(worktreeUsageText, uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, ""))
		}
		return m, c.startWorktreeOverlayCmd(uiWorktreeOpenIntent{})
	case "new", "create":
		if len(parts) != 1 {
			return m, sequenceCmds(c.model.reportOperatorFeedback(feedbackCommandError, worktreeUsageText), c.model.sendTransientStatusWithNoticeID(worktreeUsageText, uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, ""))
		}
		return m, c.startWorktreeOverlayCmd(uiWorktreeOpenIntent{OpenCreate: true})
	case "switch":
		if len(parts) < 2 {
			return m, sequenceCmds(c.model.reportOperatorFeedback(feedbackCommandError, worktreeUsageText), c.model.sendTransientStatusWithNoticeID(worktreeUsageText, uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, ""))
		}
		return c.handleWorktreeSwitchCommand(strings.Join(parts[1:], " "))
	case "leave":
		if len(parts) != 1 {
			return m, sequenceCmds(c.model.reportOperatorFeedback(feedbackCommandError, worktreeUsageText), c.model.sendTransientStatusWithNoticeID(worktreeUsageText, uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, ""))
		}
		return c.handleWorktreeTransitionCommand(runtimeinput.PendingWorkWorktreeTransition{
			Transition: runtimeinput.PendingWorkWorktreeTransitionLeave,
		})
	case "delete", "remove", "rm":
		if len(parts) > 2 {
			return m, sequenceCmds(c.model.reportOperatorFeedback(feedbackCommandError, worktreeUsageText), c.model.sendTransientStatusWithNoticeID(worktreeUsageText, uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, ""))
		}
		target := uiWorktreeDeleteIntentTarget{kind: uiWorktreeDeleteIntentTargetCurrent}
		if len(parts) == 2 {
			target = uiWorktreeDeleteIntentTarget{
				kind:     uiWorktreeDeleteIntentTargetSelector,
				selector: parts[1],
			}
		}
		return m, c.startWorktreeOverlayCmd(uiWorktreeOpenIntent{
			OpenDelete:   true,
			DeleteTarget: target,
		})
	default:
		return m, sequenceCmds(c.model.reportOperatorFeedback(feedbackCommandError, worktreeUsageText), c.model.sendTransientStatusWithNoticeID(worktreeUsageText, uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, ""))
	}
}

func (c uiInputController) handleWorktreeSwitchCommand(token string) (tea.Model, tea.Cmd) {
	target := runtimeinput.NormalizePendingWorkArgument(token)
	return c.handleWorktreeTransitionCommand(runtimeinput.PendingWorkWorktreeTransition{
		Transition: runtimeinput.PendingWorkWorktreeTransitionEnter,
		Selector:   &target,
	})
}

func (c uiInputController) handleWorktreeTransitionCommand(transition runtimeinput.PendingWorkWorktreeTransition) (tea.Model, tea.Cmd) {
	m := c.model
	return m, m.worktreeTransitionCommand(transition)
}

func (m *uiModel) worktreeSwitchCommandForTarget(targetToken string) tea.Cmd {
	targetToken = runtimeinput.NormalizePendingWorkArgument(targetToken)
	return m.worktreeTransitionCommand(runtimeinput.PendingWorkWorktreeTransition{
		Transition: runtimeinput.PendingWorkWorktreeTransitionEnter,
		Selector:   &targetToken,
	})
}

func (m *uiModel) worktreeTransitionCommand(transition runtimeinput.PendingWorkWorktreeTransition) tea.Cmd {
	if m == nil {
		return nil
	}
	if target := m.newChatTarget(); target != nil {
		switch transition.Transition {
		case runtimeinput.PendingWorkWorktreeTransitionEnter:
			target.WorktreeSelector = transition.Selector
		case runtimeinput.PendingWorkWorktreeTransitionLeave:
			target.WorktreeSelector = nil
		}
		return m.inputController().stopWorktreeOverlayCmd()
	}
	var picker *worktreeListDestination
	if m.worktrees.open && m.worktrees.phase == uiWorktreeOverlayPhaseList {
		picker = m.worktrees.list
	}
	session, ok := m.presentationTarget.(uiKnownSessionTarget)
	if !ok {
		return m.sendTransientStatusWithNoticeID("No Session is available for a worktree switch", uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, "")
	}
	return m.enqueueWorktreeSwitch(worktreeTransitionRequest{
		transition: transition, service: m.worktreeMutationService(), sessionID: session.id, picker: picker,
	})
}

type worktreeTransitionRequest struct {
	transition runtimeinput.PendingWorkWorktreeTransition
	service    worktreeui.Service
	sessionID  runtimeids.SessionID
	picker     *worktreeListDestination
}

func (m *uiModel) enqueueWorktreeSwitch(request worktreeTransitionRequest) tea.Cmd {
	m.queuedWorktreeSwitches = append(m.queuedWorktreeSwitches, request)
	return m.startNextWorktreeSwitch()
}

func (m *uiModel) startNextWorktreeSwitch() tea.Cmd {
	if m.worktreeSwitch != nil || len(m.queuedWorktreeSwitches) == 0 {
		return nil
	}
	request := m.queuedWorktreeSwitches[0]
	m.queuedWorktreeSwitches[0] = worktreeTransitionRequest{}
	m.queuedWorktreeSwitches = m.queuedWorktreeSwitches[1:]
	m.worktreeSwitch = &request
	transition, service := request.transition, request.service
	return func() tea.Msg {
		var ack *worktreepb.ScheduledAcknowledgement
		var err error
		switch transition.Transition {
		case runtimeinput.PendingWorkWorktreeTransitionEnter:
			ack, err = service.Enter(*transition.Selector)
		case runtimeinput.PendingWorkWorktreeTransitionLeave:
			ack, err = service.Leave()
		default:
			err = fmt.Errorf("unknown Pending Work Worktree transition %q", transition.Transition)
		}
		return worktreeSwitchDoneMsg{ack: ack, err: err}
	}
}

func (m *uiModel) suggestedWorktreeSessionName() *string {
	if m.sessionName != nil {
		return m.sessionName
	}
	if cached, ok := m.runtimeClient().(interface {
		CachedMainView() (*runtimepb.MainView, bool)
	}); ok {
		if view, hasCached := cached.CachedMainView(); hasCached {
			return view.Session.SessionName
		}
	}
	return nil
}
