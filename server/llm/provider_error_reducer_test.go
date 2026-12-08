package llm

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"core/shared/config"

	"github.com/openai/openai-go/v3/packages/ssestream"
)

func assertRetryNotBeforeWithinRequestWindow(
	t *testing.T,
	retryNotBefore *time.Time,
	requestStarted time.Time,
	requestCompleted time.Time,
	expectedWait time.Duration,
) {
	t.Helper()
	if retryNotBefore == nil {
		t.Fatal("retry-not-before is absent")
	}
	earliest := requestStarted.Add(expectedWait)
	latest := requestCompleted.Add(expectedWait)
	if retryNotBefore.Before(earliest) || retryNotBefore.After(latest) {
		t.Fatalf("retry-not-before = %s, want within %s to %s", retryNotBefore, earliest, latest)
	}
}

func TestDeepSeekHTTP503IsPollableOverload(t *testing.T) {
	err := newResponsesRequestErrorMapper(string(config.ConnectionDeepSeekAPIKey)).Map(
		nil,
		&http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(""))},
		"DeepSeek request failed",
	)

	var providerErr *ProviderAPIError
	if !errors.As(err, &providerErr) {
		t.Fatalf("error = %T, want ProviderAPIError", err)
	}
	if providerErr.Code != UnifiedErrorCodeProviderOverload || !HasHTTPStatus(providerErr, http.StatusServiceUnavailable) {
		t.Fatalf("provider error = %+v, want pollable HTTP 503 overload", providerErr)
	}
}

func TestDeepSeekDoesNotTreatOtherHTTPFailuresAsOverload(t *testing.T) {
	for _, statusCode := range []int{http.StatusInternalServerError, http.StatusTooManyRequests} {
		t.Run(http.StatusText(statusCode), func(t *testing.T) {
			err := newResponsesRequestErrorMapper(string(config.ConnectionDeepSeekAPIKey)).Map(
				nil,
				&http.Response{StatusCode: statusCode, Body: io.NopCloser(strings.NewReader("Server overloaded"))},
				"DeepSeek request failed",
			)

			var providerErr *ProviderAPIError
			if !errors.As(err, &providerErr) {
				t.Fatalf("error = %T, want ProviderAPIError", err)
			}
			if providerErr.Code == UnifiedErrorCodeProviderOverload {
				t.Fatalf("provider error = %+v, undocumented HTTP status became pollable", providerErr)
			}
		})
	}
}

func TestGrokAPIClassifiesOnlyDocumentedHTTP529AsPollableOverload(t *testing.T) {
	for _, test := range []struct {
		name       string
		statusCode int
		wantCode   UnifiedErrorCode
	}{
		{name: "documented overloaded status", statusCode: 529, wantCode: UnifiedErrorCodeProviderOverload},
		{name: "generic service unavailable", statusCode: http.StatusServiceUnavailable, wantCode: UnifiedErrorCodeUnknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := newResponsesRequestErrorMapper(string(config.ConnectionGrokAPIKey)).Map(
				nil,
				&http.Response{StatusCode: test.statusCode, Body: io.NopCloser(strings.NewReader(""))},
				"Grok request failed",
			)

			var providerErr *ProviderAPIError
			if !errors.As(err, &providerErr) {
				t.Fatalf("error = %T, want ProviderAPIError", err)
			}
			if providerErr.Code != test.wantCode {
				t.Fatalf("provider error code = %q, want %q", providerErr.Code, test.wantCode)
			}
		})
	}
}

