//go:build linux

package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestSystemdRegistrationUsesInternalServiceEntryWithoutEnvironment(t *testing.T) {
	spec := serviceSpec{
		Executable:    "/opt/kent/bin/kent",
		Arguments:     serviceHostArguments("/srv/kent"),
		StdoutLogPath: "/srv/kent/logs/server.log",
		StderrLogPath: "/srv/kent/logs/server.err.log",
	}
	unit := renderSystemdUnit(spec)
	var got []string
	for _, line := range strings.Split(unit, "\n") {
		if command, ok := strings.CutPrefix(line, "ExecStart="); ok {
			got = parseSystemdCommand(command)
			break
		}
	}
	if !reflect.DeepEqual(got, serviceCommand(spec)) {
		t.Fatalf("registered command = %#v, want %#v", got, serviceCommand(spec))
	}
	if strings.Contains(unit, "\nEnvironment=") {
		t.Fatal("systemd unit contains copied shell environment values")
	}
}
