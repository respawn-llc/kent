package commandenv

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"core/shared/config"
)

type inMemoryEnvironmentCapturer struct {
	launch       Environment
	captured     []Environment
	captureError error
	calls        int
}

func (c *inMemoryEnvironmentCapturer) Capture(context.Context) (Environment, error) {
	c.calls++
	if c.captureError != nil {
		return Environment{}, c.captureError
	}
	captured := c.captured[c.calls-1]
	return captured, nil
}

func (c *inMemoryEnvironmentCapturer) LaunchEnvironment() Environment {
	return c.launch
}

func TestChildEnvironmentPreservesKentRoutingAndLaunchCI(t *testing.T) {
	resolver, err := NewResolver([]string{
		"PATH=/usr/bin",
		"CI=launch",
		"KENT_SERVER_HOST=launch-host",
		"KENT_SERVER_PORT=launch-port",
	})
	if err != nil {
		t.Fatal(err)
	}
	startup, err := NewEnvironment([]string{
		"PATH=/developer/bin",
		"CI=profile",
		"KENT_PERSISTENCE_ROOT=/profile-root",
		"KENT_SERVER_HOST=profile-host",
		"KENT_SERVER_PORT=profile-port",
		"KENT_SESSION_ID=profile-session",
		"KENT_STEP_ID=profile-step",
	})
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewServiceEnvironment(resolver, startup)
	if err != nil {
		t.Fatal(err)
	}

	child, err := service.ChildEnvironment("/kent/config", true)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"PATH":                  "/developer/bin",
		"CI":                    "launch",
		"KENT_PERSISTENCE_ROOT": "/kent/config",
		"KENT_SERVER_HOST":      "launch-host",
		"KENT_SERVER_PORT":      "launch-port",
	} {
		got, present := child.Lookup(key)
		if !present || got != want {
			t.Errorf("%s = %q, present %t; want %q", key, got, present, want)
		}
	}
	for _, key := range []string{"KENT_SESSION_ID", "KENT_STEP_ID"} {
		if _, present := child.Lookup(key); present {
			t.Errorf("%s was inherited from the captured environment", key)
		}
	}
}

