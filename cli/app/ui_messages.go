package app

import (
	"context"
	"os/exec"
	"strings"
	"time"

	"core/cli/app/commands"
	"core/shared/clientui"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	processpb "core/shared/protoapi/gen/kent/api/process"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeids"
)

type promptHistoryPersistErrMsg struct {
	err error
}

type promptCatalogRefreshDoneMsg struct {
	entries []commands.PromptCommandCatalogEntry
	err     error
}

type committedEntryPersistDoneMsg struct {
	noticeID string
	role     string
	text     string
	err      error
}

type goalRuntimeOperation string

const (
	goalRuntimeShow       goalRuntimeOperation = "show"
	goalRuntimeCheckSet   goalRuntimeOperation = "check_set"
	goalRuntimeCheckClear goalRuntimeOperation = "check_clear"
	goalRuntimeSet        goalRuntimeOperation = "set"
	goalRuntimePause      goalRuntimeOperation = "pause"
	goalRuntimeResume     goalRuntimeOperation = "resume"
	goalRuntimeComplete   goalRuntimeOperation = "complete"
	goalRuntimeClear      goalRuntimeOperation = "clear"
)

type goalRuntimeDoneMsg struct {
	token          uint64
	sessionID      string
	mutationSerial uint64
	operation      goalRuntimeOperation
	objective      string
	goal           *runtimepb.GoalView
	setResult      *runtimepb.GoalSetSuccess
	mutation       *runtimepb.GoalMutationSuccess
	diagnostic     error
	err            error
}

type runtimeControlOperation string

const (
	runtimeControlSetSessionName runtimeControlOperation = "set_session_name"
	runtimeControlInterrupt      runtimeControlOperation = "interrupt"
)

type runtimeControlDoneMsg struct {
	interrupt *uiPendingInterrupt
	token     uint64
	sessionID string
	operation runtimeControlOperation
	name      *runtimepb.SessionNameMutation
	err       error
}

type chatSettingsDoneMsg struct {
	operation *chatsettingspb.MutationOperation
	response  *chatsettingspb.MutationSuccess
	err       error
}

type injectedQueueCreateDoneMsg struct {
	selectedSessionID *string
	diagnostic        error
	pending           *injectedRuntimeQueueItem
	item              clientui.QueuedUserMessage
	err               error
}

type compactDoneMsg struct {
	diagnostic    error
	sessionID     runtimeids.SessionID
	submittedText string
	invoked       bool
	err           error
}

type spinnerTickMsg struct {
	token uint64
	at    time.Time
}

type processListRefreshTickMsg struct{}

type processListRefreshDoneMsg struct {
	entries []*processpb.BackgroundProcess
	err     error
}

type processActionDoneMsg struct {
	surfaceGeneration uint64
	inputDraftToken   uint64
	action            string
	id                string
	output            string
	logPath           string
	editorCmd         *exec.Cmd
	err               error
}

type openProcessLogsDoneMsg struct {
	err error
}

type clearTransientStatusMsg struct {
	token uint64
}

type uiModelProbeMessage interface {
	probeUIModel(*uiModel)
}

type runtimeConnectionStateChangedMsg struct {
	scope context.Context
	err   error
}

type runtimeMainViewRefreshedMsg struct {
	token       uint64
	scope       context.Context
	replacement *ongoingReplacementObservation
	view        *runtimepb.MainView
	err         error
}

type runtimeDormancyReadMsg struct {
	scope           context.Context
	replacement     *ongoingReplacementObservation
	dispatchVersion *runtimepb.ReadModelVersion
	view            *runtimepb.MainView
	err             error
}

type runtimeMainViewRetryMsg struct {
	token uint64
	scope context.Context
}

type detailTranscriptLoadMsg struct {
	pending *uiPendingDetailTranscriptRequest
	page    *transcriptpb.Page
	err     error
}

type terminalSequenceWriteErrMsg struct {
	err error
}

type clipboardPasteDoneMsg struct {
	Target         uiClipboardPasteTarget
	MainDraftToken uint64
	AskToken       uint64
	Content        uiClipboardContent
	Err            error
}

type clipboardImageDiscardDoneMsg struct {
	Err error
}

type clipboardTextCopyDoneMsg struct {
	operationToken *uint64
	Err            error
}

type promptDeliveryOrigin uint8

const (
	promptDeliveryLive promptDeliveryOrigin = iota
	promptDeliveryHydration
)

type askEvent struct {
	prompt             *transcriptpb.Prompt
	statusPreview      string
	resolvedToolCallID runtimeids.ToolCallID
	origin             promptDeliveryOrigin
}

func (e askEvent) toolCallID() string {
	if strings.TrimSpace(string(e.resolvedToolCallID)) != "" {
		return strings.TrimSpace(string(e.resolvedToolCallID))
	}
	return strings.TrimSpace(string(transcriptPromptToolCallID(e.prompt)))
}

func (e askEvent) isResolution() bool {
	return strings.TrimSpace(string(e.resolvedToolCallID)) != ""
}

type askEventMsg struct {
	event askEvent
}

type missingPromptRehydrationMsg struct {
	scope missingPromptRecoveryScope
}

type uiStatusNoticeKind uint8

const (
	uiStatusNoticeInfo uiStatusNoticeKind = iota
	uiStatusNoticeSuccess
	uiStatusNoticeWarning
	uiStatusNoticeError
)

type uiStatusNotice struct {
	Text          string
	Kind          uiStatusNoticeKind
	Duration      time.Duration
	NoticeID      string
	DetailRequest *uiPendingDetailTranscriptRequest
}

type uiStatusNoticeDelivery uint8

const (
	uiStatusNoticeReplace uiStatusNoticeDelivery = iota
	uiStatusNoticeQueue
)
