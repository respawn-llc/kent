package app

import runtimepb "core/shared/protoapi/gen/kent/api/runtime"

import (
	"context"
	"errors"
	"strings"

	"core/cli/app/internal/runtimeattach"
	"core/shared/clientui"
	"core/shared/config"
	"core/shared/protoapi"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	"core/shared/runtimeids"
	"core/shared/textutil"

	tea "github.com/charmbracelet/bubbletea"
	"google.golang.org/protobuf/proto"
)

func (m *uiModel) selectedSessionSettingsClient() sessionChatSettingsClient {
	target := m.presentationTarget.(uiKnownSessionTarget)
	return sessionChatSettingsClient{service: m.chatSettings, sessionID: target.id}
}

func (m *uiModel) runtimeClient() clientui.RuntimeClient {
	if m == nil {
		return nil
	}
	return m.engine
}

func (m *uiModel) hasRuntimeClient() bool {
	return m.runtimeClient() != nil
}

func (m *uiModel) chatSettingsMutationCommand(operation *chatsettingspb.MutationOperation) tea.Cmd {
	if m.newSessionTarget() != nil {
		return m.mutateNewSessionSettings(operation)
	}
	client := m.selectedSessionSettingsClient()
	return func() tea.Msg {
		response, err := client.MutateChatSettings(operation)
		return chatSettingsDoneMsg{operation: operation, response: response, err: err}
	}
}

func (m *uiModel) chatSettingsToggleCommand(
	operation *chatsettingspb.MutationOperation,
	requested string,
) tea.Cmd {
	if m.newSessionTarget() != nil {
		settings := m.projectedNewSessionSettings()
		if settings == nil {
			return m.mutateNewSessionSettings(operation)
		}
		resolved, err := resolveChatSettingsToggle(operation, requested, settings)
		if err != nil {
			return m.sendTransientStatusWithNoticeID(err.Error(), uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, "")
		}
		return m.mutateNewSessionSettings(resolved)
	}
	client := m.selectedSessionSettingsClient()
	return func() tea.Msg {
		settings, err := client.ReadChatSettings()
		if err != nil {
			return chatSettingsDoneMsg{operation: operation, err: err}
		}
		operation, err := resolveChatSettingsToggle(operation, requested, settings)
		if err != nil {
			return chatSettingsDoneMsg{operation: operation, err: err}
		}
		response, err := client.MutateChatSettings(operation)
		return chatSettingsDoneMsg{operation: operation, response: response, err: err}
	}
}

func resolveChatSettingsToggle(
	operation *chatsettingspb.MutationOperation,
	requested string,
	settings *chatsettingspb.Settings,
) (*chatsettingspb.MutationOperation, error) {
	requested = strings.ToLower(strings.TrimSpace(requested))
	switch operation.Operation.(type) {
	case *chatsettingspb.MutationOperation_Supervisor:
		switch requested {
		case "on":
			value := settings.Supervisor.Baseline
			if value == chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_OFF {
				value = chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_AFTER_EDITS
			}
			return &chatsettingspb.MutationOperation{Operation: &chatsettingspb.MutationOperation_Supervisor{Supervisor: value}}, nil
		case "off":
			return &chatsettingspb.MutationOperation{Operation: &chatsettingspb.MutationOperation_Supervisor{Supervisor: chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_OFF}}, nil
		case "":
			value := chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_OFF
			if settings.Supervisor.Value == chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_OFF {
				value = settings.Supervisor.Baseline
				if value == chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_OFF {
					value = chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_AFTER_EDITS
				}
			}
			return &chatsettingspb.MutationOperation{Operation: &chatsettingspb.MutationOperation_Supervisor{Supervisor: value}}, nil
		}
	case *chatsettingspb.MutationOperation_FastEnabled:
		value := settings.Fast != nil && settings.Fast.Value
		return enabledChatSettingsOperation(operation, requested, value)
	case *chatsettingspb.MutationOperation_QuestionsEnabled:
		return enabledChatSettingsOperation(operation, requested, settings.Questions.Enabled)
	case *chatsettingspb.MutationOperation_AutoCompactionEnabled:
		return enabledChatSettingsOperation(operation, requested, settings.AutoCompaction.Stored)
	default:
		return nil, errors.New("unsupported Chat settings toggle")
	}
	return nil, errors.New("invalid Chat settings toggle")
}

func enabledChatSettingsOperation(
	operation *chatsettingspb.MutationOperation,
	requested string,
	current bool,
) (*chatsettingspb.MutationOperation, error) {
	target := current
	switch requested {
	case "":
		target = !current
	case "on":
		target = true
	case "off":
		target = false
	default:
		return nil, errors.New("invalid Chat settings toggle")
	}
	switch operation.Operation.(type) {
	case *chatsettingspb.MutationOperation_FastEnabled:
		return &chatsettingspb.MutationOperation{Operation: &chatsettingspb.MutationOperation_FastEnabled{FastEnabled: target}}, nil
	case *chatsettingspb.MutationOperation_QuestionsEnabled:
		return &chatsettingspb.MutationOperation{Operation: &chatsettingspb.MutationOperation_QuestionsEnabled{QuestionsEnabled: target}}, nil
	case *chatsettingspb.MutationOperation_AutoCompactionEnabled:
		return &chatsettingspb.MutationOperation{Operation: &chatsettingspb.MutationOperation_AutoCompactionEnabled{AutoCompactionEnabled: target}}, nil
	default:
		return nil, errors.New("unsupported Chat settings toggle")
	}
}

