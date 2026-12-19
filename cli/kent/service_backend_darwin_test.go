//go:build darwin

package main

import (
	"errors"
	"strings"
	"testing"
)

func TestCaptureFailureDoesNotProduceLaunchdRegistrationUpdate(t *testing.T) {
	captureErr := errors.New("login shell failed")
	spec := serviceSpec{
		Executable: "/Users/example/bin/kent",
		Arguments:  []string{"serve"},
	}

	registration, err := launchdRegistrationFromCapturedPATH(spec, "", captureErr)
	if !errors.Is(err, captureErr) {
		t.Fatalf("preparation error = %v, want capture failure", err)
	}
	if registration != nil {
		t.Fatalf("failed capture yielded a registration update: %#v", registration)
	}
}

func TestRenderLaunchdPlistRoundTripsOrderedPATH(t *testing.T) {
	path := strings.Join([]string{
		"/Users/example/Tools & <LFS>",
		"/Users/example/Another Tool's bin",
	}, ":")
	registration, err := launchdRegistrationFromCapturedPATH(
		serviceSpec{
			Executable: "/Users/example/bin/kent",
			Arguments:  []string{"serve"},
		},
		path,
		nil,
	)
	if err != nil {
		t.Fatalf("prepare registration: %v", err)
	}
	rendered, err := renderLaunchdPlist(*registration)
	if err != nil {
		t.Fatalf("render registration: %v", err)
	}
	decoded, err := decodeLaunchdRegistrationDocument(rendered)
	if err != nil {
		t.Fatalf("decode rendered registration: %v", err)
	}
	environment, ok := decoded["EnvironmentVariables"].(map[string]any)
	if !ok || len(environment) != 1 || environment["PATH"] != path {
		t.Fatalf("decoded environment = %#v, want PATH round-tripped in order", decoded["EnvironmentVariables"])
	}
}

func TestRenderLaunchdPlistRejectsPATHThatCannotRoundTrip(t *testing.T) {
	registration, err := launchdRegistrationFromCapturedPATH(
		serviceSpec{
			Executable: "/Users/example/bin/kent",
			Arguments:  []string{"serve"},
		},
		"/Users/example/Tools\x01",
		nil,
	)
	if err != nil {
		t.Fatalf("prepare registration: %v", err)
	}
	if _, err := renderLaunchdPlist(*registration); err == nil {
		t.Fatal("rendered registration after changing the captured PATH")
	}
}

func TestLaunchdInstallEligibilityAllowsOnlyPATHChanges(t *testing.T) {
	registration := func(environment map[string]any, label string) launchdRegistration {
		document := launchdRegistration{
			"Label":            label,
			"ProgramArguments": []any{"/Users/example/bin/kent", "serve"},
			"VendorField":      "preserved",
		}
		if environment != nil {
			document["EnvironmentVariables"] = environment
		}
		return document
	}

	tests := []struct {
		name     string
		existing launchdRegistration
		desired  launchdRegistration
		want     bool
	}{
		{
			name:     "add PATH",
			existing: registration(nil, "kent"),
			desired: registration(map[string]any{
				"PATH": "/usr/bin:/bin",
			}, "kent"),
			want: true,
		},
		{
			name: "change PATH",
			existing: registration(map[string]any{
				"PATH": "/usr/bin:/bin",
			}, "kent"),
			desired: registration(map[string]any{
				"PATH": "/custom/bin:/usr/bin:/bin",
			}, "kent"),
			want: true,
		},
		{
			name:     "empty environment matches absent environment",
			existing: registration(map[string]any{}, "kent"),
			desired: registration(map[string]any{
				"PATH": "/usr/bin:/bin",
			}, "kent"),
			want: true,
		},
		{
			name: "non-PATH environment entry",
			existing: registration(map[string]any{
				"OTHER": "preserved",
			}, "kent"),
			desired: registration(map[string]any{
				"PATH": "/usr/bin:/bin",
			}, "kent"),
			want: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := launchdRegistrationMayBeUpdatedWithoutForce(test.existing, test.desired); got != test.want {
				t.Fatalf("install eligibility = %t, want %t", got, test.want)
			}
		})
	}
}
