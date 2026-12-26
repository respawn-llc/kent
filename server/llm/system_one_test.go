package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"core/shared/config"
)

func TestSystemOneStallRetriesWithinParentLifetime(t *testing.T) {
	for _, tc := range []struct {
		name        string
		recover     bool
		cancel      bool
		preCanceled bool
		wantCalls   int32
		wantErr     error
	}{
		{name: "recovers on retry", recover: true, wantCalls: 2},
		{name: "exhausts stall budget", wantCalls: 2, wantErr: ErrModelStreamStalled},
		{name: "parent canceled during response", cancel: true, wantCalls: 1, wantErr: context.Canceled},
		{name: "parent already canceled", preCanceled: true, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := calls.Add(1)
				if tc.recover && call == 2 {
					_, _ = w.Write([]byte(`{"answers":{"a":{"type":"noul","noul":0.8}}}`))
					return
				}
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				if tc.cancel {
					cancel()
				}
				<-r.Context().Done()
			}))
			defer server.Close()
			if tc.preCanceled {
				cancel()
			}

			definition := config.ProviderConnection{Protocol: config.ConnectionSystemOne, Endpoint: &server.URL}
			batch := DecisionBatch{
				State: []DecisionCandidate{{Name: "a", Text: "example"}}, Questions: map[string]string{"a": "keep?"},
			}
			dispatches := 0
			result, err := RetryDecision(ctx, DefaultGenerationRetrySchedule(), func() (DecisionResult, error) {
				return RequestDecision(ctx, definition, "local", nil, 100*time.Millisecond, batch, func([]byte) error {
					dispatches++
					return nil
				}, nil)
			})
			if !errors.Is(err, tc.wantErr) || calls.Load() != tc.wantCalls || dispatches != int(tc.wantCalls) {
				t.Fatalf("error = %v, calls = %d, dispatches = %d; want %v and %d attempts", err, calls.Load(), dispatches, tc.wantErr, tc.wantCalls)
			}
			if tc.recover && result.Answers["a"] != 0.8 {
				t.Fatalf("missing retried Decision answer: %+v", result)
			}
			if !tc.cancel && !tc.preCanceled && ctx.Err() != nil {
				t.Fatalf("System One attempt canceled parent context: %v", ctx.Err())
			}
		})
	}
}

func TestSystemOneRetriesDroppedBodyAndRejectsCompleteMalformedBody(t *testing.T) {
	const partial = `{"answers":`
	const valid = `{"answers":{"a":{"type":"noul","noul":0.8}}}`
	for _, tc := range []struct {
		name      string
		body      string
		dropped   bool
		wantCalls int32
		wantErr   error
	}{
		{name: "dropped body", body: partial, dropped: true, wantCalls: 2},
		{name: "complete malformed body", body: partial, wantCalls: 1, wantErr: ErrInvalidRequest},
		{name: "drop after answers", body: valid, dropped: true, wantCalls: 2},
		{name: "garbage after answers", body: valid + "!", wantCalls: 1, wantErr: ErrInvalidRequest},
		{name: "second value", body: valid + "null", wantCalls: 1, wantErr: ErrInvalidRequest},
		{name: "trailing whitespace", body: valid + "\t\n ", wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) > 1 {
					_, _ = w.Write([]byte(`{"answers":{"a":{"type":"noul","noul":0.8}}}`))
					return
				}
				if tc.dropped {
					w.Header().Set("Content-Length", "100")
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			definition := config.ProviderConnection{Protocol: config.ConnectionSystemOne, Endpoint: &server.URL}
			batch := DecisionBatch{
				State: []DecisionCandidate{{Name: "a", Text: "example"}}, Questions: map[string]string{"a": "keep?"},
			}
			result, err := RetryDecision(t.Context(), GenerationRetrySchedule{Failures: []time.Duration{time.Nanosecond}}, func() (DecisionResult, error) {
				return RequestDecision(t.Context(), definition, "local", nil, time.Second, batch, nil, nil)
			})
			if !errors.Is(err, tc.wantErr) || calls.Load() != tc.wantCalls {
				t.Fatalf("error = %v, calls = %d; want %v and %d calls", err, calls.Load(), tc.wantErr, tc.wantCalls)
			}
			if tc.dropped && result.Answers["a"] != 0.8 {
				t.Fatalf("missing retried Decision answer: %+v", result)
			}
		})
	}
}

