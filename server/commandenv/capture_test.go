package commandenv

import (
	"bytes"
	"path/filepath"
	"testing"
)

func TestCapturedEnvironmentUsesTrustedAccountIdentity(t *testing.T) {
	captured, err := NewEnvironment([]string{
		"PATH=/developer/bin",
		"HOME=/profile/home",
		"USER=profile-user",
		"LOGNAME=profile-user",
		"SHELL=/profile/shell",
	})
	if err != nil {
		t.Fatal(err)
	}
	current := account{username: "service-user", home: "/home/service-user", shell: "/bin/zsh"}

	got := environmentForAccount(captured, current)
	for key, want := range map[string]string{
		"PATH":    "/developer/bin",
		"HOME":    "/home/service-user",
		"USER":    "service-user",
		"LOGNAME": "service-user",
		"SHELL":   "/bin/zsh",
	} {
		if value, present := got.Lookup(key); !present || value != want {
			t.Errorf("%s = %q, present %t; want %q", key, value, present, want)
		}
	}
}

func TestCaptureOutputBufferPreservesPostFrameBytes(t *testing.T) {
	frame := []byte("capture-end")
	tail := bytes.Repeat([]byte("x"), 262144)
	expected := append(bytes.Clone(frame), tail...)
	output := &captureOutputBuffer{}

	if n, err := output.Write(expected); err != nil || n != len(expected) {
		t.Fatalf("write post-frame output = %d, %v; want %d, nil", n, err, len(expected))
	}
	if output.tooLarge {
		t.Fatal("post-frame output exceeded the capture bound")
	}
	if !bytes.Equal(output.Bytes(), expected) {
		t.Fatalf("captured output size = %d, want %d", output.Len(), len(expected))
	}
}

func TestCaptureOutputBufferBoundsAndCancelsOnce(t *testing.T) {
	cancelCalls := 0
	output := &captureOutputBuffer{cancel: func() error {
		cancelCalls++
		return nil
	}}
	withinLimit := bytes.Repeat([]byte("x"), maxCaptureBytes)
	if n, err := output.Write(withinLimit); err != nil || n != len(withinLimit) {
		t.Fatalf("write within limit = %d, %v; want %d, nil", n, err, len(withinLimit))
	}
	if output.tooLarge {
		t.Fatal("output at the capture limit was rejected")
	}
	if n, err := output.Write([]byte("overflow")); err != nil || n != len("overflow") {
		t.Fatalf("write over limit = %d, %v; want %d, nil", n, err, len("overflow"))
	}
	if !output.tooLarge || cancelCalls != 1 || output.Len() != maxCaptureBytes {
		t.Fatalf("overflow state = tooLarge %t, cancel calls %d, captured bytes %d", output.tooLarge, cancelCalls, output.Len())
	}
}

func TestNormalizeCapturedPathDropsEmptyAndRelativeEntries(t *testing.T) {
	first := filepath.Join(string(filepath.Separator), "developer", "first")
	second := filepath.Join(string(filepath.Separator), "developer", "second")
	raw := string(filepath.ListSeparator) + first + string(filepath.ListSeparator) + "relative" + string(filepath.ListSeparator) + second + string(filepath.ListSeparator)

	got, err := normalizeCapturedPath(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := first + string(filepath.ListSeparator) + second
	if got != want {
		t.Fatalf("normalized PATH = %q, want %q", got, want)
	}
}

func TestNormalizeCapturedPathRejectsMissingOrRelativeOnlyEntries(t *testing.T) {
	for _, input := range []string{"", "relative", string(filepath.ListSeparator)} {
		if _, err := normalizeCapturedPath(input); err == nil {
			t.Errorf("normalizeCapturedPath(%q) succeeded", input)
		}
	}
}

func TestParseCapturedEnvironmentKeepsExportedValuesAroundStartupOutput(t *testing.T) {
	path := filepath.Join(string(filepath.Separator), "developer", "bin")
	start := []byte("KENT_CAPTURE_START")
	end := []byte("KENT_CAPTURE_END")
	output := append([]byte("profile output\n"), start...)
	output = append(output, []byte("PATH="+path+"\x00TOKEN=left=right\nnext\x00")...)
	output = append(output, end...)
	output = append(output, []byte("\nprofile shutdown\n")...)

	got, err := parseCapturedEnvironment(output, start, end)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"PATH":  path,
		"TOKEN": "left=right\nnext",
	} {
		value, ok := got.Lookup(key)
		if !ok || value != want {
			t.Errorf("%s = %q, present %t; want %q", key, value, ok, want)
		}
	}
}

func TestParseCapturedEnvironmentRejectsMissingOrUnusablePath(t *testing.T) {
	start := []byte("KENT_CAPTURE_START")
	end := []byte("KENT_CAPTURE_END")
	for _, payload := range [][]byte{
		[]byte("OTHER=value\x00"),
		[]byte("PATH=relative\x00"),
	} {
		output := append(append([]byte{}, start...), payload...)
		output = append(output, end...)
		if _, err := parseCapturedEnvironment(output, start, end); err == nil {
			t.Errorf("parseCapturedEnvironment(%q) succeeded", payload)
		}
	}
}

func TestParseCapturedEnvironmentRejectsIncompleteFrame(t *testing.T) {
	start := []byte("KENT_CAPTURE_START")
	output := append([]byte("startup output"), start...)
	output = append(output, []byte("PATH=/usr/bin\x00")...)
	if _, err := parseCapturedEnvironment(output, start, []byte("KENT_CAPTURE_END")); err == nil {
		t.Fatal("parseCapturedEnvironment accepted an incomplete frame")
	}
}
