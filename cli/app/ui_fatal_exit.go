package app

import (
	"errors"

	"core/shared/textutil"
	tea "github.com/charmbracelet/bubbletea"
)

func (m *uiModel) handleFatalUIError(operatorMessage string, err error) tea.Cmd {
	if err == nil {
		err = errors.New("fatal UI error")
	}
	if m != nil && m.debugMode {
		panic(err)
	}
	return m.exitWithUIError(operatorMessage)
}

func (m *uiModel) exitWithUIError(operatorMessage string) tea.Cmd {
	if m != nil {
		if m.programStatus != nil {
			m.setTurnStatus(uiTurnPresentation{
				state: uiTurnError, message: textutil.OptionalExactString(
					terminalNotificationSingleLine(boundProgramStatusMessage(operatorMessage))),
			}, true)
			m.programStatus.fatal = true
		}
		m.exitAction = UIActionExit
		m.forcedLocalExit = true
		m.transientStatus = operatorMessage
		m.transientStatusKind = uiStatusNoticeError
	}
	return tea.Quit
}
