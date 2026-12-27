package postprocess

import (
	"bytes"
	"unicode/utf8"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
)

// OutputStreamSanitizer applies SanitizeOutput across arbitrary read
// boundaries. Its zero value starts a new stream.
type OutputStreamSanitizer struct {
	ansi       xansi.Parser
	stripped   []byte
	previousCR bool
}

// Chunk returns visible bytes, which may alias data. Consume them before
// reusing the input buffer. Call Finish once at EOF.
func (s *OutputStreamSanitizer) Chunk(data []byte) []byte {
	// Complete a split rune with the parser before skipping plain text.
	for len(data) > 0 && s.ansi.State() == parser.Utf8State {
		s.strip(data[:1])
		data = data[1:]
	}
	if s.ansi.State() == parser.GroundState {
		n := plainPrefix(data)
		if len(s.stripped) == 0 && n == len(data) {
			data = s.joinLineEnding(data)
			if !bytes.ContainsRune(data, '\r') {
				return data
			}
			return []byte(normalizeLineEndings(string(data)))
		}
		s.stripped = append(s.stripped, data[:n]...)
		data = data[n:]
	}
	s.strip(data)
	// Keep only a possibly incomplete UTF-8 suffix. Invalid complete bytes
	// use the same replacement behavior as a single pass.
	end := len(s.stripped)
	for i := end - 1; i >= max(0, end-utf8.UTFMax+1); i-- {
		if utf8.RuneStart(s.stripped[i]) {
			if !utf8.FullRune(s.stripped[i:]) {
				end = i
			}
			break
		}
	}
	return s.consume(end)
}

func plainPrefix(data []byte) int {
	for i := 0; i < len(data); {
		r, n := rune(data[i]), 1
		if printableASCII(r) {
			i++
			continue
		}
		if r >= utf8.RuneSelf {
			r, n = utf8.DecodeRune(data[i:])
		}
		if needsOutputParser(r) {
			return i
		}
		i += n
	}
	return len(data)
}

// Advance the same ANSI parser used by Strip, retaining only printable
// and control bytes. An escape sequence can span any number of reads.
func (s *OutputStreamSanitizer) strip(data []byte) {
	for _, c := range data {
		action := s.ansi.Advance(c)
		if action == parser.PrintAction || action == parser.ExecuteAction || s.ansi.State() == parser.Utf8State {
			s.stripped = append(s.stripped, c)
		}
	}
}

func (s *OutputStreamSanitizer) Finish() []byte {
	return s.consume(len(s.stripped))
}

func (s *OutputStreamSanitizer) consume(end int) []byte {
	text := string(s.joinLineEnding(s.stripped[:end]))
	s.stripped = append(s.stripped[:0], s.stripped[end:]...)
	return []byte(cleanStrippedOutput(text))
}

func (s *OutputStreamSanitizer) joinLineEnding(data []byte) []byte {
	if len(data) == 0 {
		return data
	}
	previousCR := s.previousCR
	s.previousCR = data[len(data)-1] == '\r'
	if previousCR && data[0] == '\n' {
		return data[1:]
	}
	return data
}