func TestSystemOneRejectsIncompleteAnswersAfterRecordingUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, present := r.Header["Authorization"]; present {
			t.Error("unexpected authorization")
		}
		_, _ = w.Write([]byte(`{"usage":{"input_tokens":9},"answers":{"unexpected":{"type":"noul","noul":0.8}}}`))
	}))
	defer server.Close()
	observations := 0
	_, err := RequestDecision(t.Context(), config.ProviderConnection{Protocol: config.ConnectionSystemOne, Endpoint: &server.URL}, "local", nil, time.Second, DecisionBatch{
		State: []DecisionCandidate{{Name: "a", Text: "example"}}, Questions: map[string]string{"a": "keep?"},
	}, nil, func(_ context.Context, model string, usage Usage) {
		observations++
		if model != "local" || usage.InputTokens == nil || *usage.InputTokens != 9 {
			t.Fatalf("usage model=%q tokens=%v", model, usage.InputTokens)
		}
	})
	if err == nil || observations != 1 {
		t.Fatalf("observations=%d err=%v", observations, err)
	}
}

func TestSystemOneStandardRequestReturnsNamedZero(t *testing.T) {
	for _, tc := range []struct {
		name     string
		basePath string
		auth     *DispatchAuth
	}{
		{name: "local versioned base", basePath: "/v1"},
		{name: "authenticated root base", auth: &DispatchAuth{Header: "Bearer fixture"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				authHeaders := r.Header.Values("Authorization")
				validAuth := tc.auth == nil && len(authHeaders) == 0 ||
					tc.auth != nil && len(authHeaders) == 1 && authHeaders[0] == tc.auth.Header
				var body struct {
					Model string
					State []struct {
						Name string
						Text string
					}
					Questions map[string]struct {
						Type         string
						Instructions string
					}
				}
				decoder := json.NewDecoder(r.Body)
				decoder.DisallowUnknownFields()
				if err := decoder.Decode(&body); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				question := body.Questions["a"]
				if r.Method != http.MethodPost || r.URL.Path != tc.basePath+"/systemone" ||
					r.Header.Get("Content-Type") != "application/json" || !validAuth || body.Model != "alias" ||
					len(body.State) != 1 || body.State[0].Name != "a" || body.State[0].Text != "example" ||
					len(body.Questions) != 1 || question.Type != "noul" || question.Instructions != "keep?" {
					t.Errorf("unexpected System One dispatch: %s %s, body=%+v", r.Method, r.URL.Path, body)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = w.Write([]byte(`{"model":"served","usage":{"input_tokens":7,"output_tokens":0},"answers":{"a":{"type":"noul","noul":0}}}`))
			}))
			defer server.Close()
			base := server.URL + tc.basePath
			definition := config.ProviderConnection{Protocol: config.ConnectionSystemOne, Endpoint: &base}
			response, err := RequestDecision(t.Context(), definition, "alias", tc.auth, time.Second, DecisionBatch{
				State: []DecisionCandidate{{Name: "a", Text: "example"}}, Questions: map[string]string{"a": "keep?"},
			}, nil, nil)
			value, ok := response.Answers["a"]
			if err != nil || calls.Load() != 1 || !ok || value != 0 || response.ServedModel == nil || *response.ServedModel != "served" {
				t.Fatalf("result=%+v calls=%d err=%v", response, calls.Load(), err)
			}
		})
	}
}

func TestSystemOneReportsTypedOverflow(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{status: http.StatusBadRequest, body: `{"detail":{"code":"max_tokens_exceeded"}}`},
		{status: http.StatusRequestEntityTooLarge},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			_, err := RequestDecision(t.Context(), config.ProviderConnection{Protocol: config.ConnectionSystemOne, Endpoint: &server.URL}, "model", nil, time.Second, DecisionBatch{
				State: []DecisionCandidate{{Name: "a", Text: "example"}}, Questions: map[string]string{"a": "keep?"},
			}, nil, nil)
			if !IsContextLengthOverflowError(err) {
				t.Fatalf("status=%d err=%v", tc.status, err)
			}
		})
	}
}
