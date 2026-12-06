package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"core/shared/config"
)

func TestSystemOneRejectsIncompleteAnswersAfterRecordingUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, present := r.Header["Authorization"]; present {
			t.Error("unexpected authorization")
		}
		_, _ = w.Write([]byte(`{"usage":{"input_tokens":9,"output_tokens":0},"answers":{"unexpected":{"type":"noul","noul":0.8}}}`))
	}))
	defer server.Close()
	observations := 0
	_, err := RequestDecision(t.Context(), config.ProviderConnection{Protocol: config.ConnectionSystemOne, Endpoint: &server.URL}, "local", nil, DecisionBatch{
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

func TestSystemOneReturnsNamedZero(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body struct {
			Model     string
			Questions map[string]struct{ Type string }
			Truncate  *bool
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if r.Method != "POST" || r.URL.Path != "/v1/systemone" || r.Header.Get("Authorization") != "Bearer fixture" || body.Truncate == nil || *body.Truncate || body.Model != "alias" || body.Questions["a"].Type != "noul" {
			t.Error("unexpected System One dispatch")
		}
		_, _ = w.Write([]byte(`{"model":"served","usage":{"input_tokens":7,"output_tokens":0},"answers":{"a":{"type":"noul","noul":0}}}`))
	}))
	defer server.Close()
	base := server.URL + "/v1"
	response, err := RequestDecision(t.Context(), config.ProviderConnection{Protocol: config.ConnectionSystemOne, Endpoint: &base}, "alias", &DispatchAuth{Header: "Bearer fixture"}, DecisionBatch{
		State: []DecisionCandidate{{Name: "a", Text: "example"}}, Questions: map[string]string{"a": "keep?"},
	}, nil, nil)
	value, ok := response.Answers["a"]
	if err != nil || calls != 1 || !ok || value != 0 || response.ServedModel == nil || *response.ServedModel != "served" {
		t.Fatalf("result=%+v calls=%d err=%v", response, calls, err)
	}
}

func TestSystemOneReportsTypedOverflow(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"detail":{"code":"max_tokens_exceeded"}}`))
		}))
		_, err := RequestDecision(t.Context(), config.ProviderConnection{Protocol: config.ConnectionSystemOne, Endpoint: &server.URL}, "model", nil, DecisionBatch{State: []DecisionCandidate{{"a", "example"}}, Questions: map[string]string{"a": "keep?"}}, nil, nil)
		server.Close()
		if !IsContextLengthOverflowError(err) {
			t.Fatalf("status=%d err=%v", status, err)
		}
	}
}
