package textutil

import (
	"bytes"
	"encoding/json"
)

// CompactNoHTMLEscape compacts JSON while preserving object key order and
// normalizing Go's HTML escape sequences back to their literal bytes. It leaves
// user-authored escaped backslash-u text intact.
func CompactNoHTMLEscape(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	compact, err := CompactJSONNoHTMLEscape(trimmed)
	if err != nil {
		return string(trimmed)
	}
	return string(compact)
}

// CompactJSONNoHTMLEscape validates and compacts a JSON value, returning
// independently owned bytes. The escape rewrite only shortens the output,
// so it can operate in the private buffer without touching raw.
func CompactJSONNoHTMLEscape(raw []byte) (json.RawMessage, error) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return nil, err
	}
	in := compact.Bytes()
	out := in[:0]
	for idx := 0; idx < len(in); {
		if in[idx] != '\\' {
			n := bytes.IndexByte(in[idx:], '\\')
			if n < 0 {
				out = append(out, in[idx:]...)
				break
			}
			out = append(out, in[idx:idx+n]...)
			idx += n
			continue
		}
		if idx+1 < len(in) && in[idx+1] == '\\' {
			out = append(out, in[idx], in[idx+1])
			idx += 2
			continue
		}
		if idx+5 < len(in) && in[idx+1] == 'u' {
			switch string(in[idx+2 : idx+6]) {
			case "0026":
				out = append(out, '&')
				idx += 6
				continue
			case "003c", "003C":
				out = append(out, '<')
				idx += 6
				continue
			case "003e", "003E":
				out = append(out, '>')
				idx += 6
				continue
			}
		}
		out = append(out, in[idx])
		idx++
	}
	// json.Compact reserves len(raw). Do not pin a large, whitespace-heavy
	// input for the lifetime of a much smaller result.
	if len(out) < len(raw)/2 {
		out = bytes.Clone(out)
	}
	return out[:len(out):len(out)], nil
}
