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
	if m == nil || m.fatalExitMessage != nil {
		return tea.Quit
	}
	m.exitAction = UIActionExit
	m.forcedLocalExit = true
	if m.programStatus != nil {
		m.setTurnStatus(uiTurnPresentation{
			state:   uiTurnError,
			message: textutil.OptionalExactString(notificationMarkdownPreview(programStatusSourcePrefix(operatorMessage), m.markdownLinks)),
		}, true)
	}
	m.fatalExitMessage = &operatorMessage
	return tea.Quit
}
