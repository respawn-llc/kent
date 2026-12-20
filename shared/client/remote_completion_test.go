package client

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"testing/synctest"

	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	"core/shared/rpcwire"
)

func TestCanceledReceiveRetainsCancellationWithTransportFailure(t *testing.T) {
	for range 100 {
		ctx, cancel := context.WithCancel(t.Context())
		conn := &completionConn{events: make(chan rpcwire.Event, 1)}
		conn.events <- rpcwire.Event{Err: io.ErrClosedPipe}
		cancel()
		if _, err := receiveFrame(ctx, conn); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled receive lost cancellation: %v", err)
		}
	}
}

func TestCanceledSendRetainsCancellationWithTransportFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn := &completionConn{send: func(rpcwire.Frame) error {
		cancel()
		return io.ErrClosedPipe
	}}
	method := projectpb.File_kent_api_project_project_proto.Services().
		ByName("ProjectCatalogService").Methods().ByName("List")
	operation, err := protoapi.OperationFromDescriptor(method)
	if err != nil {
		t.Fatal(err)
	}
	err = callBinaryRPC(ctx, conn, "canceled-send", operation, &projectpb.ProjectListRequest{Limit: 20}, &projectpb.ProjectListResult{})
	if !errors.Is(err, context.Canceled) || !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("canceled send lost cancellation or transport failure: %v", err)
	}
}

type completionConn struct {
	events chan rpcwire.Event
	closed chan struct{}
	close  sync.Once
	send   func(rpcwire.Frame) error
}

func (c *completionConn) Send(_ context.Context, frame rpcwire.Frame) error { return c.send(frame) }
func (c *completionConn) Events() <-chan rpcwire.Event                      { return c.events }
func (c *completionConn) Closed() <-chan struct{}                           { return c.closed }
func (c *completionConn) Close() error {
	c.close.Do(func() { close(c.closed) })
	return nil
}

func TestCompletedResponseSurvivesImmediateConnectionEOF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := &completionConn{events: make(chan rpcwire.Event, 2), closed: make(chan struct{})}
		control := newRemoteControlConn(conn)
		conn.send = func(frame rpcwire.Frame) error {
			envelope, err := protoapi.DecodeEnvelope(frame.Payload)
			if err != nil {
				return err
			}
			result, err := remoteProjectListResultFrame("project-1", envelope.GetCall().Correlation)
			if err != nil {
				return err
			}
			conn.events <- rpcwire.Event{Frame: result}
			conn.events <- rpcwire.Event{Err: io.EOF}
			// A buffered response remains valid even if the reader finishes
			// processing the following EOF before Send returns.
			synctest.Wait()
			return nil
		}
		method := projectpb.File_kent_api_project_project_proto.Services().
			ByName("ProjectCatalogService").Methods().ByName("List")
		result := &projectpb.ProjectListResult{}
		operation, err := protoapi.OperationFromDescriptor(method)
		if err != nil {
			t.Fatal(err)
		}
		err = control.callBinary(t.Context(), operation, &projectpb.ProjectListRequest{Limit: 20}, result)
		if closeErr := control.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil {
			t.Fatalf("completed response lost to EOF: %v", err)
		}
		if len(result.GetSuccess().GetProjects()) != 1 {
			t.Fatalf("completed result missing: %v", result)
		}
	})
}