func TestGrokCLIProxyClassifiesDocumentedOverloadStreamTypes(t *testing.T) {
	for _, test := range []struct {
		providerType string
		wantOverload bool
	}{
		{providerType: "overloaded_error", wantOverload: true},
		{providerType: "service_unavailable_error", wantOverload: true},
		{providerType: "server_error"},
	} {
		t.Run(test.providerType, func(t *testing.T) {
			reducer, err := providerErrorReducerForID(string(config.ConnectionGrokCLIProxy))
			if err != nil {
				t.Fatalf("get provider error reducer: %v", err)
			}

			providerErr, ok := reducer.Reduce(
				&ssestream.StreamError{Event: ssestream.Event{Data: []byte(`{"type":"error","error":{"type":"` + test.providerType + `","message":"capacity unavailable"}}`)}},
				&http.Response{StatusCode: http.StatusOK},
			)
			if !ok {
				t.Fatal("expected stream event to map to provider error")
			}
			if (providerErr.Code == UnifiedErrorCodeProviderOverload) != test.wantOverload || providerErr.ProviderType != test.providerType {
				t.Fatalf("provider error = %+v, want overload=%t for %s", providerErr, test.wantOverload, test.providerType)
			}
		})
	}
}

func TestGrokCLIProxyDoesNotInferStreamOverloadFromTopLevelType(t *testing.T) {
	reducer, err := providerErrorReducerForID(string(config.ConnectionGrokCLIProxy))
	if err != nil {
		t.Fatalf("get provider error reducer: %v", err)
	}

	for _, test := range []struct {
		payload  string
		wantType string
	}{
		{payload: `{"type":"overloaded_error"}`, wantType: "overloaded_error"},
		{payload: `{"type":"overloaded_error","error":"ordinary failure"}`, wantType: "overloaded_error"},
		{payload: `{"code":"overloaded_error","error":null}`},
	} {
		providerErr, ok := reducer.Reduce(
			&ssestream.StreamError{Event: ssestream.Event{Type: "error", Data: []byte(test.payload)}},
			nil,
		)
		if !ok {
			t.Fatal("expected stream error to map to provider error")
		}
		if providerErr.Code == UnifiedErrorCodeProviderOverload || providerErr.ProviderType != test.wantType {
			t.Fatalf("provider error = %+v, top-level type should be preserved without overload classification", providerErr)
		}
	}
}

func TestGrokCLIProxyReadsNestedOverloadTypeWithNumericCodeAndNoMessage(t *testing.T) {
	reducer, err := providerErrorReducerForID(string(config.ConnectionGrokCLIProxy))
	if err != nil {
		t.Fatalf("get provider error reducer: %v", err)
	}

	providerErr, ok := reducer.Reduce(
		&ssestream.StreamError{Event: ssestream.Event{Type: "error", Data: []byte(`{"error":{"type":"overloaded_error","code":429}}`)}},
		nil,
	)
	if !ok {
		t.Fatal("expected stream error to map to provider error")
	}
	if providerErr.Code != UnifiedErrorCodeProviderOverload ||
		providerErr.ProviderType != "overloaded_error" {
		t.Fatalf("provider error = %+v, want documented nested overload type despite numeric code and absent message", providerErr)
	}
}

func TestGrokCLIProxyPreservesIncompleteReasonWhenResponseErrorIsNull(t *testing.T) {
	reducer, err := providerErrorReducerForID(string(config.ConnectionGrokCLIProxy))
	if err != nil {
		t.Fatalf("get provider error reducer: %v", err)
	}

	for _, reason := range []string{"max_output_tokens", "max_messages"} {
		t.Run(reason, func(t *testing.T) {
			providerErr, ok := reducer.Reduce(
				&ssestream.StreamError{Event: ssestream.Event{Type: "response.incomplete", Data: []byte(`{"type":"response.incomplete","response":{"error":null,"incomplete_details":{"reason":"` + reason + `"}}}`)}},
				nil,
			)
			if !ok {
				t.Fatal("expected incomplete response to map to provider error")
			}
			if providerErr.ProviderType != "response.incomplete" ||
				providerErr.ProviderCode != reason ||
				providerErr.ProviderParam != "response.incomplete_details.reason" ||
				providerErr.Code == UnifiedErrorCodeProviderOverload {
				t.Fatalf("provider error = %+v, want the incomplete reason without overload classification", providerErr)
			}
		})
	}
}

