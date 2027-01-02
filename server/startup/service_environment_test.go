package startup

import (
	"errors"
	"testing"

	"core/server/commandenv"
)

func TestServiceEnvironmentAfterCaptureCarriesTheStartupEnvironment(t *testing.T) {
	resolver, err := commandenv.NewResolver([]string{"PATH=/usr/bin"})
	if err != nil {
		t.Fatal(err)
	}
	captured, err := commandenv.NewEnvironment([]string{"PATH=/usr/bin", "JAVA_HOME=/developer/java"})
	if err != nil {
		t.Fatal(err)
	}

	serviceEnvironment, err := serviceEnvironmentAfterCapture(resolver, captured, nil)
	if err != nil {
		t.Fatal(err)
	}
	if serviceEnvironment == nil {
		t.Fatal("service startup environment is missing")
	}
	childEnvironment, err := serviceEnvironment.ChildEnvironment("/kent/config", false)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := childEnvironment.Lookup("JAVA_HOME"); !ok || got != "/developer/java" {
		t.Fatalf("startup JAVA_HOME = %q, present %t", got, ok)
	}
}

func TestServiceEnvironmentAfterCaptureRejectsCaptureFailure(t *testing.T) {
	resolver, err := commandenv.NewResolver([]string{"PATH=/usr/bin"})
	if err != nil {
		t.Fatal(err)
	}
	captureErr := errors.New("account shell failed")

	serviceEnvironment, err := serviceEnvironmentAfterCapture(resolver, commandenv.Environment{}, captureErr)
	if err == nil {
		t.Fatal("service environment was accepted after capture failure")
	}
	if serviceEnvironment != nil {
		t.Fatal("service environment was returned after capture failure")
	}
	if !errors.Is(err, captureErr) {
		t.Fatalf("capture error = %v, want %v", err, captureErr)
	}
}