func (m *uiModel) applyChatSettingsDone(msg chatSettingsDoneMsg) tea.Cmd {
	if msg.err != nil {
		if _, agent := msg.operation.GetOperation().(*chatsettingspb.MutationOperation_AgentRole); agent {
			return m.agentSettingsFailureNotice(msg.err, uiAgentPickerApply)
		}
		errText := runtimeattach.FormatSubmissionError(msg.err)
		return m.sendTransientStatusWithNoticeID(errText, uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, "")
	}
	response := msg.response
	settings := response.Settings
	m.applyChatSettingsProjection(settings)
	m.autoCompactionEnabled = response.Context.AutoCompactionEnabled
	m.status.snapshot.CompactionCount = int(response.Context.CompletedCompactionCount)
	m.setRuntimeContextUsage(m.currentRuntimeSessionID(), &runtimepb.ContextUsage{UsedTokens: int32(response.Context.UsedTokens), WindowTokens: int32(response.Context.ContextWindowTokens)})
	if rejected := response.Result.GetRejected(); rejected != nil {
		return m.sendTransientStatusWithNoticeID(
			chatSettingsRejectionNotices[rejected.Reason],
			uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, "",
		)
	}
	if !response.Result.GetApplied().GetChanged() {
		return nil
	}
	return m.sendTransientStatusWithNoticeID(
		chatSettingsSuccessNotice(msg.operation, settings),
		uiStatusNoticeSuccess, transientStatusDuration, uiStatusNoticeReplace,
		chatSettingsMutationNoticeID(msg.operation),
	)
}

func (m *uiModel) applyChatSettingsProjection(settings *chatsettingspb.Settings) {
	if m.newSessionTarget() == nil {
		m.sessionSettings = settings
		m.sessionSettingsErr = nil
	}
	m.modelName = settings.SelectedAgent.Model
	m.thinkingLevel = settings.SelectedAgent.Thinking
	m.fastModeAvailable = settings.Fast != nil
	m.fastModeEnabled = settings.Fast != nil && settings.Fast.Value
	m.reviewerMode = supervisorRuntimeMode(settings.Supervisor.Value)
	m.reviewerEnabled = settings.Supervisor.Value != chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_OFF
	m.questionsEnabled = settings.Questions.Enabled
	m.modelContractLocked = settings.CachingLocked
	m.status.snapshot.AgentRole = textutil.OptionalTrimmedString(config.NormalizeSubagentSelector(settings.SelectedAgent.Role))
}

func chatSettingsMutationNoticeID(operation *chatsettingspb.MutationOperation) string {
	switch operation.Operation.(type) {
	case *chatsettingspb.MutationOperation_Supervisor:
		return supervisorNoticeID
	case *chatsettingspb.MutationOperation_Thinking:
		return thinkingNoticeID
	case *chatsettingspb.MutationOperation_FastEnabled:
		return fastModeNoticeID
	case *chatsettingspb.MutationOperation_QuestionsEnabled:
		return questionsNoticeID
	case *chatsettingspb.MutationOperation_AutoCompactionEnabled:
		return autoCompactionNoticeID
	case *chatsettingspb.MutationOperation_AgentRole:
		return "session-setting:agent"
	default:
		panic("validated Chat settings mutation kind is exhaustive")
	}
}

func chatSettingsSuccessNotice(operation *chatsettingspb.MutationOperation, settings *chatsettingspb.Settings) string {
	switch operation.Operation.(type) {
	case *chatsettingspb.MutationOperation_AgentRole:
		return "Agent: " + settings.SelectedAgent.Role
	case *chatsettingspb.MutationOperation_Supervisor:
		return "Supervisor: " + chatSettingsSupervisorNotices[settings.Supervisor.Value]
	case *chatsettingspb.MutationOperation_Thinking:
		return "Thinking: " + settings.SelectedAgent.Thinking
	case *chatsettingspb.MutationOperation_FastEnabled:
		return "Fast: " + chatSettingsOnOffValues[settings.Fast != nil && settings.Fast.Value]
	case *chatsettingspb.MutationOperation_QuestionsEnabled:
		return "Questions: " + chatSettingsOnOffValues[settings.Questions.Enabled]
	case *chatsettingspb.MutationOperation_AutoCompactionEnabled:
		return "Auto-compaction: " + chatSettingsOnOffValues[settings.AutoCompaction.Stored]
	}
	panic("invalid Chat settings mutation operation kind")
}

