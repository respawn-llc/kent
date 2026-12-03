package app

import (
	"context"
	"errors"
	"sync"
	"time"

	"core/shared/apicontract"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sessionpb "core/shared/protoapi/gen/kent/api/session"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"

	"google.golang.org/protobuf/proto"
)

const uiRuntimeControlTimeout = 3 * time.Second
const uiChatSettingsTimeout = 30 * time.Second
const uiRuntimeHydrationReadTimeout = 10 * time.Second

var errRuntimeTranscriptRefreshUnsupported = errors.New("runtime transcript refresh is not available in the tui-redesign emergency path")

var uiRuntimeReadTimeout = 300 * time.Millisecond

type sessionRuntimeClient struct {
	reads     apicontract.SessionViewService
	sessionID string

	mu          sync.RWMutex
	mainView    *runtimepb.MainView
	hasMainView bool
}

func newUIRuntimeClientWithReads(
	sessionID string,
	reads apicontract.SessionViewService,
) *sessionRuntimeClient {
	if reads == nil {
		return nil
	}
	return &sessionRuntimeClient{
		sessionID: sessionID,
		reads:     reads,
		mainView:  &runtimepb.MainView{Session: &runtimepb.SessionView{SessionId: sessionID}, Status: &runtimepb.Status{}},
	}
}

func runtimeControlCall[T any](call func(ctx context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(context.Background(), uiRuntimeControlTimeout)
	defer cancel()
	return call(ctx)
}

func runtimeControlCallNoResult(call func(ctx context.Context) error) error {
	_, err := runtimeControlCall(func(ctx context.Context) (struct{}, error) {
		return struct{}{}, call(ctx)
	})
	return err
}

func (c *sessionRuntimeClient) MainView() *runtimepb.MainView {
	view, _ := c.cachedMainView()
	return view
}

func (c *sessionRuntimeClient) Status() *runtimepb.Status {
	return c.MainView().Status
}

func (c *sessionRuntimeClient) SessionView() *runtimepb.SessionView {
	return c.MainView().Session
}

func (c *sessionRuntimeClient) fetchMainView() (*runtimepb.MainView, error) {
	ctx, cancel := context.WithTimeout(context.Background(), uiRuntimeHydrationReadTimeout)
	defer cancel()
	resp, err := c.reads.GetSessionMainView(ctx, &sessionpb.MainViewRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: c.sessionID}}})
	if err != nil {
		return nil, err
	}
	view := proto.Clone(resp.MainView).(*runtimepb.MainView)
	return view, nil
}