func TestServiceEnvironmentSelectsNativeOrManagedCommandEnvironment(t *testing.T) {
	nativeEntries := []string{"=C:=C:\\work", "PATH=/launch/bin", "term=lowercase", "TERM=dumb"}
	var noService *ServiceEnvironment
	native, err := noService.ChildCommandEnvironment(nativeEntries, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := native.Entries(); !reflect.DeepEqual(got, nativeEntries) {
		t.Fatalf("native child exports = %#v, want %#v", got, nativeEntries)
	}

	launch, err := NewEnvironment([]string{"PATH=/usr/bin", "CI=launch"})
	if err != nil {
		t.Fatal(err)
	}
	startup, err := NewEnvironment([]string{"PATH=/developer/bin", "JAVA_HOME=/developer/java"})
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewServiceEnvironment(&inMemoryEnvironmentCapturer{launch: launch}, startup)
	if err != nil {
		t.Fatal(err)
	}
	managed, err := service.ChildCommandEnvironment(nil, "/kent/config", false)
	if err != nil {
		t.Fatal(err)
	}
	selected, isManaged := managed.ManagedEnvironment()
	if !isManaged {
		t.Fatal("service child environment lost managed PATH lookup")
	}
	if path, present := selected.Lookup("PATH"); !present || path != "/developer/bin" {
		t.Fatalf("managed child PATH = %q, present %t", path, present)
	}
	if javaHome, present := selected.Lookup("JAVA_HOME"); !present || javaHome != "/developer/java" {
		t.Fatalf("managed child JAVA_HOME = %q, present %t", javaHome, present)
	}
}

func TestChildEnvironmentPreservesEmptyAndAbsentLaunchCI(t *testing.T) {
	for _, test := range []struct {
		name        string
		launch      []string
		wantPresent bool
		wantValue   string
	}{
		{name: "empty", launch: []string{"PATH=/usr/bin", "CI="}, wantPresent: true},
		{name: "absent", launch: []string{"PATH=/usr/bin"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolver, err := NewResolver(test.launch)
			if err != nil {
				t.Fatal(err)
			}
			startup, err := NewEnvironment([]string{"PATH=/developer/bin", "CI=profile"})
			if err != nil {
				t.Fatal(err)
			}
			service, err := NewServiceEnvironment(resolver, startup)
			if err != nil {
				t.Fatal(err)
			}
			child, err := service.ChildEnvironment("/kent/config", true)
			if err != nil {
				t.Fatal(err)
			}
			got, present := child.Lookup("CI")
			if present != test.wantPresent || got != test.wantValue {
				t.Fatalf("CI = %q, present %t; want %q, present %t", got, present, test.wantValue, test.wantPresent)
			}
		})
	}
}

func TestChildEnvironmentAddsCanonicalRootWhenCaptureOmitsIt(t *testing.T) {
	resolver, err := NewResolver([]string{"PATH=/usr/bin"})
	if err != nil {
		t.Fatal(err)
	}
	startup, err := NewEnvironment([]string{"PATH=/developer/bin"})
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewServiceEnvironment(resolver, startup)
	if err != nil {
		t.Fatal(err)
	}

	child, err := service.ChildEnvironment("/kent/config", false)
	if err != nil {
		t.Fatal(err)
	}
	if root, present := child.Lookup("KENT_PERSISTENCE_ROOT"); !present || root != "/kent/config" {
		t.Fatalf("child persistence root = %q, present %t; want /kent/config", root, present)
	}
}

func TestChildEnvironmentDropsProfileRoutingWhenLaunchHasNone(t *testing.T) {
	resolver, err := NewResolver([]string{"PATH=/usr/bin"})
	if err != nil {
		t.Fatal(err)
	}
	startup, err := NewEnvironment([]string{
		"PATH=/developer/bin",
		"KENT_SERVER_HOST=profile-host",
		"KENT_SERVER_PORT=profile-port",
		"KENT_SESSION_ID=profile-session",
		"KENT_STEP_ID=profile-step",
	})
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewServiceEnvironment(resolver, startup)
	if err != nil {
		t.Fatal(err)
	}
	child, err := service.ChildEnvironment("/kent/config", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		config.ServerHostEnvName,
		config.ServerPortEnvName,
		config.SessionIDEnv,
		config.SessionStepIDEnv,
	} {
		if _, present := child.Lookup(key); present {
			t.Errorf("%s was inherited from the captured environment", key)
		}
	}
}

func TestChildEnvironmentRejectsMissingPersistenceRoot(t *testing.T) {
	resolver, err := NewResolver([]string{"PATH=/usr/bin"})
	if err != nil {
		t.Fatal(err)
	}
	startup, err := NewEnvironment([]string{"PATH=/developer/bin"})
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewServiceEnvironment(resolver, startup)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.ChildEnvironment("", false); err == nil {
		t.Fatal("ChildEnvironment accepted an empty persistence root")
	}
}

func TestCaptureChildEnvironmentRefreshesCapturedExportsForEachCall(t *testing.T) {
	launch, err := NewEnvironment([]string{"PATH=/usr/bin", "CI=launch"})
	if err != nil {
		t.Fatal(err)
	}
	first, err := NewEnvironment([]string{"PATH=/developer/one", "CI=profile-one"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewEnvironment([]string{"PATH=/developer/two", "CI=profile-two"})
	if err != nil {
		t.Fatal(err)
	}
	capturer := &inMemoryEnvironmentCapturer{launch: launch, captured: []Environment{first, second}}
	service, err := NewServiceEnvironment(capturer, first)
	if err != nil {
		t.Fatal(err)
	}

	firstChild, err := service.CaptureChildEnvironment(context.Background(), "/kent/config", true)
	if err != nil {
		t.Fatal(err)
	}
	secondChild, err := service.CaptureChildEnvironment(context.Background(), "/kent/config", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		environment Environment
		wantPath    string
	}{
		{environment: firstChild, wantPath: "/developer/one"},
		{environment: secondChild, wantPath: "/developer/two"},
	} {
		if got, present := test.environment.Lookup("PATH"); !present || got != test.wantPath {
			t.Errorf("captured PATH = %q, present %t; want %q", got, present, test.wantPath)
		}
		if got, present := test.environment.Lookup("CI"); !present || got != "launch" {
			t.Errorf("captured CI = %q, present %t; want launch", got, present)
		}
	}
	if capturer.calls != 2 {
		t.Fatalf("capture calls = %d, want one fresh capture per call", capturer.calls)
	}
}

func TestCaptureChildEnvironmentReturnsCaptureFailureWithoutUsingStartupValues(t *testing.T) {
	launch, err := NewEnvironment([]string{"PATH=/usr/bin"})
	if err != nil {
		t.Fatal(err)
	}
	startup, err := NewEnvironment([]string{"PATH=/startup"})
	if err != nil {
		t.Fatal(err)
	}
	captureFailure := errors.New("shell startup failed")
	capturer := &inMemoryEnvironmentCapturer{launch: launch, captureError: captureFailure}
	service, err := NewServiceEnvironment(capturer, startup)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CaptureChildEnvironment(context.Background(), "/kent/config", true); !errors.Is(err, captureFailure) {
		t.Fatalf("capture failure = %v, want wrapped capture failure", err)
	}
}

func TestEnvironmentForCommandUsesTheActiveTurnWithoutRecapturing(t *testing.T) {
	launch, err := NewEnvironment([]string{"PATH=/usr/bin"})
	if err != nil {
		t.Fatal(err)
	}
	startup, err := NewEnvironment([]string{"PATH=/startup"})
	if err != nil {
		t.Fatal(err)
	}
	active, err := NewEnvironment([]string{"PATH=/turn", "KENT_PERSISTENCE_ROOT=/kent/config"})
	if err != nil {
		t.Fatal(err)
	}
	capturer := &inMemoryEnvironmentCapturer{launch: launch, captured: []Environment{startup}}
	service, err := NewServiceEnvironment(capturer, startup)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithTurnEnvironment(context.Background(), NewTurnEnvironment(active, nil))

	selected, err := service.EnvironmentForCommand(ctx, "/kent/config", true)
	if err != nil {
		t.Fatal(err)
	}
	if path, present := selected.Lookup("PATH"); !present || path != "/turn" {
		t.Fatalf("selected PATH = %q, present %t; want /turn", path, present)
	}
	if capturer.calls != 0 {
		t.Fatalf("capture calls = %d, want no recapture within the active Turn", capturer.calls)
	}
}

func TestEnvironmentForCommandCapturesFreshForEachIdleInvocation(t *testing.T) {
	launch, err := NewEnvironment([]string{"PATH=/usr/bin"})
	if err != nil {
		t.Fatal(err)
	}
	first, err := NewEnvironment([]string{"PATH=/idle/one"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewEnvironment([]string{"PATH=/idle/two"})
	if err != nil {
		t.Fatal(err)
	}
	capturer := &inMemoryEnvironmentCapturer{launch: launch, captured: []Environment{first, second}}
	service, err := NewServiceEnvironment(capturer, first)
	if err != nil {
		t.Fatal(err)
	}

	firstSelected, err := service.EnvironmentForCommand(context.Background(), "/kent/config", true)
	if err != nil {
		t.Fatal(err)
	}
	secondSelected, err := service.EnvironmentForCommand(context.Background(), "/kent/config", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		environment Environment
		wantPath    string
	}{
		{environment: firstSelected, wantPath: "/idle/one"},
		{environment: secondSelected, wantPath: "/idle/two"},
	} {
		if path, present := test.environment.Lookup("PATH"); !present || path != test.wantPath {
			t.Errorf("selected PATH = %q, present %t; want %q", path, present, test.wantPath)
		}
	}
	if capturer.calls != 2 {
		t.Fatalf("capture calls = %d, want one capture per idle invocation", capturer.calls)
	}
}

func TestEnvironmentForCommandDoesNotFallbackAfterActiveTurnCaptureFailure(t *testing.T) {
	launch, err := NewEnvironment([]string{"PATH=/usr/bin"})
	if err != nil {
		t.Fatal(err)
	}
	startup, err := NewEnvironment([]string{"PATH=/startup"})
	if err != nil {
		t.Fatal(err)
	}
	captureFailure := errors.New("shell startup failed")
	capturer := &inMemoryEnvironmentCapturer{launch: launch, captureError: captureFailure}
	service, err := NewServiceEnvironment(capturer, startup)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithTurnEnvironment(context.Background(), NewTurnEnvironment(Environment{}, captureFailure))

	_, err = service.EnvironmentForCommand(ctx, "/kent/config", true)
	var captureErr *EnvironmentCaptureError
	if !errors.As(err, &captureErr) || !errors.Is(err, captureFailure) {
		t.Fatalf("command environment failure = %v, want typed active Turn capture failure", err)
	}
	if capturer.calls != 0 {
		t.Fatalf("capture calls = %d, want no fallback after active Turn failure", capturer.calls)
	}
}

func TestEnvironmentForCommandReturnsIdleCaptureFailure(t *testing.T) {
	launch, err := NewEnvironment([]string{"PATH=/usr/bin"})
	if err != nil {
		t.Fatal(err)
	}
	startup, err := NewEnvironment([]string{"PATH=/startup"})
	if err != nil {
		t.Fatal(err)
	}
	captureFailure := errors.New("login shell failed")
	capturer := &inMemoryEnvironmentCapturer{launch: launch, captureError: captureFailure}
	service, err := NewServiceEnvironment(capturer, startup)
	if err != nil {
		t.Fatal(err)
	}

	_, err = service.EnvironmentForCommand(context.Background(), "/kent/config", true)
	var typedFailure *EnvironmentCaptureError
	if !errors.As(err, &typedFailure) || !errors.Is(err, captureFailure) {
		t.Fatalf("idle capture failure = %v, want typed failure with original cause", err)
	}
}