func TestGrokCLIProxyDoesNotUseStreamOverloadTypesForHTTPRejections(t *testing.T) {
	for _, body := range []string{
		`{"error":{"type":"overloaded_error","message":"capacity unavailable"}}`,
		`{"code":"overloaded_error","error":"Service overloaded"}`,
	} {
		err := newResponsesRequestErrorMapper(string(config.ConnectionGrokCLIProxy)).Map(
			nil,
			&http.Response{
				StatusCode: http.StatusTooManyRequests,
				Body:       io.NopCloser(strings.NewReader(body)),
			},
			"Grok request failed",
		)
		var providerErr *ProviderAPIError
		if !errors.As(err, &providerErr) {
			t.Fatalf("error = %T, want ProviderAPIError", err)
		}
		if providerErr.Code == UnifiedErrorCodeProviderOverload {
			t.Fatalf("provider error = %+v, stream type became pollable on HTTP 429", providerErr)
		}
	}
}

func TestGrokCLIProxyDoesNotTreatNestedCodeAsStreamType(t *testing.T) {
	reducer, err := providerErrorReducerForID(string(config.ConnectionGrokCLIProxy))
	if err != nil {
		t.Fatalf("get provider error reducer: %v", err)
	}

	providerErr, ok := reducer.Reduce(
		&ssestream.StreamError{Event: ssestream.Event{Data: []byte(`{"type":"error","error":{"type":"server_error","code":"overloaded_error","message":"capacity unavailable"}}`)}},
		&http.Response{StatusCode: http.StatusOK},
	)
	if !ok {
		t.Fatal("expected stream event to map to provider error")
	}
	if providerErr.Code == UnifiedErrorCodeProviderOverload {
		t.Fatalf("provider error = %+v, nested code became a stream type", providerErr)
	}
}

func TestResponsesOverloadCodeIsNotInheritedByGrok(t *testing.T) {
	for _, test := range []struct {
		providerID string
		wantCode   UnifiedErrorCode
	}{
		{providerID: "openai", wantCode: UnifiedErrorCodeProviderOverload},
		{providerID: "openai-compatible", wantCode: UnifiedErrorCodeProviderOverload},
		{providerID: "chatgpt-codex", wantCode: UnifiedErrorCodeProviderOverload},
		{providerID: string(config.ConnectionGrokAPIKey), wantCode: UnifiedErrorCodeUnknown},
	} {
		t.Run(test.providerID, func(t *testing.T) {
			err := newResponsesRequestErrorMapper(test.providerID).Map(
				nil,
				&http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`)),
				},
				"provider request failed",
			)

			var providerErr *ProviderAPIError
			if !errors.As(err, &providerErr) {
				t.Fatalf("error = %T, want ProviderAPIError", err)
			}
			if providerErr.Code != test.wantCode {
				t.Fatalf("provider error code = %q, want %q", providerErr.Code, test.wantCode)
			}
		})
	}
}

func TestOpenAIOverloadRequiresTheDocumentedStructuredCode(t *testing.T) {
	for _, test := range []struct {
		name string
		body string
	}{
		{name: "empty response", body: ""},
		{name: "message only", body: `{"error":{"message":"Our servers are currently overloaded"}}`},
		{name: "undocumented code alias", body: `{"error":{"code":"server_overloaded","message":"capacity unavailable"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := newResponsesRequestErrorMapper("openai").Map(
				nil,
				&http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(test.body))},
				"OpenAI request failed",
			)

			var providerErr *ProviderAPIError
			if !errors.As(err, &providerErr) {
				t.Fatalf("error = %T, want ProviderAPIError", err)
			}
			if providerErr.Code == UnifiedErrorCodeProviderOverload {
				t.Fatalf("provider error = %+v, message or undocumented status/code became pollable", providerErr)
			}
		})
	}
}

func TestEmptyNestedResponsesErrorsPreserveTopLevelDiagnostics(t *testing.T) {
	for _, nested := range []struct {
		name  string
		value string
	}{
		{name: "empty object", value: `{}`},
		{name: "blank code", value: `{"code":" "}`},
	} {
		t.Run("HTTP overload/"+nested.name, func(t *testing.T) {
			err := newResponsesRequestErrorMapper("openai").Map(
				nil,
				&http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Body: io.NopCloser(strings.NewReader(
						`{"error":{"code":"server_is_overloaded","message":"busy"},"response":{"error":` + nested.value + `}}`,
					)),
				},
				"OpenAI request failed",
			)
			var providerErr *ProviderAPIError
			if !errors.As(err, &providerErr) || providerErr.Code != UnifiedErrorCodeProviderOverload {
				t.Fatalf("provider error = %v, want confirmed overload preserved", err)
			}
		})

		t.Run("Codex quota/"+nested.name, func(t *testing.T) {
			reducer, err := providerErrorReducerForID("chatgpt-codex")
			if err != nil {
				t.Fatalf("get provider error reducer: %v", err)
			}
			providerErr, ok := reducer.Reduce(
				&ssestream.StreamError{Event: ssestream.Event{Type: "error", Data: []byte(
					`{"type":"error","code":"insufficient_quota","message":"quota exhausted","error":` + nested.value + `}`,
				)}},
				nil,
			)
			if !ok || providerErr.Code != UnifiedErrorCodeUsageExhausted {
				t.Fatalf("provider error = %+v, want confirmed quota preserved", providerErr)
			}
		})
	}
}

