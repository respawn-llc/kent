package commandenv

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"
)

type frameEndReader struct {
	output []byte
	reads  int
}

func (r *frameEndReader) Read(buffer []byte) (int, error) {
	r.reads++
	if r.reads > 1 {
		return 0, errors.New("reader was read past the frame end")
	}
	return copy(buffer, r.output), nil
}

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

func TestReadCaptureOutputStopsAtFrameEndWithoutEOF(t *testing.T) {
	reader := &frameEndReader{output: []byte("startup output STARTPATH=/usr/bin\x00ENDbackground output")}

	output, tooLarge, err := readCaptureOutput(reader, []byte("END"))
	if err != nil {
		t.Fatal(err)
	}
	if tooLarge {
		t.Fatal("capture output was reported as too large")
	}
	if reader.reads != 1 {
		t.Fatalf("reader calls = %d; want one read through the frame end", reader.reads)
	}
	if want := reader.output; !bytes.Equal(output, want) {
		t.Fatalf("capture output = %q, want %q", output, want)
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
