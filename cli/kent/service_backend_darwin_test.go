//go:build darwin

package main

import (
	"reflect"
	"testing"
)

func TestLaunchdRegistrationUsesInternalServiceEntryWithoutEnvironment(t *testing.T) {
	spec := serviceSpec{
		Executable:    "/opt/kent/bin/kent",
		Arguments:     serviceHostArguments("/srv/kent"),
		StdoutLogPath: "/srv/kent/logs/server.log",
		StderrLogPath: "/srv/kent/logs/server.err.log",
	}
	document, err := renderLaunchdPlist(spec)
	if err != nil {
		t.Fatal(err)
	}
	registration, err := decodeLaunchdRegistrationDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	if got := launchdCommandArguments(registration); !reflect.DeepEqual(got, serviceCommand(spec)) {
		t.Fatalf("registered command = %#v, want %#v", got, serviceCommand(spec))
	}
	if _, exists := registration["EnvironmentVariables"]; exists {
		t.Fatal("LaunchAgent registration contains a copied shell environment")
	}
}
