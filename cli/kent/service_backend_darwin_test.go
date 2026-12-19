//go:build darwin

package main

import (
	"context"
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
	decoded, err := decodeLaunchdRegistrationDocument(context.Background(), rendered)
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

func TestLaunchdRegistrationDifferencesOnlyAllowPATHChanges(t *testing.T) {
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
			name: "preserve and compare other environment values",
			existing: registration(map[string]any{
				"PATH":     "/usr/bin:/bin",
				"OTHER":    "old",
				"ANOTHER":  "preserved",
				"LANGUAGE": "en",
			}, "kent"),
			desired: registration(map[string]any{
				"PATH":     "/custom/bin:/usr/bin:/bin",
				"OTHER":    "new",
				"ANOTHER":  "preserved",
				"LANGUAGE": "en",
			}, "kent"),
			want: false,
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
		{
			name:     "other registration field",
			existing: registration(nil, "old label"),
			desired: registration(map[string]any{
				"PATH": "/usr/bin:/bin",
			}, "kent"),
			want: false,
		},
		{
			name:     "unknown registration field",
			existing: registration(nil, "kent"),
			desired: func() launchdRegistration {
				document := registration(map[string]any{
					"PATH": "/usr/bin:/bin",
				}, "kent")
				document["VendorField"] = "changed"
				return document
			}(),
			want: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := sameLaunchdRegistrationExceptPATH(test.existing, test.desired); got != test.want {
				t.Fatalf("registration equivalence = %t, want %t", got, test.want)
			}
		})
	}
}

func TestDecodeLaunchdRegistrationDocumentRejectsIncompletePlist(t *testing.T) {
	document := []byte(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>Label</key><string>kent</string></dict>`)
	if _, err := decodeLaunchdRegistrationDocument(context.Background(), document); err == nil {
		t.Fatal("incomplete property-list document decoded successfully")
	}
}

func TestDecodeLaunchdRegistrationDocumentRejectsMultipleValues(t *testing.T) {
	document := []byte(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>Label</key><string>kent</string></dict><dict/> </plist>`)
	if _, err := decodeLaunchdRegistrationDocument(context.Background(), document); err == nil {
		t.Fatal("property-list document with multiple values decoded successfully")
	}
}

func TestDecodeLaunchdRegistrationDocumentRejectsDictionaryKeyWithoutValue(t *testing.T) {
	document := []byte(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>Label</key><string>kent</string><key>Unexpected</key><key>ProgramArguments</key><array><string>/usr/bin/kent</string></array></dict></plist>`)
	if _, err := decodeLaunchdRegistrationDocument(context.Background(), document); err == nil {
		t.Fatal("property-list dictionary with a key missing its value decoded successfully")
	}
}

func TestDecodeLaunchdRegistrationDocumentRejectsBooleanContent(t *testing.T) {
	document := []byte(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>KeepAlive</key><true>bogus</true></dict></plist>`)
	if _, err := decodeLaunchdRegistrationDocument(context.Background(), document); err == nil {
		t.Fatal("property-list boolean with content decoded successfully")
	}
}

func TestDecodeLaunchdRegistrationDocumentRejectsUnexpectedXMLContent(t *testing.T) {
	documents := map[string][]byte{
		"nested boolean value":   []byte(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>KeepAlive</key><true><false/></true></dict></plist>`),
		"text inside dictionary": []byte(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict>unexpected<key>KeepAlive</key><true/></dict></plist>`),
	}
	for name, document := range documents {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeLaunchdRegistrationDocument(context.Background(), document); err == nil {
				t.Fatal("property-list with unexpected XML content decoded successfully")
			}
		})
	}
}
