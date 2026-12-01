// Package programstatus decodes Program Status reports from PTY test output.
package programstatus

import (
	"encoding/base64"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
)

type Report struct {
	State, App, Kind string
	Message          *string
}

func (r Report) Equal(other Report) bool {
	if r.State != other.State || r.App != other.App || r.Kind != other.Kind {
		return false
	}
	if r.Message == nil || other.Message == nil {
		return r.Message == other.Message
	}
	return *r.Message == *other.Message
}

type Decoder struct {
	parser             *ansi.Parser
	Reports            []Report
	Redraws            []int
	ReportRedrawCounts []int
	Distinct           bool
	Err                error
}

func (d *Decoder) Feed(data []byte) {
	if d.parser == nil {
		d.parser = ansi.NewParser()
		d.parser.SetDataSize(4096)
		d.parser.SetHandler(ansi.Handler{HandleOsc: d.handleOSC})
	}
	for _, b := range data {
		d.parser.Advance(b)
	}
}

func (d *Decoder) handleOSC(command int, data []byte) {
	if command == 133 && string(data) == "133;A;redraw=1" {
		d.Redraws = append(d.Redraws, len(d.Reports))
	}
	if command != 7501 || d.Err != nil {
		return
	}
	if len(data)+4 > 4096 {
		d.Err = fmt.Errorf("oversized Program Status frame")
		return
	}
	_, fields, _ := strings.Cut(string(data), ";")
	var report Report
	seen := make(map[string]bool)
	for pair := range strings.SplitSeq(fields, ":") {
		key, value, ok := strings.Cut(pair, "=")
		if !ok || value == "" || seen[key] {
			d.Err = fmt.Errorf("invalid Program Status field %q", pair)
			return
		}
		seen[key] = true
		switch key {
		case "state":
			report.State = value
		case "app":
			report.App = value
		case "kind":
			report.Kind = value
		case "msg":
			message, err := base64.StdEncoding.Strict().DecodeString(value)
			if err != nil || len(message) > 2048 || !utf8.Valid(message) || strings.ContainsFunc(string(message), unicode.IsControl) {
				d.Err = fmt.Errorf("invalid Program Status message")
				return
			}
			text := string(message)
			report.Message = &text
		default:
			d.Err = fmt.Errorf("unexpected Program Status key %q", key)
			return
		}
	}
	if !d.Distinct || len(d.Reports) == 0 || !d.Reports[len(d.Reports)-1].Equal(report) {
		d.Reports = append(d.Reports, report)
		d.ReportRedrawCounts = append(d.ReportRedrawCounts, len(d.Redraws))
	}
}
