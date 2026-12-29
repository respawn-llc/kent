package transport

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"core/internal/testharness/httpclient"
	"core/internal/testharness/requestfixture"
	"core/internal/testharness/testsetup"
	"core/shared/apicontract"
	remoteclient "core/shared/client"
	"core/shared/config"
	"core/shared/protoapi"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	runpromptpb "core/shared/protoapi/gen/kent/api/run_prompt"
	"core/shared/rpcwire"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

type overflowingRunPrompt struct {
	progress *testsetup.StartBarrier
	socket   *testsetup.StartBarrier
	armed    chan struct{}
}

func (s overflowingRunPrompt) RunPrompt(ctx context.Context, _ *runpromptpb.Request, sink serverapi.RunPromptProgressSink) (*runpromptpb.Success, error) {
	close(s.armed)
	progressCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	written := make(chan struct{})
	go func() {
		defer close(written)
		sink.PublishRunPromptProgress(progressCtx, &runpromptpb.ProgressEvent{Payload: &runpromptpb.ProgressEvent_AssistantMessage{
			AssistantMessage: &runpromptpb.AssistantMessage{Phase: runpromptpb.MessagePhase_MESSAGE_PHASE_COMMENTARY, Content: "progress"},
		}})
	}()
	select {
	case <-s.socket.Entered():
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	cancel(serverapi.ErrRunProgressOverflow)
	if err := s.progress.ArriveAndWait(ctx); err != nil {
		return nil, err
	}
	<-written
	return nil, serverapi.ErrRunProgressOverflow
}

type runPromptWriteGateListener struct {
	net.Listener
	armed  <-chan struct{}
	gate   *testsetup.StartBarrier
	closed chan struct{}
}

func (l runPromptWriteGateListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &runPromptWriteGateConn{Conn: conn, listener: l, ctx: ctx, cancel: cancel}, nil
}

type runPromptWriteGateConn struct {
	net.Conn
	listener runPromptWriteGateListener
	ctx      context.Context
	cancel   context.CancelFunc
	once     sync.Once
}

func (c *runPromptWriteGateConn) Write(p []byte) (int, error) {
	select {
	case <-c.listener.armed:
		if err := c.listener.gate.ArriveAndWait(c.ctx); err != nil {
			return 0, err
		}
	default:
	}
	return c.Conn.Write(p)
}

func (c *runPromptWriteGateConn) Close() error {
	c.once.Do(func() {
		c.cancel()
		select {
		case <-c.listener.gate.Entered():
			select {
			case c.listener.closed <- struct{}{}:
			default:
			}
		default:
		}
	})
	return c.Conn.Close()
}

func TestRunPromptBinaryReportsOverflowAfterBlockedWebSocketWrite(t *testing.T) {
	core, _ := newGatewayTestCore(t, true, true)
	defer core.Close()
	overflow, write := testsetup.NewStartBarrier(), testsetup.NewStartBarrier()
	armed, closed := make(chan struct{}), make(chan struct{}, 1)
	gateway, err := NewGateway(runPromptTestDependencies{GatewayDependencies: core, run: overflowingRunPrompt{progress: overflow, socket: write, armed: armed}}, gatewayTestIdentity())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(gateway.Handler())
	server.Listener = runPromptWriteGateListener{Listener: server.Listener, armed: armed, gate: write, closed: closed}
	server.Start()
	defer server.Close()
	defer write.Unblock()
	defer overflow.Unblock()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := remoteclient.DialRemoteForProject(ctx, remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)), core.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	request := requestfixture.RunPrompt(t, serverapi.RunPromptRequest{
		Intent: serverapi.OpenExistingSessionLaunchIntent(runtimeids.NewSessionID()), Prompt: "continue",
	})
	result := testsetup.Start(func() (*runpromptpb.Success, error) { return client.RunPrompt(ctx, request, nil) })
	select {
	case <-overflow.Entered():
	case <-ctx.Done():
		t.Fatal("did not overflow during a blocked WebSocket write")
	}
	// Model a reader that resumes after its observation has already overflowed.
	select {
	case <-closed:
	case <-time.After(100 * time.Millisecond):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	write.Unblock()
	overflow.Unblock()
	if got := <-result; !errors.Is(got.Err, serverapi.ErrRunProgressOverflow) {
		t.Fatalf("remote Run result = %v, want typed progress overflow", got.Err)
	}
}

type rejectedSelectionRunPrompt struct {
	reason chatsettingspb.MutationRejectionReason
}

func (s rejectedSelectionRunPrompt) RunPrompt(context.Context, *runpromptpb.Request, serverapi.RunPromptProgressSink) (*runpromptpb.Success, error) {
	return nil, &serverapi.RunSelectionRejectedError{Reason: s.reason}
}

func TestRunPromptBinaryPreservesSelectionRejection(t *testing.T) {
	core, _ := newGatewayTestCore(t, true, true)
	defer core.Close()
	reason := chatsettingspb.MutationRejectionReason_MUTATION_REJECTION_REASON_THINKING_UNAVAILABLE
	gateway, err := NewGateway(runPromptTestDependencies{
		GatewayDependencies: core, run: rejectedSelectionRunPrompt{reason: reason},
	}, gatewayTestIdentity())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(rpcwire.NewWebSocketTransport().Handler(gateway.handleConn))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := remoteclient.DialRemoteForProject(ctx, remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)), core.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, err = client.RunPrompt(ctx, requestfixture.RunPrompt(t, serverapi.RunPromptRequest{
		Intent: serverapi.OpenExistingSessionLaunchIntent(runtimeids.NewSessionID()),
		Prompt: "reject this selection", Overrides: serverapi.RunPromptOverrides{ThinkingLevel: "unsupported"},
	}), nil)
	var rejected *serverapi.RunSelectionRejectedError
	if !errors.As(err, &rejected) || rejected.Reason != reason {
		t.Fatalf("Run rejection did not survive transport: %v", err)
	}
}

