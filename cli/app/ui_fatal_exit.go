package app

import (
	"errors"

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
		writeErr := m.writeProgramStatus(programStatusReport{
			state:   programStatusError,
			message: notificationMarkdownPreview(operatorMessage, m.markdownLinks),
		}, true)
		if writeErr != nil {
			m.logf("app.fatal program_status_error=%q", writeErr)
			operatorMessage = errors.Join(errors.New(operatorMessage), writeErr).Error()
		}
	}
	m.fatalExitMessage = &operatorMessage
	return tea.Quit
}