func TestGrokCLIProxyNormalizesExplicitRetryVetoOnConfirmedHTTPOverload(t *testing.T) {
	for _, test := range []struct {
		name        string
		providerID  string
		retryHeader string
		wantVeto    bool
	}{
		{name: "proxy explicit false", providerID: string(config.ConnectionGrokCLIProxy), retryHeader: "false", wantVeto: true},
		{name: "proxy absent", providerID: string(config.ConnectionGrokCLIProxy)},
		{name: "proxy explicit true", providerID: string(config.ConnectionGrokCLIProxy), retryHeader: "true"},
		{name: "public API explicit false", providerID: string(config.ConnectionGrokAPIKey), retryHeader: "false"},
		{name: "OpenAI explicit false", providerID: "openai", retryHeader: "false"},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := &http.Response{
				StatusCode: grokOverloadedStatus,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`)),
			}
			if test.retryHeader != "" {
				response.Header.Set("x-should-retry", test.retryHeader)
			}
			err := newResponsesRequestErrorMapper(test.providerID).Map(nil, response, "Grok request failed")

			var providerErr *ProviderAPIError
			if !errors.As(err, &providerErr) {
				t.Fatalf("error = %T, want ProviderAPIError", err)
			}
			if providerErr.Code != UnifiedErrorCodeProviderOverload || providerErr.RetryVeto != test.wantVeto {
				t.Fatalf("provider error = %+v, want overload and retry veto %t", providerErr, test.wantVeto)
			}
		})
	}
}

func TestOpenAIOverloadPreservesRetryAfterMilliseconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		response := &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{"Retry-After-Ms": []string{"120000"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`)),
		}
		err := newResponsesRequestErrorMapper("openai").Map(nil, response, "OpenAI request failed")

		var providerErr *ProviderAPIError
		if !errors.As(err, &providerErr) {
			t.Fatalf("error = %T, want ProviderAPIError", err)
		}
		if providerErr.Code != UnifiedErrorCodeProviderOverload || providerErr.RetryNotBefore == nil {
			t.Fatalf("provider error = %+v, want overload with retry-not-before", providerErr)
		}
		if got := providerErr.RetryNotBefore.Sub(start); got != 2*time.Minute {
			t.Fatalf("retry-not-before delay = %s, want 2m", got)
		}
	})
}