func TestRunPromptBinaryReportsUnavailableConnectionSelection(t *testing.T) {
	for _, test := range []struct {
		name      string
		selection config.ConnectionSelection
	}{
		{name: "singleton", selection: config.ConnectionSelection{"qa-unknown"}},
		{name: "set", selection: config.ConnectionSelection{"qa-unknown", "qa-also-unknown"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			core, _ := newGatewayTestCore(t, true, true)
			defer core.Close()
			settings := config.Settings{Connection: &test.selection}
			_, selectionErr := settings.ConnectionMembers()
			if selectionErr == nil {
				t.Fatal("undefined selection was accepted")
			}
			gateway, err := NewGateway(runPromptTestDependencies{
				GatewayDependencies: core, run: rejectedRunPrompt{err: selectionErr},
			}, gatewayTestIdentity())
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(rpcwire.NewWebSocketTransport().Handler(gateway.handleConn))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			client, err := remoteclient.DialRemoteForProject(ctx, remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)), core.ProjectID())
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			request := requestfixture.RunPrompt(t, serverapi.RunPromptRequest{
				Intent: serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin()),
				Prompt: "report selection failure",
			})
			_, err = client.RunPrompt(ctx, request, nil)
			if err == nil || err.Error() != selectionErr.Error() {
				t.Fatalf("selection failure did not survive transport: %v; want %v", err, selectionErr)
			}
		})
	}
}

type controlledRunPrompt struct {
	release           <-chan struct{}
	sessionID         string
	selectionWarnings []runpromptpb.RunSelectionWarning
}

type rejectedRunPrompt struct {
	err error
}

func (s rejectedRunPrompt) RunPrompt(context.Context, *runpromptpb.Request, serverapi.RunPromptProgressSink) (*runpromptpb.Success, error) {
	return nil, s.err
}

