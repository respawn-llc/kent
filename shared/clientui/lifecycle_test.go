package clientui

import "testing"

func TestRuntimeSubLifecycleTransitionTables(t *testing.T) {
	connection := NewRuntimeConnectionLifecycle(true)
	if !connection.IsDisconnected() {
		t.Fatal("expected controller reconnect loss to mark disconnected")
	}
	connection = NewRuntimeConnectionLifecycle(false)
	if connection.IsDisconnected() {
		t.Fatal("expected hydration/reconnect recovery to mark connected")
	}
}
