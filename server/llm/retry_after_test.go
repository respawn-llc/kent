package llm

import (
	"net/http"
	"testing"
	"time"
)

func TestResponseRetryAfterBoundsNumericHints(t *testing.T) {
	maxDelay := maxProviderRetryAfter
	tests := []struct {
		name   string
		header string
		value  string
		want   *time.Duration
	}{
		{name: "seconds", header: "Retry-After", value: "3", want: durationPointer(3 * time.Second)},
		{name: "milliseconds", header: "Retry-After-Ms", value: "1500", want: durationPointer(1500 * time.Millisecond)},
		{name: "huge seconds clamp", header: "Retry-After", value: "9223372037", want: durationPointer(maxDelay)},
		{name: "huge milliseconds clamp", header: "Retry-After-Ms", value: "9223372037", want: durationPointer(maxDelay)},
		{name: "overflowing exponent clamp", header: "Retry-After", value: "1e300", want: durationPointer(maxDelay)},
		{name: "nan rejected", header: "Retry-After", value: "NaN"},
		{name: "infinite rejected", header: "Retry-After", value: "Inf"},
		{name: "negative rejected", header: "Retry-After", value: "-1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := responseRetryAfter(http.Header{test.header: []string{test.value}})
			if test.want == nil {
				if got != nil {
					t.Fatalf("retry-after = %s, want nil", *got)
				}
				return
			}
			if got == nil || *got != *test.want {
				t.Fatalf("retry-after = %v, want %s", got, *test.want)
			}
		})
	}
}

func durationPointer(value time.Duration) *time.Duration { return &value }
