package client

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"core/shared/config"
	connectionpb "core/shared/protoapi/gen/kent/api/connection"
	"core/shared/protocol"
	"core/shared/rpcwire"
	"core/shared/runtimeids"
)

var errRemoteClosed = errors.New("remote client is closed")

// errRequestCanceledByClient identifies a request-canceled error that has been
// normalized to a clear client-facing message (rather than passing through a
// raw transport message such as context.Canceled's text). requestCanceledError
// reports itself as this sentinel via Is when it carries no distinct message.
var errRequestCanceledByClient = errors.New("request canceled by client")

const preferredLocalSocketProbeTimeout = 100 * time.Millisecond

var errRemoteSessionIDRequired = errors.New("remote session ID is required")

type requestCanceledError struct {
	message string
}

func (e requestCanceledError) normalized() bool {
	message := strings.TrimSpace(e.message)
	return message == "" || message == context.Canceled.Error()
}

func (e requestCanceledError) Error() string {
	if e.normalized() {
		return errRequestCanceledByClient.Error()
	}
	return strings.TrimSpace(e.message)
}

func (e requestCanceledError) Unwrap() error {
	return context.Canceled
}

// Is reports requestCanceledError as errRequestCanceledByClient when it has
// been normalized to the clear client-facing message, letting callers detect
// that state structurally instead of comparing rendered strings.
func (e requestCanceledError) Is(target error) bool {
	return target == errRequestCanceledByClient && e.normalized()
}

type remoteDialPlan struct {
	endpoints []rpcwire.Endpoint
}

// RemoteTarget selects the endpoint independently of the Project or Session attachment.
type RemoteTarget struct {
	dialPlan func() (remoteDialPlan, error)
}

// ConfiguredTarget applies Kent's configured TCP and local socket preferences.
func ConfiguredTarget(cfg config.Connection) RemoteTarget {
	return RemoteTarget{dialPlan: func() (remoteDialPlan, error) {
		return configuredRemoteDialPlan(cfg)
	}}
}

// WebSocketTarget is an explicit ws:// or wss:// URL, including its RPC path.
func WebSocketTarget(url string) RemoteTarget {
	return RemoteTarget{dialPlan: func() (remoteDialPlan, error) {
		endpoint, err := rpcwire.ParseWebSocketEndpoint(url)
		if err != nil {
			return remoteDialPlan{}, err
		}
		return remoteDialPlan{endpoints: []rpcwire.Endpoint{endpoint}}, nil
	}}
}

type remoteControlConn struct {
	conn      rpcwire.Conn
	mu        sync.Mutex
	pending   map[string]chan remoteControlResponse
	requestID atomic.Uint64
	err       error
}

type remoteControlResponse struct {
	binary *remoteBinaryResponse
	err    error
}

type remoteSessionControl struct {
	sessionID      string
	remote         *Remote
	initialControl *remoteControlConn
}

func configuredRemoteDialPlan(cfg config.Connection) (remoteDialPlan, error) {
	tcpEndpoint, err := rpcwire.ParseWebSocketEndpoint(cfg.RPCURL())
	if err != nil {
		return remoteDialPlan{}, err
	}
	endpoints := make([]rpcwire.Endpoint, 0, 2)
	if shouldPreferConfiguredLocalSocket(cfg) {
		if socketPath, ok, err := config.ServerLocalRPCSocketPath(cfg.PersistenceRoot); err != nil {
			return remoteDialPlan{}, err
		} else if ok {
			if _, statErr := os.Stat(socketPath); statErr == nil {
				udsEndpoint, err := rpcwire.NewUnixEndpoint(socketPath, protocol.RPCPath)
				if err != nil {
					return remoteDialPlan{}, err
				}
				endpoints = append(endpoints, udsEndpoint)
			}
		}
	}
	endpoints = append(endpoints, tcpEndpoint)
	return remoteDialPlan{endpoints: endpoints}, nil
}

