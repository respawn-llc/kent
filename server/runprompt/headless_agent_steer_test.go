package runprompt

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	modelstub "core/internal/testharness/pty/blackbox"
	"core/internal/testharness/requestfixture"
	"core/server/agentruntime"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
)

func TestRunPromptSenderProvenance(t *testing.T) {
	tests := map[string]struct {
		agent  bool
		create bool
	}{
		"agent-created":   {agent: true, create: true},
		"agent-continued": {agent: true},
		"human-created":   {create: true},
		"human-continued": {},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			runPromptSenderProvenanceCase(t, test.agent, test.create)
		})
	}
}

func runPromptSenderProvenanceCase(t *testing.T, agent bool, create bool) {
	t.Helper()
	ctx := context.Background()
	prompt := "delegate this task"
	var providerPayload map[string]any
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&providerPayload); err != nil {
			http.Error(w, "invalid provider request", http.StatusBadRequest)
			return
		}
		modelstub.WriteCompletedResponseStream(w, "done", 1, 1)
	}))
	defer provider.Close()

	fixture := newHeadlessRunPromptTestFixture(t, provider.URL)

	var callerID *string
	var callerIdentity *runtimeids.SessionIdentity
	if agent {
		caller := fixture.createSession(t, sessioncontract.SessionCategoryMain)
		id := caller.Meta().SessionID
		callerID = &id
		identity := caller.Identity()
		callerIdentity = &identity
	}
	var targetID string
	if !create {
		target := fixture.createSession(t, sessioncontract.SessionCategoryMain)
		targetID = target.Meta().SessionID
	}

	wantContent := prompt
	wantRole := session.MessageRoleUser
	var wantMessageType *session.MessageType
	if agent {
		steer := runtime.NewAgentSteer(*callerIdentity, prompt)
		message := steer.Message()
		if message.Content == nil {
			t.Fatal("NewAgentSteer returned absent content")
		}
		wantContent = *message.Content
		wantRole = session.MessageRoleDeveloper
		messageType := session.MessageTypeAgentSteer
		wantMessageType = &messageType
	}

	if agent && !create {
		fixture.settings.Settings.Subagents[config.DefaultSubagentRole] = config.SubagentRole{
			AgentCallable: false,
			Sources: map[string]config.Origin{"agent_callable": {
				Kind: config.SourceInput, Property: config.PropertyAddress{Key: "agent_callable"},
			}},
		}
	}
	history := &recordingPromptHistoryStore{}
	client := fixture.newClient(t, history, nil, nil)

	var intent serverapi.SessionLaunchIntent
	if create {
		if agent {
			intent = serverapi.CreateNewSessionLaunchIntent(
				serverapi.ParentAgentSessionCreateOrigin(callerIdentity.ID),
			)
		} else {
			intent = serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin())
		}
	} else {
		intent = serverapi.OpenExistingSessionLaunchIntent(mustRunPromptSessionID(t, targetID))
	}
	response, err := client.RunPrompt(ctx, requestfixture.RunPrompt(t, serverapi.RunPromptRequest{
		Intent:          intent,
		CallerSessionID: callerID,
		Prompt:          prompt,
	}), nil)
	if err != nil {
		t.Fatalf("RunPrompt: %v", err)
	}
	if !create && response.SessionId != targetID {
		t.Fatalf("continued session id = %q, want %q", response.SessionId, targetID)
	}
	if len(history.entries) != 1 || history.entries[0].Text != wantContent {
		t.Fatalf("prompt history = %+v, want one entry with submitted representation", history.entries)
	}

	target, err := session.OpenByID(fixture.root, response.SessionId, fixture.storeOptions...)
	if err != nil {
		t.Fatalf("OpenByID target: %v", err)
	}
	records, err := sessiontest.CollectRecords(target)
	if err != nil {
		t.Fatalf("CollectRecords target: %v", err)
	}
	var submitted *session.MessageRecord
	for _, record := range records {
		payload, err := record.Payload()
		if err != nil {
			t.Fatalf("read target event payload: %v", err)
		}
		message, ok := payload.(session.MessageRecord)
		if !ok || !matchesRunPromptSubmission(message, prompt, wantContent) {
			continue
		}
		submitted = &message
		break
	}
	if submitted == nil {
		t.Fatalf("target transcript does not contain the submitted assignment")
	}
	assertRunPromptSubmissionAttribution(t, *submitted, wantContent, wantRole, wantMessageType)

	input, ok := providerPayload["input"].([]any)
	if !ok {
		t.Fatalf("provider input = %#v, want structured input items", providerPayload["input"])
	}
	providerRole := "user"
	if agent {
		providerRole = "developer"
	}
	if !providerContainsMessage(input, providerRole, wantContent) {
		t.Fatalf("provider input does not contain the submitted assignment: %#v", input)
	}
}

func providerContainsMessage(items []any, wantRole string, wantContent string) bool {
	for _, rawItem := range items {
		item, ok := rawItem.(map[string]any)
		if !ok || item["type"] != "message" || item["role"] != wantRole {
			continue
		}
		content, ok := item["content"].([]any)
		if !ok {
			continue
		}
		for _, rawPart := range content {
			part, ok := rawPart.(map[string]any)
			if ok && part["text"] == wantContent {
				return true
			}
		}
	}
	return false
}
