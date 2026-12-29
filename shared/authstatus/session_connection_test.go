package authstatus

import (
	"testing"

	"core/shared/config"
)

func TestSessionConnectionUsesSavedBindingAndGlobalCount(t *testing.T) {
	saved := config.ConnectionID("saved")
	settings := config.Settings{
		Connection: config.SingleConnection("default"),
		Connections: map[config.ConnectionID]config.ProviderConnection{
			"default": {Protocol: config.ConnectionChatGPT},
			saved:     {Protocol: config.ConnectionResponses, EnvironmentVariable: testString("KEY")},
		},
	}
	connection, err := SessionConnectionForDisplay(settings, &saved)
	if err != nil || connection == nil || connection.EnvironmentVariable == nil || *connection.EnvironmentVariable != "KEY" {
		t.Fatalf("saved binding = %+v, %v", connection, err)
	}
	delete(settings.Connections, "default")
	if facts, err := SessionConnectionForDisplay(settings, &saved); err != nil || facts != nil {
		t.Fatalf("single configured Connection = %+v, %v", facts, err)
	}
}

func TestSessionConnectionUnavailableBindings(t *testing.T) {
	saved := config.ConnectionID("saved")
	settings := config.Settings{Connections: map[config.ConnectionID]config.ProviderConnection{
		saved: {Protocol: config.ConnectionResponses}, "other": {Protocol: config.ConnectionChatGPT},
	}}
	if facts, err := SessionConnectionForDisplay(settings, nil); err != nil || facts != nil {
		t.Fatalf("unbound Session = %+v, %v", facts, err)
	}
	missing := config.ConnectionID("deleted")
	if facts, err := SessionConnectionForDisplay(settings, &missing); err == nil || facts != nil {
		t.Fatalf("deleted Connection = %+v, %v", facts, err)
	}
}