func TestOpenAIOverloadPreservesFractionalRetryAfterMilliseconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		response := &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{"Retry-After-Ms": []string{"120000.5"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`)),
		}
		err := newResponsesRequestErrorMapper("openai").Map(nil, response, "OpenAI request failed")

		var providerErr *ProviderAPIError
		if !errors.As(err, &providerErr) {
			t.Fatalf("error = %T, want ProviderAPIError", err)
		}
		wantWait := 120*time.Second + 500*time.Microsecond
		if providerErr.RetryNotBefore == nil || providerErr.RetryNotBefore.Sub(start) != wantWait {
			t.Fatalf("retry-not-before = %v, want %s after start", providerErr.RetryNotBefore, wantWait)
		}
	})
}

func TestOpenAIOverloadPreservesFractionalRetryAfterSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		response := &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{"Retry-After": []string{"120.5"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`)),
		}
		err := newResponsesRequestErrorMapper("openai").Map(nil, response, "OpenAI request failed")

		var providerErr *ProviderAPIError
		if !errors.As(err, &providerErr) {
			t.Fatalf("error = %T, want ProviderAPIError", err)
		}
		wantWait := 120*time.Second + 500*time.Millisecond
		if providerErr.RetryNotBefore == nil || providerErr.RetryNotBefore.Sub(start) != wantWait {
			t.Fatalf("retry-not-before = %v, want %s after start", providerErr.RetryNotBefore, wantWait)
		}
	})
}