func supervisorRuntimeMode(value chatsettingspb.SupervisorValue) string {
	switch value {
	case chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_OFF:
		return "off"
	case chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_AFTER_EDITS:
		return "edits"
	case chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_ALWAYS:
		return "all"
	default:
		panic("invalid supervisor value")
	}
}

var chatSettingsOnOffValues = map[bool]string{false: "off", true: "on"}

var chatSettingsSupervisorNotices = map[chatsettingspb.SupervisorValue]string{chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_OFF: "Off", chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_AFTER_EDITS: "After edits", chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_ALWAYS: "Always"}

var chatSettingsRejectionNotices = map[chatsettingspb.MutationRejectionReason]string{chatsettingspb.MutationRejectionReason_MUTATION_REJECTION_REASON_AGENT_LOCKED: "Agent is locked", chatsettingspb.MutationRejectionReason_MUTATION_REJECTION_REASON_AGENT_UNAVAILABLE: "Agent is unavailable", chatsettingspb.MutationRejectionReason_MUTATION_REJECTION_REASON_THINKING_UNAVAILABLE: "Thinking is unavailable", chatsettingspb.MutationRejectionReason_MUTATION_REJECTION_REASON_FAST_UNAVAILABLE: "Fast mode is unavailable", chatsettingspb.MutationRejectionReason_MUTATION_REJECTION_REASON_AUTO_COMPACTION_POLICY_LOCKED: "Auto-compaction is unavailable"}

type sessionRename struct {
	request *runtimepb.SetSessionNameRequest
	desired *runtimepb.SessionNameMutation
}

func (m *uiModel) renameCommand(mutation *runtimepb.SessionNameMutation) tea.Cmd {
	if m == nil || m.newSessionTarget() != nil {
		return nil
	}
	sessionID := m.currentRuntimeSessionID()
	if pending := m.pendingRename; pending != nil && pending.request.SessionId == sessionID {
		pending.desired = mutation
		return nil
	}
	rename := &sessionRename{
		request: &runtimepb.SetSessionNameRequest{SessionId: sessionID, Mutation: mutation},
		desired: mutation,
	}
	m.pendingRename = rename
	controls := m.sessionControls
	return func() tea.Msg {
		err := runtimeControlCallNoResult(func(ctx context.Context) error {
			return controls.SetSessionName(ctx, rename.request)
		})
		return renameDoneMsg{rename: rename, err: err}
	}
}

func (m *uiModel) applyRenameDone(msg renameDoneMsg) tea.Cmd {
	rename := msg.rename
	if rename == nil || rename != m.pendingRename {
		return nil
	}
	m.pendingRename = nil
	if rename.request.SessionId != m.currentRuntimeSessionID() {
		return nil
	}
	m.observeRuntimeRequestResult(msg.err)
	if msg.err != nil {
		return m.runtimeControlFailure(msg.err)
	}
	name, err := protoapi.SessionNameFromMutation(rename.request.Mutation)
	if err != nil {
		return m.sendTransientStatusWithNoticeID(err.Error(), uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, "")
	}
	m.sessionName = name
	var followUp tea.Cmd
	if !proto.Equal(rename.desired, rename.request.Mutation) {
		followUp = m.renameCommand(rename.desired)
	}
	return sequenceCmds(tea.SetWindowTitle(m.sessionTitle()), followUp)
}

func (m *uiModel) interruptCommand() tea.Cmd {
	if m == nil || m.newSessionTarget() != nil {
		return nil
	}
	interrupt := &uiPendingInterrupt{sessionID: runtimeids.SessionIDFromProto(m.currentRuntimeSessionID())}
	if step := m.runtimeControlStep(); step != nil {
		stepID, err := runtimeids.ParseStepID(step.StepId)
		if err != nil {
			panic(err)
		}
		interrupt.stepID = &stepID
	}
	m.pendingInterrupt = interrupt
	controls := m.sessionLiveControls
	return func() tea.Msg {
		err := runtimeControlCallNoResult(func(ctx context.Context) error {
			_, err := controls.LiveStop(ctx, &runtimepb.LiveStopRequest{SessionId: protoapi.SessionSelectorToProto(interrupt.sessionID)})
			return err
		})
		return interruptDoneMsg{interrupt: interrupt, err: err}
	}
}

func (m *uiModel) applyInterruptDone(msg interruptDoneMsg) tea.Cmd {
	if msg.interrupt == nil || msg.interrupt != m.pendingInterrupt ||
		msg.interrupt.sessionID.String() != m.currentRuntimeSessionID() {
		return nil
	}
	m.observeRuntimeRequestResult(msg.err)
	if msg.err != nil {
		m.pendingInterrupt = nil
		return sequenceCmds(m.startRuntimeMainViewRefresh(), m.runtimeControlFailure(msg.err))
	}
	return m.startRuntimeMainViewRefresh()
}

func (m *uiModel) runtimeControlFailure(err error) tea.Cmd {
	errText := runtimeattach.FormatSubmissionError(err)
	return sequenceCmds(
		m.reportOperatorFeedback(feedbackCommandError, errText),
		m.sendTransientStatusWithNoticeID(errText, uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, ""),
	)
}
