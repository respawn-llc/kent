package remoteattach

import (
	"context"
	"errors"
	"strings"

	"core/shared/client"
	"core/shared/config"
)

type projectWorkspaceDialer func(context.Context, string, string) (*client.Remote, error)
type sessionDialer func(context.Context, string) (*client.Remote, error)

func BindProjectWorkspace(ctx context.Context, current *client.Remote, cfg config.Connection, projectID, workspaceID, rootID string) (*client.Remote, error) {
	return bindProjectWorkspace(ctx, current, projectID, workspaceID, rootID, func(ctx context.Context, projectID, workspaceID string) (*client.Remote, error) {
		if workspaceID != "" {
			return client.DialRemoteForProjectWorkspaceID(ctx, client.ConfiguredTarget(cfg), projectID, workspaceID)
		}
		return client.DialRemoteForProjectWorkspace(ctx, client.ConfiguredTarget(cfg), projectID, cfg.WorkspaceRoot)
	})
}

func BindSession(ctx context.Context, current *client.Remote, cfg config.Connection, sessionID, rootID string) (*client.Remote, error) {
	return bindSession(ctx, current, sessionID, rootID, func(ctx context.Context, sessionID string) (*client.Remote, error) {
		return client.DialRemoteForSession(ctx, client.ConfiguredTarget(cfg), sessionID)
	})
}

func bindProjectWorkspace(ctx context.Context, current *client.Remote, projectID, workspaceID, rootID string, dial projectWorkspaceDialer) (*client.Remote, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, errors.New("project id is required")
	}
	workspaceID = strings.TrimSpace(workspaceID)
	return replaceRemoteAttachment(ctx, current, rootID, func(ctx context.Context) (*client.Remote, error) {
		return dial(ctx, projectID, workspaceID)
	})
}

func bindSession(ctx context.Context, current *client.Remote, sessionID, rootID string, dial sessionDialer) (*client.Remote, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, errors.New("session id is required")
	}
	if current == nil {
		return nil, errors.New("remote server is required")
	}
	handoff, found, err := current.TakeSessionHandoff(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if found {
		return replaceWithEstablishedRemote(ctx, current, handoff, rootID)
	}
	return replaceRemoteAttachment(ctx, current, rootID, func(ctx context.Context) (*client.Remote, error) {
		return dial(ctx, sessionID)
	})
}

func replaceRemoteAttachment(
	ctx context.Context,
	current *client.Remote,
	rootID string,
	dial func(context.Context) (*client.Remote, error),
) (*client.Remote, error) {
	if current == nil {
		return nil, errors.New("remote server is required")
	}
	if dial == nil {
		return nil, errors.New("remote attachment dialer is required")
	}
	nextRemote, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	return replaceWithEstablishedRemote(ctx, current, nextRemote, rootID)
}

func replaceWithEstablishedRemote(
	ctx context.Context,
	current *client.Remote,
	nextRemote *client.Remote,
	rootID string,
) (*client.Remote, error) {
	if nextRemote == nil {
		return nil, errors.New("replacement remote is required")
	}
	if err := nextRemote.RequireRoot(rootID); err != nil {
		return nil, errors.Join(err, nextRemote.Close())
	}
	// The successor is fully established at this point. Remote.Close marks the
	// superseded connection closed before its transport teardown can fail, so a
	// teardown error cannot roll the binding back to a usable current remote.
	_ = current.Close()
	return nextRemote, nil
}
