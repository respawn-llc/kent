package llm

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/openai/openai-go/v3/responses"
	"golang.org/x/net/http/httpguts"
)

const codexTurnStateHeader = "x-codex-turn-state"

type CodexRequestKind string

const (
	CodexRequestKindTurn       CodexRequestKind = "turn"
	CodexRequestKindCompaction CodexRequestKind = "compaction"
)

func (k CodexRequestKind) Optional() *CodexRequestKind {
	return &k
}

type CodexDispatchFacts struct {
	SessionID               string
	StepID                  string
	CompactionGeneration    int
	RequestKind             *CodexRequestKind
	TurnStateLifetime       *CodexTurnStateLifetime
	SharedTurnStateLifetime *CodexTurnStateLifetime
}

type CodexDispatchContext struct {
	facts         CodexDispatchFacts
	turnState     atomic.Pointer[codexTurnState]
	invalidSource atomic.Pointer[codexTurnStateSource]
}

type CodexTurnStateLifetime struct {
	mu    sync.Mutex
	state *codexTurnState
}

type codexTurnState struct {
	route codexTurnStateRoute
	value atomic.Pointer[string]
}

type codexTurnStateRoute struct {
	accountID string
	endpoint  string
}

type codexTurnStateSource string

const (
	codexTurnStateSourceHTTPHeader codexTurnStateSource = "http_header"
	codexTurnStateSourceMetadata   codexTurnStateSource = "response_metadata"
)

type codexTurnMetadata struct {
	SessionID   string            `json:"session_id"`
	ThreadID    string            `json:"thread_id"`
	TurnID      string            `json:"turn_id"`
	WindowID    string            `json:"window_id"`
	RequestKind *CodexRequestKind `json:"request_kind,omitempty"`
}

type codexDispatchProjection struct {
	TurnMetadataJSON string
	RoutingHint      string
}

func NewCodexDispatchContext(facts CodexDispatchFacts) (*CodexDispatchContext, error) {
	if err := facts.validate(); err != nil {
		return nil, err
	}
	if facts.TurnStateLifetime == nil {
		facts.TurnStateLifetime = NewCodexTurnStateLifetime()
	}
	return &CodexDispatchContext{facts: facts}, nil
}

func NewCodexTurnStateLifetime() *CodexTurnStateLifetime {
	return &CodexTurnStateLifetime{}
}

func (c *CodexDispatchContext) TurnMetadataJSON() (string, error) {
	if err := c.validate(); err != nil {
		return "", err
	}
	payload, err := json.Marshal(codexTurnMetadata{
		SessionID:   c.facts.SessionID,
		ThreadID:    c.facts.SessionID,
		TurnID:      c.facts.StepID,
		WindowID:    fmt.Sprintf("%s:%d", c.facts.SessionID, c.facts.CompactionGeneration),
		RequestKind: c.facts.RequestKind,
	})
	if err != nil {
		return "", fmt.Errorf("marshal Codex turn metadata: %w", err)
	}
	return string(payload), nil
}

func (c *CodexDispatchContext) outboundProjection(
	model string,
	serviceTier responses.ResponseNewParamsServiceTier,
) (codexDispatchProjection, error) {
	metadata, err := c.TurnMetadataJSON()
	if err != nil {
		return codexDispatchProjection{}, err
	}
	routingHint, err := buildCodexRoutingHint(model, serviceTier)
	if err != nil {
		return codexDispatchProjection{}, err
	}
	return codexDispatchProjection{
		TurnMetadataJSON: metadata,
		RoutingHint:      routingHint,
	}, nil
}

func (c *CodexDispatchContext) turnStateForRequest() (string, bool) {
	if c != nil {
		if state := c.turnState.Load(); state != nil {
			if value := state.value.Load(); value != nil {
				return *value, true
			}
		}
	}
	return "", false
}

func (c *CodexDispatchContext) bindTurnState(accountID *string, endpoint string) {
	if accountID == nil {
		c.turnState.Store(nil)
		return
	}
	route := codexTurnStateRoute{accountID: *accountID, endpoint: endpoint}
	c.turnState.Store(c.facts.TurnStateLifetime.bind(route, c.facts.SharedTurnStateLifetime))
}