func TestHTTPRetryAdviceUsesValidatedProviderMinimum(t *testing.T) {
	for _, test := range []struct {
		name       string
		providerID string
		statusCode int
		headers    http.Header
		body       string
		wantCode   UnifiedErrorCode
		wantWait   time.Duration
		wantDate   bool
	}{
		{
			name:       "standard delay seconds",
			providerID: "openai-compatible",
			statusCode: http.StatusServiceUnavailable,
			headers:    http.Header{"Retry-After": []string{"120"}},
			body:       `{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`,
			wantCode:   UnifiedErrorCodeProviderOverload,
			wantWait:   120 * time.Second,
		},
		{
			name:       "HTTP date",
			providerID: "openai",
			statusCode: http.StatusServiceUnavailable,
			body:       `{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`,
			wantCode:   UnifiedErrorCodeProviderOverload,
			wantDate:   true,
		},
		{
			name:       "OpenAI uses the later valid retry minimum",
			providerID: "openai",
			statusCode: http.StatusServiceUnavailable,
			headers:    http.Header{"Retry-After-Ms": []string{"120000.5"}, "Retry-After": []string{"300.5"}},
			body:       `{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`,
			wantCode:   UnifiedErrorCodeProviderOverload,
			wantWait:   300*time.Second + 500*time.Millisecond,
		},
		{
			name:       "invalid milliseconds falls back to standard header",
			providerID: "openai",
			statusCode: http.StatusServiceUnavailable,
			headers:    http.Header{"Retry-After-Ms": []string{"invalid"}, "Retry-After": []string{"120.5"}},
			body:       `{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`,
			wantCode:   UnifiedErrorCodeProviderOverload,
			wantWait:   120*time.Second + 500*time.Millisecond,
		},
		{
			name:       "quoted milliseconds falls back to standard header",
			providerID: "openai",
			statusCode: http.StatusServiceUnavailable,
			headers:    http.Header{"Retry-After-Ms": []string{`"0"`}, "Retry-After": []string{"120"}},
			body:       `{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`,
			wantCode:   UnifiedErrorCodeProviderOverload,
			wantWait:   120 * time.Second,
		},
		{
			name:       "literal infinity milliseconds falls back to standard header",
			providerID: "openai",
			statusCode: http.StatusServiceUnavailable,
			headers:    http.Header{"Retry-After-Ms": []string{"Inf"}, "Retry-After": []string{"120"}},
			body:       `{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`,
			wantCode:   UnifiedErrorCodeProviderOverload,
			wantWait:   120 * time.Second,
		},
		{
			name:       "literal infinity milliseconds long form falls back to standard header",
			providerID: "openai",
			statusCode: http.StatusServiceUnavailable,
			headers:    http.Header{"Retry-After-Ms": []string{"Infinity"}, "Retry-After": []string{"120"}},
			body:       `{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`,
			wantCode:   UnifiedErrorCodeProviderOverload,
			wantWait:   120 * time.Second,
		},
		{
			name:       "zero padded milliseconds take precedence",
			providerID: "openai",
			statusCode: http.StatusServiceUnavailable,
			headers:    http.Header{"Retry-After-Ms": []string{"000120000"}, "Retry-After": []string{"60"}},
			body:       `{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`,
			wantCode:   UnifiedErrorCodeProviderOverload,
			wantWait:   120 * time.Second,
		},
		{
			name:       "malformed advice is ignored",
			providerID: "openai",
			statusCode: http.StatusServiceUnavailable,
			headers:    http.Header{"Retry-After-Ms": []string{"-1"}, "Retry-After": []string{"not-a-date"}},
			body:       `{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`,
			wantCode:   UnifiedErrorCodeProviderOverload,
		},
		{
			name:       "malformed overflowing standard seconds are ignored",
			providerID: "openai-compatible",
			statusCode: http.StatusServiceUnavailable,
			headers:    http.Header{"Retry-After": []string{"999999999999999999999999x"}},
			body:       `{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`,
			wantCode:   UnifiedErrorCodeProviderOverload,
		},
		{
			name:       "milliseconds are not accepted from compatible endpoints",
			providerID: "openai-compatible",
			statusCode: http.StatusServiceUnavailable,
			headers:    http.Header{"Retry-After-Ms": []string{"120000"}},
			body:       `{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`,
			wantCode:   UnifiedErrorCodeProviderOverload,
		},
		{
			name:       "fractional delay is not accepted from compatible endpoints",
			providerID: "openai-compatible",
			statusCode: http.StatusServiceUnavailable,
			headers:    http.Header{"Retry-After": []string{"120.5"}},
			body:       `{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`,
			wantCode:   UnifiedErrorCodeProviderOverload,
		},
		{
			name:       "excessive OpenAI seconds clamp to the maximum delay",
			providerID: "openai",
			statusCode: http.StatusServiceUnavailable,
			headers:    http.Header{"Retry-After": []string{"1e100"}},
			body:       `{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`,
			wantCode:   UnifiedErrorCodeProviderOverload,
			wantWait:   maximumRetryDelay,
		},
		{
			name:       "OpenAI positive parse overflow clamps to the maximum delay",
			providerID: "openai",
			statusCode: http.StatusServiceUnavailable,
			headers:    http.Header{"Retry-After": []string{"1e400"}},
			body:       `{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`,
			wantCode:   UnifiedErrorCodeProviderOverload,
			wantWait:   maximumRetryDelay,
		},
		{
			name:       "excessive OpenAI milliseconds remain later than seconds",
			providerID: "openai",
			statusCode: http.StatusServiceUnavailable,
			headers:    http.Header{"Retry-After-Ms": []string{"1e100"}, "Retry-After": []string{"120"}},
			body:       `{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`,
			wantCode:   UnifiedErrorCodeProviderOverload,
			wantWait:   maximumRetryDelay,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				headers := test.headers
				if test.wantDate {
					headers = http.Header{
						"Retry-After": []string{time.Now().Add(3 * time.Minute).UTC().Truncate(time.Second).Format(http.TimeFormat)},
					}
				}
				err := newResponsesRequestErrorMapper(test.providerID).Map(
					nil,
					&http.Response{
						StatusCode: test.statusCode,
						Header:     headers,
						Body:       io.NopCloser(strings.NewReader(test.body)),
					},
					"provider request failed",
				)

				var providerErr *ProviderAPIError
				if !errors.As(err, &providerErr) {
					t.Fatalf("error = %T, want ProviderAPIError", err)
				}
				if providerErr.Code != test.wantCode {
					t.Fatalf("provider error code = %q, want %q", providerErr.Code, test.wantCode)
				}
				switch {
				case test.wantWait > 0:
					if providerErr.RetryNotBefore == nil || providerErr.RetryNotBefore.Sub(start) != test.wantWait {
						t.Fatalf("retry-not-before = %v, want %s after start", providerErr.RetryNotBefore, test.wantWait)
					}
				case test.wantDate:
					want, err := http.ParseTime(headers.Get("Retry-After"))
					if err != nil {
						t.Fatalf("parse fixture date: %v", err)
					}
					if providerErr.RetryNotBefore == nil || !providerErr.RetryNotBefore.Equal(want) {
						t.Fatalf("retry-not-before = %v, want %s", providerErr.RetryNotBefore, want)
					}
				case providerErr.RetryNotBefore != nil:
					t.Fatalf("retry-not-before = %s, want absent", providerErr.RetryNotBefore)
				}
			})
		})
	}
}

