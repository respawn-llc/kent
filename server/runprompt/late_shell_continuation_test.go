package runprompt

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	modelstub "core/internal/testharness/pty/blackbox"
	"core/internal/testharness/requestfixture"
	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	shelltool "core/server/tools/shell"
	runpromptpb "core/shared/protoapi/gen/kent/api/run_prompt"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/toolspec"
)

func TestRunPromptIdleContinuationAcceptsAfterLateShellNotice(t *testing.T) {
	for _, test := range []struct {
		name  string
		agent bool
	}{
		{name: "Agent caller", agent: true},
		{name: "human caller"},
	} {
		t.Run(test.name, func(t *testing.T) {
			runPromptLateShellNoticeContinuation(t, test.agent)
		})
	}
}

func runPromptLateShellNoticeContinuation(t *testing.T, agent bool) {
	t.Helper()
	const promptText = "continue after the shell result"
	noticeStarted := make(chan map[string]any, 1)
	promptRequest := make(chan map[string]any, 1)
	releaseNotice := make(chan struct{})
	var releaseOnce sync.Once
	unblockNotice := func() {
		releaseOnce.Do(func() { close(releaseNotice) })
	}
	var providerCalls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "invalid provider request", http.StatusBadRequest)
			return
		}
		switch providerCalls.Add(1) {
		case 1:
			args, err := json.Marshal(map[string]any{
				"cmd":           "read -r release; echo late-shell-result",
				"shell":         "/bin/sh",
				"login":         false,
				"tty":           true,
				"yield_time_ms": 1,
			})
			if err != nil {
				http.Error(w, "invalid shell arguments", http.StatusInternalServerError)
				return
			}
			writeRunPromptExecCommandResponse(w, args)
		case 2:
			if _, ok := findRunPromptFunctionCallOutput(payload); !ok {
				http.Error(w, "missing shell result", http.StatusBadRequest)
				return
			}
			modelstub.WriteCompletedResponseStream(w, "initial run outcome", 1, 1)
		case 3:
			noticeStarted <- payload
			<-releaseNotice
			modelstub.WriteCompletedResponseStream(w, "background notice outcome", 1, 1)
		case 4:
			promptRequest <- payload
			modelstub.WriteCompletedResponseStream(w, "submitted prompt outcome", 1, 1)
		default:
			http.Error(w, "unexpected provider request", http.StatusBadRequest)
		}
	}))
	defer provider.Close()
	defer unblockNotice()

	fixture := newHeadlessRunPromptTestFixture(t, provider.URL)
	fixture.settings.Settings.EnabledTools = map[toolspec.ID]bool{toolspec.ToolExecCommand: true}
	target := fixture.createSession(t, sessioncontract.SessionCategoryMain)
	var callerID *string
	var expectedAgentMessage string
	if agent {
		caller := fixture.createSession(t, sessioncontract.SessionCategoryMain)
		id := caller.Meta().SessionID
		callerID = &id
		message := runtime.NewAgentSteer(caller.Identity(), promptText).Message()
		if message.Content == nil {
			t.Fatal("Agent steer has no content")
		}
		expectedAgentMessage = *message.Content
	}
	sessionID := mustRunPromptSessionID(t, target.Meta().SessionID)

	background, err := shelltool.NewManager(fixture.root, shelltool.WithMinimumExecToBgTime(time.Millisecond))
	if err != nil {
		t.Fatalf("create background shell manager: %v", err)
	}
	t.Cleanup(func() {
		if err := background.Close(); err != nil {
			t.Errorf("close background shell manager: %v", err)
		}
	})

	history := &gatedPromptHistoryStore{
		started: make(chan struct{}),
		release: make(chan struct{}),
		skip:    1,
	}
	defer history.Release()
	var acceptedCount atomic.Int32
	acceptedSignal := make(chan struct{}, 1)
	client := fixture.newClient(t, history, background, func(event runtime.Event) {
		if event.Kind == runtime.EventQueuedUserMessageStatus &&
			event.QueuedUserMessageStatus != nil &&
			event.QueuedUserMessageStatus.Status == runtime.QueuedUserMessageAccepted {
			acceptedCount.Add(1)
			select {
			case acceptedSignal <- struct{}{}:
			default:
			}
		}
	})

	initial := testsetup.Start(func() (*runpromptpb.Success, error) {
		return client.RunPrompt(t.Context(), requestfixture.RunPrompt(t, serverapi.RunPromptRequest{
			Intent: serverapi.OpenExistingSessionLaunchIntent(sessionID),
			Prompt: "start the deferred shell",
		}), nil)
	})
	initialResult := <-initial
	if initialResult.Err != nil {
		t.Fatalf("initial RunPrompt: %v", initialResult.Err)
	}
	if initialResult.Value.GetFinalAnswer() != "initial run outcome" {
		t.Fatalf("initial RunPrompt final = %q, want initial run outcome", initialResult.Value.GetFinalAnswer())
	}
	if got := acceptedCount.Load(); got != 1 {
		t.Fatalf("accepted queued prompts after initial Run = %d, want one", got)
	}
	select {
	case <-acceptedSignal:
	default:
	}
	var shellID *string
	for _, snapshot := range background.List() {
		if snapshot.OwnerSessionID == sessionID.String() && snapshot.Running && snapshot.Backgrounded {
			id := snapshot.ID
			shellID = &id
			break
		}
	}
	if shellID == nil {
		t.Fatal("initial Run did not leave a running correlated background shell")
	}
	if *shellID == "" {
		t.Fatal("initial Run left a background shell with an empty ID")
	}

	done := testsetup.Start(func() (*runpromptpb.Success, error) {
		return client.RunPrompt(t.Context(), requestfixture.RunPrompt(t, serverapi.RunPromptRequest{
			Intent:          serverapi.OpenExistingSessionLaunchIntent(sessionID),
			CallerSessionID: callerID,
			Prompt:          promptText,
		}), nil)
	})

	select {
	case <-history.started:
	case <-time.After(10 * time.Second):
		t.Fatal("prompt history was not gated during idle continuation")
	}
	if _, err := background.WriteStdin(t.Context(), shelltool.WriteRequest{
		SessionID: *shellID,
		Input:     "\n",
		YieldTime: time.Millisecond,
	}); err != nil {
		t.Fatalf("complete background shell: %v", err)
	}
	var noticePayload map[string]any
	select {
	case noticePayload = <-noticeStarted:
	case got := <-done:
		t.Fatalf("RunPrompt finished before the notice request was released: response=%+v err=%v", got.Value, got.Err)
	case <-time.After(10 * time.Second):
		t.Fatal("late shell notice did not reach the provider")
	}

	history.Release()
	acceptanceDeadline := time.NewTimer(10 * time.Second)
	defer acceptanceDeadline.Stop()
	for acceptedCount.Load() < 2 {
		select {
		case <-acceptedSignal:
		case got := <-done:
			unblockNotice()
			t.Fatalf("RunPrompt ended before accepting its prompt: response=%+v err=%v", got.Value, got.Err)
		case <-acceptanceDeadline.C:
			unblockNotice()
			t.Fatal("RunPrompt did not accept its prompt while the notice response was held")
		}
	}
	if got := acceptedCount.Load(); got != 2 {
		unblockNotice()
		t.Fatalf("accepted queued prompts before releasing notice response = %d, want two total", got)
	}
	unblockNotice()

	select {
	case got := <-done:
		if got.Err != nil {
			t.Fatalf("RunPrompt error: %v", got.Err)
		}
		if got.Value == nil || got.Value.GetFinalAnswer() != "submitted prompt outcome" {
			t.Fatalf("RunPrompt response = %+v, want the accepting execution's prompt result", got.Value)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunPrompt did not observe the accepting execution")
	}
	if got := acceptedCount.Load(); got != 2 {
		t.Fatalf("accepted queued prompts after continuation = %d, want initial prompt and one follow-up", got)
	}
	if got := providerCalls.Load(); got != 4 {
		t.Fatalf("provider calls = %d, want shell setup, notice, and prompt requests", got)
	}
	select {
	case request := <-promptRequest:
		wantRole := "user"
		wantContent := promptText
		if agent {
			wantRole = "developer"
			wantContent = expectedAgentMessage
		}
		if !providerRequestContainsMessage(request, wantRole, wantContent) {
			t.Fatalf("second provider request did not contain the attributed prompt: %#v", request["input"])
		}
	default:
		t.Fatal("prompt provider request was not observed")
	}

	targetStore, err := session.OpenByID(fixture.root, sessionID.String(), fixture.storeOptions...)
	if err != nil {
		t.Fatalf("open continued session: %v", err)
	}
	records, err := sessiontest.CollectRecords(targetStore)
	if err != nil {
		t.Fatalf("read continued session records: %v", err)
	}
	var noticeCount int
	var noticeContent *string
	for _, record := range records {
		payload, err := record.Payload()
		if err != nil {
			t.Fatalf("decode transcript record: %v", err)
		}
		message, ok := payload.(session.MessageRecord)
		if !ok {
			continue
		}
		if message.MessageType != nil && *message.MessageType == session.MessageTypeBackgroundNotice {
			noticeCount++
			noticeContent = message.Content
		}
	}
	if noticeCount != 1 || noticeContent == nil {
		t.Fatalf("transcript background notices=%d, want one notice with content", noticeCount)
	}
	if !providerRequestContainsMessage(noticePayload, "developer", *noticeContent) {
		t.Fatalf("first provider request did not contain the transcript's background notice: %#v", noticePayload["input"])
	}
	wantRole := session.MessageRoleUser
	wantContent := promptText
	var wantMessageType *session.MessageType
	if agent {
		wantRole = session.MessageRoleDeveloper
		wantContent = expectedAgentMessage
		messageType := session.MessageTypeAgentSteer
		wantMessageType = &messageType
	}
	assertSingleRunPromptSubmission(t, records, promptText, wantContent, wantRole, wantMessageType)
}

func providerRequestContainsMessage(request map[string]any, role string, content string) bool {
	input, ok := request["input"].([]any)
	if !ok {
		return false
	}
	return providerContainsMessage(input, role, content)
}