func (l *CodexTurnStateLifetime) bind(route codexTurnStateRoute, shared *CodexTurnStateLifetime) *codexTurnState {
	var candidate *codexTurnState
	if shared != nil {
		shared.mu.Lock()
		if shared.state == nil {
			shared.state = &codexTurnState{route: route}
		}
		candidate = shared.state
		shared.mu.Unlock()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if candidate != nil && candidate.route == route {
		l.state = nil
		return candidate
	}
	if l.state == nil || l.state.route != route {
		l.state = &codexTurnState{route: route}
	}
	return l.state
}

func (c *CodexDispatchContext) observeTurnStateCandidate(value string, source codexTurnStateSource) {
	if validateCodexHeaderValue(value) != nil {
		c.observeInvalidTurnState(source)
		return
	}
	if state := c.turnState.Load(); state != nil {
		state.value.CompareAndSwap(nil, &value)
	}
}

func (c *CodexDispatchContext) observeInvalidTurnState(source codexTurnStateSource) {
	if !c.invalidSource.CompareAndSwap(nil, &source) {
		return
	}
	attributes := []any{
		"category", "provider_turn_state_invalid",
		"source", source,
	}
	if requestKind := c.facts.RequestKind; requestKind != nil {
		attributes = append(attributes, "request_kind", *requestKind)
	}
	slog.Warn("ignored unusable provider turn state", attributes...)
}

func (c *CodexDispatchContext) ObservedInvalidTurnState() bool {
	return c != nil && c.invalidSource.Load() != nil
}

func (c *CodexDispatchContext) validate() error {
	if c == nil {
		return fmt.Errorf("%w: Codex dispatch context is required", ErrInvalidRequest)
	}
	if c.facts.TurnStateLifetime == nil {
		return fmt.Errorf("%w: Codex dispatch state is required", ErrInvalidRequest)
	}
	return c.facts.validate()
}

func (c *CodexDispatchContext) validateForSession(sessionID string) error {
	if err := c.validate(); err != nil {
		return err
	}
	if sessionID != c.facts.SessionID {
		return fmt.Errorf(
			"%w: Codex dispatch session ID %q does not match request session ID %q",
			ErrInvalidRequest,
			c.facts.SessionID,
			sessionID,
		)
	}
	return nil
}

func validateOpenAIDispatchSessionID(sessionID string) error {
	if err := validateCodexHeaderValue(sessionID); err != nil {
		return fmt.Errorf("%w: Session ID is not wire-realizable: %v", ErrInvalidRequest, err)
	}
	return nil
}

func validateSessionDispatchPairing(sessionID *string, dispatch *CodexDispatchContext) error {
	if sessionID != nil {
		if err := validateOpenAIDispatchSessionID(*sessionID); err != nil {
			return err
		}
	}
	if dispatch == nil {
		return nil
	}
	if sessionID == nil {
		return fmt.Errorf("%w: Session identity is required with Codex dispatch context", ErrInvalidRequest)
	}
	return dispatch.validateForSession(*sessionID)
}

func validateCodexHeaderValue(value string) error {
	if len(value) == 0 {
		return fmt.Errorf("value is required")
	}
	if value[0] == ' ' || value[0] == '\t' || value[len(value)-1] == ' ' || value[len(value)-1] == '\t' {
		return fmt.Errorf("value has leading or trailing SP/HTAB")
	}
	if !httpguts.ValidHeaderFieldValue(value) {
		return fmt.Errorf("value is not a valid HTTP header field value")
	}
	return nil
}

func buildCodexRoutingHint(model string, serviceTier responses.ResponseNewParamsServiceTier) (string, error) {
	if len(model) == 0 {
		return "", fmt.Errorf("%w: Codex routing model is required", ErrInvalidRequest)
	}
	if model[0] == ' ' || model[0] == '\t' || model[len(model)-1] == ' ' || model[len(model)-1] == '\t' {
		return "", fmt.Errorf("%w: Codex routing model has leading or trailing SP/HTAB", ErrInvalidRequest)
	}
	if strings.Contains(model, ";") {
		return "", fmt.Errorf("%w: Codex routing model contains semicolon", ErrInvalidRequest)
	}
	if !httpguts.ValidHeaderFieldValue(model) {
		return "", fmt.Errorf("%w: Codex routing model is not a valid HTTP header field value", ErrInvalidRequest)
	}
	hint := "model=" + model
	if serviceTier != "" {
		hint += ";tier=" + string(serviceTier)
	}
	if !httpguts.ValidHeaderFieldValue(hint) {
		return "", fmt.Errorf("%w: Codex routing hint is not a valid HTTP header field value", ErrInvalidRequest)
	}
	return hint, nil
}

func (f CodexDispatchFacts) validate() error {
	if strings.TrimSpace(f.SessionID) == "" {
		return fmt.Errorf("%w: Codex session ID is required", ErrInvalidRequest)
	}
	if strings.TrimSpace(f.StepID) == "" {
		return fmt.Errorf("%w: Codex Step ID is required", ErrInvalidRequest)
	}
	if f.CompactionGeneration < 0 {
		return fmt.Errorf("%w: Codex compaction generation must be >= 0", ErrInvalidRequest)
	}
	if f.RequestKind == nil {
		return nil
	}
	switch *f.RequestKind {
	case CodexRequestKindTurn, CodexRequestKindCompaction:
		return nil
	default:
		return fmt.Errorf("%w: unknown Codex request kind %q", ErrInvalidRequest, *f.RequestKind)
	}
}