func TestChatGPTErrorEventPreservesRetryAfterHeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		reducer, err := providerErrorReducerForID("chatgpt-codex")
		if err != nil {
			t.Fatalf("get provider error reducer: %v", err)
		}
		providerErr, ok := reducer.Reduce(
			&ssestream.StreamError{Event: ssestream.Event{Type: "error", Data: []byte(`{"type":"error","error":{"code":"server_is_overloaded","headers":{"Retry-After":"120"},"message":"capacity unavailable"}}`)}},
			nil,
		)
		if !ok {
			t.Fatal("expected stream event to map to provider error")
		}
		if providerErr.Code != UnifiedErrorCodeProviderOverload || providerErr.RetryNotBefore == nil {
			t.Fatalf("provider error = %+v, want overload with retry-not-before", providerErr)
		}
		if got := providerErr.RetryNotBefore.Sub(start); got != 2*time.Minute {
			t.Fatalf("retry-not-before delay = %s, want 2m", got)
		}
	})
}

func TestChatGPTErrorEventUsesPayloadKindWhenTransportKindIsAbsent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		reducer, err := providerErrorReducerForID("chatgpt-codex")
		if err != nil {
			t.Fatalf("get provider error reducer: %v", err)
		}
		providerErr, ok := reducer.Reduce(
			&ssestream.StreamError{Event: ssestream.Event{Data: []byte(`{"type":"error","headers":{"Retry-After":"120"},"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`)}},
			nil,
		)
		if !ok {
			t.Fatal("expected stream event to map to provider error")
		}
		if providerErr.Code != UnifiedErrorCodeProviderOverload || providerErr.RetryNotBefore == nil {
			t.Fatalf("provider error = %+v, want overload with retry-not-before", providerErr)
		}
		if got := providerErr.RetryNotBefore.Sub(start); got != 120*time.Second {
			t.Fatalf("retry-not-before delay = %s, want 2m", got)
		}
	})
}

func TestChatGPTErrorEventsReadDocumentedRetryAfterLocations(t *testing.T) {
	for _, test := range []struct {
		name      string
		eventKind string
		event     string
	}{
		{
			name:      "event headers",
			eventKind: "error",
			event:     `{"type":"error","headers":{"Retry-After":"120"},"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`,
		},
		{
			name:      "malformed unrelated headers do not suppress nested advice",
			eventKind: "error",
			event:     `{"type":"error","headers":false,"error":{"code":"server_is_overloaded","headers":{"Retry-After":"120"},"message":"capacity unavailable"}}`,
		},
		{
			name:      "response failed error headers",
			eventKind: "response.failed",
			event:     `{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","headers":{"Retry-After":"120"},"message":"capacity unavailable"}}}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			reducer, err := providerErrorReducerForID("chatgpt-codex")
			if err != nil {
				t.Fatalf("get provider error reducer: %v", err)
			}
			providerErr, ok := reducer.Reduce(
				&ssestream.StreamError{Event: ssestream.Event{Type: test.eventKind, Data: []byte(test.event)}},
				nil,
			)
			if !ok {
				t.Fatal("expected stream event to map to provider error")
			}
			if providerErr.Code != UnifiedErrorCodeProviderOverload || providerErr.RetryNotBefore == nil {
				t.Fatalf("provider error = %+v, want overload with retry-not-before", providerErr)
			}
		})
	}
}

func TestChatGPTErrorEventAcceptsNumericRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		reducer, err := providerErrorReducerForID("chatgpt-codex")
		if err != nil {
			t.Fatalf("get provider error reducer: %v", err)
		}
		providerErr, ok := reducer.Reduce(
			&ssestream.StreamError{Event: ssestream.Event{Type: "error", Data: []byte(`{"type":"error","headers":{"Retry-After":120},"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`)}},
			nil,
		)
		if !ok {
			t.Fatal("expected stream event to map to provider error")
		}
		wantWait := 120 * time.Second
		if providerErr.Code != UnifiedErrorCodeProviderOverload ||
			providerErr.RetryNotBefore == nil ||
			providerErr.RetryNotBefore.Sub(start) != wantWait {
			t.Fatalf("provider error = %+v, want overload with numeric 120-second minimum", providerErr)
		}
	})
}