func shouldPreferConfiguredLocalSocket(cfg config.Connection) bool {
	// Explicit TCP target overrides must stay authoritative; the derived unix socket
	// is only a default local optimization for the standard local attach target.
	sources := cfg.Source.Sources
	if sources["server_host"].Configured() || sources["server_port"].Configured() {
		return false
	}
	host := strings.TrimSpace(cfg.ServerHost)
	if host == "" || strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

func dialRemote(ctx context.Context, target RemoteTarget, intent *remoteAttachmentIntent) (*Remote, error) {
	if target.dialPlan == nil {
		return nil, errors.New("remote target is required")
	}
	plan, err := target.dialPlan()
	if err != nil {
		return nil, err
	}
	conn, state, err := plan.open(ctx, remoteConnectionSetup{attach: intent})
	if err != nil {
		return nil, err
	}
	return state.remote(plan, conn), nil
}

func (state remoteConnectionState) remote(plan remoteDialPlan, conn rpcwire.Conn) *Remote {
	return &Remote{
		plan:       plan,
		control:    newRemoteControlConn(conn),
		identity:   state.identity,
		attachment: state.attachment,
	}
}

func (p remoteDialPlan) open(ctx context.Context, setup remoteConnectionSetup) (rpcwire.Conn, remoteConnectionState, error) {
	conn, err := p.dial(ctx)
	if err != nil {
		return nil, remoteConnectionState{}, err
	}
	state, err := setup.run(ctx, conn)
	if err != nil {
		_ = conn.Close()
		return nil, remoteConnectionState{}, err
	}
	return conn, state, nil
}

func (p remoteDialPlan) dial(ctx context.Context) (rpcwire.Conn, error) {
	transport := rpcwire.NewWebSocketTransport()
	var dialErr error
	for i, endpoint := range p.endpoints {
		dialCtx, cancel := endpointDialContext(ctx, endpoint, i < len(p.endpoints)-1)
		conn, err := transport.Dial(dialCtx, endpoint)
		cancel()
		if err == nil {
			return conn, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, err
		}
		var networkError net.Error
		if errors.As(err, &networkError) || errors.Is(err, context.DeadlineExceeded) {
			err = &ServerUnavailableError{Endpoint: endpoint.ServerURL, Cause: err}
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, errors.Join(err, ctxErr)
		}
		dialErr = err
	}
	if dialErr == nil {
		dialErr = errors.New("remote rpc endpoint is required")
	}
	return nil, dialErr
}

func endpointDialContext(ctx context.Context, endpoint rpcwire.Endpoint, hasFallback bool) (context.Context, context.CancelFunc) {
	if !hasFallback || endpoint.Transport != rpcwire.TransportUnix {
		return ctx, func() {}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return ctx, func() {}
		}
		probeTimeout := preferredLocalSocketProbeTimeout
		if remaining < preferredLocalSocketProbeTimeout*2 {
			probeTimeout = remaining / 2
		}
		if probeTimeout > 0 && probeTimeout < remaining {
			return context.WithTimeout(ctx, probeTimeout)
		}
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, preferredLocalSocketProbeTimeout)
}

func (c *Remote) openRPCConn(ctx context.Context) (rpcwire.Conn, func(), error) {
	return c.openRPCConnWithAdditionalAttachment(ctx, nil)
}

func (c *Remote) openRPCConnWithAdditionalAttachment(
	ctx context.Context,
	additionalAttachmentIntent *remoteAttachmentIntent,
) (rpcwire.Conn, func(), error) {
	conn, cleanup, _, err := c.openSetupRPCConn(ctx, additionalAttachmentIntent)
	return conn, cleanup, err
}

func (c *Remote) openSetupRPCConn(
	ctx context.Context,
	additionalAttachmentIntent *remoteAttachmentIntent,
) (rpcwire.Conn, func(), remoteConnectionState, error) {
	c.mu.Lock()
	attachment := c.attachment
	c.mu.Unlock()
	return c.openSetupRPCConnForAttachment(ctx, additionalAttachmentIntent, attachment)
}

func (c *Remote) openSetupRPCConnForAttachment(
	ctx context.Context,
	additionalAttachmentIntent *remoteAttachmentIntent,
	attachment *connectionpb.AttachmentSuccess,
) (rpcwire.Conn, func(), remoteConnectionState, error) {
	if err := c.ensureOpen(); err != nil {
		return nil, nil, remoteConnectionState{}, err
	}
	setup := remoteConnectionSetup{rootID: c.expectedRootID.Load(), previous: attachment, attach: additionalAttachmentIntent}
	conn, state, err := c.plan.open(ctx, setup)
	if err != nil {
		return nil, nil, remoteConnectionState{}, err
	}
	return conn, func() { _ = conn.Close() }, state, nil
}

type subscriptionTarget struct {
	remote     *Remote
	attachment *remoteAttachmentIntent
	candidate  *remoteSessionControl
}

func (c *Remote) sessionSubscriptionTarget(ctx context.Context, selector runtimeids.SessionSelector, transcript bool) (subscriptionTarget, error) {
	c.mu.Lock()
	attachment, current := c.attachment, c.draftHandoff
	c.mu.Unlock()
	// Other streams authorize the requested target through their own server operation.
	if session := attachment.GetSession(); session != nil && (!transcript || session.SessionId == selector.String()) {
		return subscriptionTarget{remote: c}, nil
	}
	intent := sessionAttachmentIntent(selector)
	if !transcript || attachment == nil {
		return subscriptionTarget{remote: c, attachment: intent}, nil
	}
	// Bind the transcript and the composer draft to the requested Session.
	// This also keeps draft writes available when the Session moves projects.
	if err := c.ensureOpen(); err != nil {
		return subscriptionTarget{}, err
	}
	if current != nil && current.sessionID == selector.String() {
		return subscriptionTarget{remote: current.remote}, nil
	}
	conn, cleanup, state, err := c.openSetupRPCConn(ctx, intent)
	if err != nil {
		return subscriptionTarget{}, err
	}
	if state.attachment.GetSession() == nil {
		cleanup()
		return subscriptionTarget{}, errors.New("Session handoff attachment is required")
	}
	handoffRemote := state.remote(c.plan, conn)
	handoffRemote.expectedRootID.Store(c.expectedRootID.Load())
	candidate := &remoteSessionControl{
		sessionID:      state.attachment.GetSession().SessionId,
		remote:         handoffRemote,
		initialControl: handoffRemote.control,
	}
	return subscriptionTarget{remote: handoffRemote, candidate: candidate}, nil
}