func (s controlledRunPrompt) RunPrompt(ctx context.Context, _ *runpromptpb.Request, sink serverapi.RunPromptProgressSink) (*runpromptpb.Success, error) {
	sink.PublishRunPromptProgress(ctx, &runpromptpb.ProgressEvent{Payload: &runpromptpb.ProgressEvent_AssistantMessage{
		AssistantMessage: &runpromptpb.AssistantMessage{Phase: runpromptpb.MessagePhase_MESSAGE_PHASE_COMMENTARY, Content: "partial answer"},
	}})

	select {
	case <-s.release:
		return &runpromptpb.Success{
			SessionId: s.sessionID, SessionName: proto.String("Session"),
			Outcome:  &runpromptpb.Success_FinalAnswer{FinalAnswer: "final answer"},
			Duration: durationpb.New(time.Millisecond), SelectionWarnings: s.selectionWarnings,
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type runPromptTestDependencies struct {
	GatewayDependencies
	run apicontract.RunPromptService
}

func (d runPromptTestDependencies) RunPromptClientForProjectWorkspace(context.Context, string, string) (apicontract.RunPromptService, error) {
	return d.run, nil
}

func (d runPromptTestDependencies) RunPromptClientForProjectWorkspaceID(context.Context, string, string) (apicontract.RunPromptService, error) {
	return d.run, nil
}

type runPromptWireFrames struct {
	mu     sync.Mutex
	frames []rpcwire.Frame
}

type observedRunPromptConn struct {
	rpcwire.Conn
	wire *runPromptWireFrames
}

func (c observedRunPromptConn) Send(ctx context.Context, frame rpcwire.Frame) error {
	c.wire.mu.Lock()
	c.wire.frames = append(c.wire.frames, frame)
	c.wire.mu.Unlock()
	return c.Conn.Send(ctx, frame)
}

func TestRunPromptBinaryDeliversProgressBeforeFinalAnswer(t *testing.T) {
	core, _ := newGatewayTestCore(t, true, true)
	defer core.Close()
	release := make(chan struct{})
	var releaseOnce sync.Once
	finish := func() { releaseOnce.Do(func() { close(release) }) }
	defer finish()
	gateway, err := NewGateway(runPromptTestDependencies{
		GatewayDependencies: core,
		run: controlledRunPrompt{
			release: release, sessionID: runtimeids.NewSessionID().String(),
			selectionWarnings: []runpromptpb.RunSelectionWarning{
				runpromptpb.RunSelectionWarning_RUN_SELECTION_WARNING_AGENT_IGNORED_TO_PRESERVE_CACHE,
			},
		},
	}, gatewayTestIdentity())
	if err != nil {
		t.Fatal(err)
	}
	wire := &runPromptWireFrames{}
	server := httptest.NewServer(rpcwire.NewWebSocketTransport().Handler(func(ctx context.Context, conn rpcwire.Conn) {
		gateway.handleConn(ctx, observedRunPromptConn{Conn: conn, wire: wire})
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := remoteclient.DialRemoteForProject(ctx, remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)), core.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	progress := make(chan *runpromptpb.ProgressEvent, 1)
	type result struct {
		response *runpromptpb.Success
		err      error
	}
	done := make(chan result, 1)
	go func() {
		response, err := client.RunPrompt(ctx, requestfixture.RunPrompt(t, serverapi.RunPromptRequest{
			Intent: serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin()),
			Prompt: "continue",
		}), serverapi.RunPromptProgressFunc(func(_ context.Context, event *runpromptpb.ProgressEvent) { progress <- event }))
		done <- result{response: response, err: err}
	}()
	select {
	case event := <-progress:
		if event.GetAssistantMessage() == nil || event.GetAssistantMessage().Content != "partial answer" {
			t.Fatalf("progress content: %v", event)
		}
	case result := <-done:
		t.Fatalf("finished before progress: %v (%v)", result.response, result.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case result := <-done:
		t.Fatalf("final result escaped its release gate: %v (%v)", result.response, result.err)
	default:
	}
	service := runpromptpb.File_kent_api_run_prompt_run_prompt_proto.Services().ByName("RunService")
	eventOperation := gatewayOperationName(t, service.Methods().ByName("Progress"))
	wire.mu.Lock()
	frames := append([]rpcwire.Frame(nil), wire.frames...)
	wire.mu.Unlock()
	var generatedProgress *runpromptpb.ProgressEvent
	for _, frame := range frames {
		if frame.Kind != rpcwire.FrameBinary {
			continue
		}
		envelope, err := protoapi.DecodeEnvelope(frame.Payload)
		if err != nil {
			t.Fatal(err)
		}
		event := envelope.GetNotificationEvent()
		if event == nil || event.Operation != eventOperation {
			continue
		}
		generatedProgress = &runpromptpb.ProgressEvent{}
		if err := protoapi.Decode(event.Payload, generatedProgress); err != nil {
			t.Fatal(err)
		}
	}
	if generatedProgress == nil || generatedProgress.GetAssistantMessage().GetContent() != "partial answer" {
		t.Fatalf("generated progress content was not delivered: %v", generatedProgress)
	}
	finish()
	select {
	case result := <-done:
		if result.err != nil || result.response.GetFinalAnswer() != "final answer" ||
			!reflect.DeepEqual(result.response.SelectionWarnings, []runpromptpb.RunSelectionWarning{
				runpromptpb.RunSelectionWarning_RUN_SELECTION_WARNING_AGENT_IGNORED_TO_PRESERVE_CACHE,
			}) {
			t.Fatalf("final answer: %v (%v)", result.response, result.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	wire.mu.Lock()
	frames = append([]rpcwire.Frame(nil), wire.frames...)
	wire.mu.Unlock()
	var finalResult *runpromptpb.Result
	for _, frame := range frames {
		if frame.Kind != rpcwire.FrameBinary {
			continue
		}
		envelope, err := protoapi.DecodeEnvelope(frame.Payload)
		if err != nil {
			t.Fatal(err)
		}
		response := envelope.GetResult()
		if response == nil || response.Operation != gatewayOperationName(t, service.Methods().ByName("Prompt")) {
			continue
		}
		if response.GetCorrelation() != "run-prompt" {
			t.Fatalf("Run Prompt result correlation = %q", response.GetCorrelation())
		}
		finalResult = &runpromptpb.Result{}
		if err := protoapi.Decode(response.Payload, finalResult); err != nil {
			t.Fatal(err)
		}
	}
	if finalResult.GetSuccess().GetFinalAnswer() != "final answer" {
		t.Fatalf("generated final result = %v", finalResult)
	}
}

func TestRunPromptBinaryPreservesLaunchDenials(t *testing.T) {
	core, _ := newGatewayTestCore(t, true, true)
	defer core.Close()
	target := "blocked"
	callerID := runtimeids.NewSessionID().String()
	for _, tc := range []struct {
		name   string
		denied serverapi.SubagentLaunchDeniedError
		caller *string
	}{
		{
			name:   "not callable",
			denied: serverapi.SubagentLaunchDeniedError{Kind: serverapi.SubagentLaunchDenialNotCallable, Target: &target},
		},
		{
			name: "missing target",
			denied: serverapi.SubagentLaunchDeniedError{
				Kind: serverapi.SubagentLaunchDenialTargetMissing, Target: &target, AvailableRoles: []string{"worker", "fast"},
			},
		},
		{
			name:   "invalid target",
			denied: serverapi.SubagentLaunchDeniedError{Kind: serverapi.SubagentLaunchDenialInvalidTarget},
		},
		{
			name:   "missing parent",
			denied: serverapi.SubagentLaunchDeniedError{Kind: serverapi.SubagentLaunchDenialParentMissing},
		},
		{
			name:   "missing caller",
			denied: serverapi.SubagentLaunchDeniedError{Kind: serverapi.SubagentLaunchDenialCallerMissing},
			caller: &callerID,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gateway, err := NewGateway(runPromptTestDependencies{
				GatewayDependencies: core,
				run:                 rejectedRunPrompt{err: &tc.denied},
			}, gatewayTestIdentity())
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(gateway.Handler())
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			client, err := remoteclient.DialRemoteForProject(ctx, remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)), core.ProjectID())
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			response, err := client.RunPrompt(ctx, requestfixture.RunPrompt(t, serverapi.RunPromptRequest{
				Intent:          serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin()),
				CallerSessionID: tc.caller,
				Prompt:          "must not dispatch",
			}), nil)
			var denied *serverapi.SubagentLaunchDeniedError
			if response != nil || !errors.As(err, &denied) || !reflect.DeepEqual(*denied, tc.denied) {
				t.Fatalf("remote denial = %+v (%v), want %+v", denied, err, tc.denied)
			}
			if tc.caller != nil {
				var missing *sessioncontract.SessionNotFoundError
				if !errors.Is(err, sessioncontract.ErrSessionNotFound) || !errors.As(err, &missing) || missing.SessionID == nil || *missing.SessionID != *tc.caller {
					t.Fatalf("missing caller lost typed session metadata: %v", err)
				}
			}
		})
	}
}
