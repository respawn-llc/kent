package llm

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestStreamActivityRecognizesSplitCommentLines(t *testing.T) {
	for _, ending := range []string{"\r", "\n", "\r\n"} {
		t.Run(fmt.Sprintf("%q", ending), func(t *testing.T) {
			lines := []string{": ping", "", "data: x:y", " : not a comment", ":", ": last"}
			payload := strings.Join(lines, ending)
			pings := 0
			req, err := http.NewRequestWithContext(withStreamActivity(t.Context(), func() { pings++ }), http.MethodGet, "https://example.invalid", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := (streamActivityRoundTripper{base: activityTestTransport{payload}}).RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var out strings.Builder
			buf := make([]byte, 1)
			for {
				n, err := resp.Body.Read(buf)
				out.Write(buf[:n])
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if pings != 3 || out.String() != payload {
				t.Fatalf("got %d pings and %q", pings, out.String())
			}
		})
	}
}

type activityTestTransport struct{ payload string }

func (t activityTestTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(t.payload))}, nil
}
