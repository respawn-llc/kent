package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"time"

	"core/shared/config"
	"core/shared/textutil"
)

var ErrDecisionTransport = errors.New("System One transport failed")

type DecisionCandidate struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

type DecisionBatch struct {
	State     []DecisionCandidate
	Questions map[string]string
}

type DecisionResult struct {
	Answers     map[string]float64
	ServedModel *string
	Usage       *Usage
	RawUsage    *json.RawMessage
}

type noulQuestion struct {
	Type         string `json:"type"`
	Instructions string `json:"instructions"`
}

// Keep HTTP read errors distinct from errors produced by the JSON decoder.
type systemOneResponseReader struct {
	io.Reader
	readErr error
}

func (r *systemOneResponseReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && err != io.EOF {
		r.readErr = err
	}
	return n, err
}

// Decode one JSON document and finish the HTTP read before classifying its contents.
func (r *systemOneResponseReader) decode(dst any) bool {
	decoder := json.NewDecoder(r)
	if err := decoder.Decode(dst); err == nil {
		if _, err := decoder.Token(); err == io.EOF {
			return true
		}
	}
	if r.readErr == nil {
		_, r.readErr = io.Copy(io.Discard, r.Reader)
	}
	return false
}

// RequestDecision dispatches one prepared batch; the consumer owns retries and splitting.
func RequestDecision(ctx context.Context, definition config.ProviderConnection, model string, auth *DispatchAuth, timeout time.Duration, batch DecisionBatch, dispatch func([]byte) error, usageObserver UsageObserver) (DecisionResult, error) {
	if definition.Protocol != config.ConnectionSystemOne {
		return DecisionResult{}, fmt.Errorf("connection protocol %s does not support System One", definition.Protocol)
	}
	if err := definition.Validate(); err != nil {
		return DecisionResult{}, err
	}
	endpoint, err := url.JoinPath(*definition.Endpoint, "systemone")
	if err != nil {
		return DecisionResult{}, err
	}
	questions := make(map[string]noulQuestion, len(batch.Questions))
	for name, question := range batch.Questions {
		questions[name] = noulQuestion{Type: "noul", Instructions: question}
	}
	var truncate *bool
	if definition.OMLXStrictOverflow {
		truncate = textutil.Value(false)
	}
	body, err := json.Marshal(struct {
		Model     string                  `json:"model"`
		State     []DecisionCandidate     `json:"state"`
		Questions map[string]noulQuestion `json:"questions"`
		Truncate  *bool                   `json:"truncate,omitempty"`
	}{model, batch.State, questions, truncate})
	if err != nil {
		return DecisionResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return DecisionResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if auth != nil {
		req.Header.Set("Authorization", auth.Header)
	}
	client := NewProviderHTTPClient(endpoint, 0)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if dispatch != nil {
		if err := dispatch(body); err != nil {
			return DecisionResult{}, err
		}
	}
	attemptCtx, cancel := context.WithTimeoutCause(ctx, timeout, ErrModelStreamStalled)
	defer cancel()
	transportError := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := context.Cause(attemptCtx); err != nil {
			return err
		}
		return ErrDecisionTransport
	}
	resp, err := client.Do(req.WithContext(attemptCtx))
	if err != nil {
		return DecisionResult{}, transportError()
	}
	defer resp.Body.Close()
	responseReader := systemOneResponseReader{Reader: resp.Body}
	if resp.StatusCode != http.StatusOK {
		code := UnifiedErrorCodeUnknown
		if resp.StatusCode >= 300 && resp.StatusCode < 400 || resp.StatusCode == http.StatusUnsupportedMediaType || resp.StatusCode == http.StatusUnprocessableEntity {
			code = UnifiedErrorCodeProviderContract
		}
		switch resp.StatusCode {
		case http.StatusRequestEntityTooLarge:
			code = UnifiedErrorCodeContextLengthOverflow
		case http.StatusBadRequest:
			var problem struct {
				Detail struct {
					Code string `json:"code"`
				} `json:"detail"`
			}
			valid := responseReader.decode(&problem)
			if responseReader.readErr != nil {
				return DecisionResult{}, transportError()
			}
			if valid && problem.Detail.Code == "max_tokens_exceeded" {
				code = UnifiedErrorCodeContextLengthOverflow
			}
		}
		return DecisionResult{}, &ProviderAPIError{ProviderID: string(definition.Protocol), StatusCode: &resp.StatusCode, Code: code, Message: http.StatusText(resp.StatusCode)}
	}
	var wire struct {
		Model   *string         `json:"model"`
		Usage   json.RawMessage `json:"usage"`
		Answers json.RawMessage `json:"answers"`
	}
	valid := responseReader.decode(&wire)
	if responseReader.readErr != nil {
		return DecisionResult{}, transportError()
	}
	if !valid {
		return DecisionResult{}, fmt.Errorf("%w: invalid System One response", ErrInvalidRequest)
	}
	result := DecisionResult{ServedModel: wire.Model}
	if len(wire.Usage) > 0 {
		var usage *Usage
		if err := json.Unmarshal(wire.Usage, &usage); err != nil || usage != nil && (usage.InputTokens != nil && *usage.InputTokens < 0 || usage.OutputTokens != nil && *usage.OutputTokens < 0 || usage.CachedInputTokens != nil && *usage.CachedInputTokens < 0) {
			return DecisionResult{}, fmt.Errorf("%w: invalid System One usage", ErrInvalidRequest)
		}
		result.Usage = usage
		if usage != nil {
			result.RawUsage = &wire.Usage
		}
		if usage != nil && usageObserver != nil && (usage.InputTokens != nil || usage.OutputTokens != nil || usage.CachedInputTokens != nil) {
			pricedModel := model
			if result.ServedModel != nil {
				pricedModel = *result.ServedModel
			}
			usageObserver(ctx, pricedModel, *usage)
		}
	}
	var values map[string]struct {
		Type        string   `json:"type"`
		Probability *float64 `json:"noul"`
	}
	if err := json.Unmarshal(wire.Answers, &values); err != nil {
		return DecisionResult{}, fmt.Errorf("%w: invalid System One answers", ErrInvalidRequest)
	}
	answers := make(map[string]float64, len(values))
	for name, value := range values {
		if value.Type != "noul" || value.Probability == nil {
			return DecisionResult{}, fmt.Errorf("%w: expected a named yes-probability", ErrInvalidRequest)
		}
		answers[name] = *value.Probability
	}
	if err := batch.ValidateAnswers(answers); err != nil {
		return DecisionResult{}, err
	}
	result.Answers = answers
	return result, nil
}

func (b DecisionBatch) ValidateAnswers(answers map[string]float64) error {
	if len(answers) != len(b.Questions) {
		return fmt.Errorf("%w: wrong number of Decision answers", ErrInvalidRequest)
	}
	for name := range b.Questions {
		value, ok := answers[name]
		if !ok || math.IsNaN(value) || value < 0 || value > 1 {
			return fmt.Errorf("%w: missing or invalid Decision probability", ErrInvalidRequest)
		}
	}
	return nil
}