func TestChatGPTErrorEventDoesNotAcceptFractionalRetryAfter(t *testing.T) {
	reducer, err := providerErrorReducerForID("chatgpt-codex")
	if err != nil {
		t.Fatalf("get provider error reducer: %v", err)
	}
	providerErr, ok := reducer.Reduce(
		&ssestream.StreamError{Event: ssestream.Event{Type: "error", Data: []byte(`{"type":"error","headers":{"Retry-After":120.5},"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`)}},
		nil,
	)
	if !ok {
		t.Fatal("expected stream event to map to provider error")
	}
	if providerErr.Code != UnifiedErrorCodeProviderOverload || providerErr.RetryNotBefore != nil {
		t.Fatalf("provider error = %+v, want overload without fractional Codex retry advice", providerErr)
	}
}

func TestCompatibleResponsesDoesNotUseCodexEventRetryHeaders(t *testing.T) {
	reducer, err := providerErrorReducerForID("openai-compatible")
	if err != nil {
		t.Fatalf("get provider error reducer: %v", err)
	}
	providerErr, ok := reducer.Reduce(
		&ssestream.StreamError{Event: ssestream.Event{Type: "error", Data: []byte(`{"type":"error","headers":{"Retry-After":"120"},"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`)}},
		nil,
	)
	if !ok {
		t.Fatal("expected stream event to map to provider error")
	}
	if providerErr.Code != UnifiedErrorCodeProviderOverload || providerErr.RetryNotBefore != nil {
		t.Fatalf("provider error = %+v, want overload without Codex-only retry advice", providerErr)
	}
}

func TestMalformedCodexRetryHeadersDoNotReplaceProviderError(t *testing.T) {
	reducer, err := providerErrorReducerForID("chatgpt-codex")
	if err != nil {
		t.Fatalf("get provider error reducer: %v", err)
	}
	providerErr, ok := reducer.Reduce(
		&ssestream.StreamError{Event: ssestream.Event{Type: "error", Data: []byte(`{"type":"error","headers":["Retry-After","120"],"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`)}},
		nil,
	)
	if !ok {
		t.Fatal("expected malformed retry advice not to replace the provider error")
	}
	if providerErr.Code != UnifiedErrorCodeProviderOverload ||
		providerErr.ProviderCode != "server_is_overloaded" ||
		providerErr.RetryNotBefore != nil {
		t.Fatalf("provider error = %+v, want original overload without retry advice", providerErr)
	}
}

func TestOverloadUsesLaterHTTPOrEventRetryAfter(t *testing.T) {
	for _, test := range []struct {
		name      string
		httpWait  string
		eventWait string
		wantWait  time.Duration
	}{
		{name: "HTTP minimum is later", httpWait: "240", eventWait: "120", wantWait: 240 * time.Second},
		{name: "event minimum is later", httpWait: "120", eventWait: "240", wantWait: 240 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				reducer, err := providerErrorReducerForID("chatgpt-codex")
				if err != nil {
					t.Fatalf("get provider error reducer: %v", err)
				}
				providerErr, ok := reducer.Reduce(
					&ssestream.StreamError{Event: ssestream.Event{Type: "error", Data: []byte(`{"type":"error","headers":{"Retry-After":"` + test.eventWait + `"},"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`)}},
					&http.Response{StatusCode: http.StatusOK, Header: http.Header{"Retry-After": []string{test.httpWait}}},
				)
				if !ok {
					t.Fatal("expected stream event to map to provider error")
				}
				if providerErr.RetryNotBefore == nil {
					t.Fatalf("provider error = %+v, want retry-not-before", providerErr)
				}
				if got := providerErr.RetryNotBefore.Sub(start); got != test.wantWait {
					t.Fatalf("retry-not-before delay = %s, want %s", got, test.wantWait)
				}
			})
		})
	}
}