func (c *Remote) installDraftHandoff(candidate *remoteSessionControl) error {
	if candidate == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed.Load() {
		c.mu.Unlock()
		return errors.Join(errors.New("remote client is closed"), candidate.remote.Close())
	}
	current := c.draftHandoff
	if current != nil && current.sessionID == candidate.sessionID {
		c.mu.Unlock()
		return candidate.remote.Close()
	}
	c.draftHandoff = candidate
	c.mu.Unlock()
	if current != nil {
		_ = current.remote.Close()
	}
	return nil
}

func (c *Remote) draftRemote(sessionID string) (*Remote, error) {
	if err := c.ensureOpen(); err != nil {
		return nil, err
	}
	sessionID = strings.TrimSpace(sessionID)
	c.mu.Lock()
	handoff := c.draftHandoff
	c.mu.Unlock()
	if handoff != nil && handoff.sessionID == sessionID {
		return handoff.remote, nil
	}
	return c, nil
}

// TakeSessionHandoff promotes the exact-Session connection prepared by the
// transcript subscription. The prepared socket predates any Session move, so
// promotion refreshes it once unless an earlier draft operation already did.
func (c *Remote) TakeSessionHandoff(ctx context.Context, sessionID string) (*Remote, bool, error) {
	if err := c.ensureOpen(); err != nil {
		return nil, false, err
	}
	sessionID = strings.TrimSpace(sessionID)
	c.mu.Lock()
	handoff := c.draftHandoff
	c.mu.Unlock()
	if handoff == nil || handoff.sessionID != sessionID {
		return nil, false, nil
	}
	handoff.remote.mu.Lock()
	initialControl := handoff.remote.control
	if initialControl == handoff.initialControl {
		handoff.remote.control = nil
	}
	handoff.remote.mu.Unlock()
	if initialControl == handoff.initialControl {
		_ = initialControl.Close()
	}
	if _, err := handoff.remote.ensureControl(ctx); err != nil {
		return nil, true, err
	}
	c.mu.Lock()
	if c.draftHandoff != handoff {
		c.mu.Unlock()
		return nil, true, errors.New("Session handoff changed while reattaching")
	}
	c.draftHandoff = nil
	c.mu.Unlock()
	return handoff.remote, true, nil
}

func newRemoteControlConn(conn rpcwire.Conn) *remoteControlConn {
	control := &remoteControlConn{
		conn:    conn,
		pending: map[string]chan remoteControlResponse{},
	}
	go control.readLoop()
	return control
}

func (c *remoteControlConn) Close() error {
	c.fail(errRemoteClosed)
	return c.conn.Close()
}

func (c *remoteControlConn) IsDone() bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err != nil
}

func (c *remoteControlConn) readLoop() {
	for event := range c.conn.Events() {
		if event.Err != nil {
			c.fail(event.Err)
			return
		}
		if event.Frame.Kind != rpcwire.FrameBinary {
			continue
		}
		binary, correlation, err := decodeBinaryEnvelope(event.Frame.Payload)
		if strings.TrimSpace(correlation) == "" {
			continue
		}
		if responseCh := c.removePending(correlation); responseCh != nil {
			responseCh <- remoteControlResponse{binary: binary, err: err}
		}
	}
	c.fail(io.EOF)
}

func (c *remoteControlConn) registerPending(id string, responseCh chan remoteControlResponse) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	c.pending[id] = responseCh
	return nil
}

func (c *remoteControlConn) removePending(id string) chan remoteControlResponse {
	c.mu.Lock()
	defer c.mu.Unlock()
	response := c.pending[id]
	delete(c.pending, id)
	return response
}

func (c *remoteControlConn) fail(err error) {
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return
	}
	c.err = err
	pending := c.pending
	c.pending = nil
	c.mu.Unlock()
	for _, response := range pending {
		response <- remoteControlResponse{err: err}
	}
}

// ErrServerRootMismatch reports that an attached (or reconnected) server reports
// a different persistence root than the client pinned via Remote.RequireRoot.
// Callers match it with errors.Is rather than comparing message text.
var ErrServerRootMismatch = errors.New("attached server reports a different persistence root than required")

func validateIdentityRoot(expectedRootID *string, identity protocol.ServerIdentity) error {
	if expectedRootID != nil && identity.PersistenceRootID != *expectedRootID {
		return ErrServerRootMismatch
	}
	return nil
}

func receiveFrame(ctx context.Context, conn rpcwire.Conn) (rpcwire.Frame, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-ctx.Done():
		return rpcwire.Frame{}, ctx.Err()
	case event, ok := <-conn.Events():
		if !ok {
			return rpcwire.Frame{}, errors.Join(io.EOF, ctx.Err())
		}
		if event.Err != nil {
			return rpcwire.Frame{}, errors.Join(event.Err, ctx.Err())
		}
		return event.Frame, nil
	}
}
