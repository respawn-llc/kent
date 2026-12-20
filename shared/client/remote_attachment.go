package client

import (
	"errors"
	"fmt"
	"strings"

	"core/shared/protoapi"
	connectionpb "core/shared/protoapi/gen/kent/api/connection"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	"core/shared/runtimeids"
)

type remoteAttachmentIntent struct {
	project *connectionpb.AttachProjectRequest
	session *connectionpb.AttachSessionRequest
}

// ProjectAttachment is the caller-facing binding established by Connection setup.
type ProjectAttachment struct {
	ProjectID     string
	WorkspaceID   string
	WorkspaceRoot string
}

func newRemoteDefaultProjectAttachmentIntent(projectID string) (*remoteAttachmentIntent, error) {
	if err := validateRemoteAttachmentField("project ID", projectID); err != nil {
		return nil, err
	}
	return &remoteAttachmentIntent{project: &connectionpb.AttachProjectRequest{ProjectId: projectID}}, nil
}

func newRemoteProjectWorkspaceIDAttachmentIntent(projectID string, workspaceID string) (*remoteAttachmentIntent, error) {
	intent, err := newRemoteDefaultProjectAttachmentIntent(projectID)
	if err != nil {
		return nil, err
	}
	if err := validateRemoteAttachmentField("workspace ID", workspaceID); err != nil {
		return nil, err
	}
	intent.project.Workspace = &connectionpb.AttachProjectRequest_WorkspaceId{WorkspaceId: workspaceID}
	return intent, nil
}

func newRemoteProjectWorkspaceRootAttachmentIntent(projectID string, workspaceRoot string) (*remoteAttachmentIntent, error) {
	intent, err := newRemoteDefaultProjectAttachmentIntent(projectID)
	if err != nil {
		return nil, err
	}
	if err := validateRemoteAttachmentField("workspace root", workspaceRoot); err != nil {
		return nil, err
	}
	intent.project.Workspace = &connectionpb.AttachProjectRequest_WorkspaceRoot{WorkspaceRoot: workspaceRoot}
	return intent, nil
}

func newRemoteSessionAttachmentIntent(sessionID string) (*remoteAttachmentIntent, error) {
	if err := validateRemoteAttachmentField("session ID", sessionID); err != nil {
		return nil, errRemoteSessionIDRequired
	}
	selector, err := runtimeids.ParseSessionSelector(sessionID)
	if err != nil {
		return nil, err
	}
	return sessionAttachmentIntent(selector), nil
}

func sessionAttachmentIntent(selector runtimeids.SessionSelector) *remoteAttachmentIntent {
	return &remoteAttachmentIntent{session: &connectionpb.AttachSessionRequest{SessionId: protoapi.SessionSelectorToProto(selector)}}
}

// Reconnect with the original Project selection or the canonical Session and
// capability from the most recent successful handshake.
func reattachmentIntent(binding *connectionpb.AttachmentSuccess) *remoteAttachmentIntent {
	if session := binding.GetSession(); session != nil {
		intent := sessionAttachmentIntent(runtimeids.SessionIDFromProto(session.SessionId))
		intent.session.ReattachCapability = &session.ReattachCapability
		return intent
	}
	project := binding.GetProject()
	if project == nil {
		return nil
	}
	request := &connectionpb.AttachProjectRequest{ProjectId: project.ProjectId}
	switch selection := project.WorkspaceSelection.(type) {
	case *connectionpb.ProjectAttachment_SelectedById:
		request.Workspace = &connectionpb.AttachProjectRequest_WorkspaceId{WorkspaceId: selection.SelectedById.WorkspaceId}
	case *connectionpb.ProjectAttachment_SelectedByRoot:
		request.Workspace = &connectionpb.AttachProjectRequest_WorkspaceRoot{WorkspaceRoot: selection.SelectedByRoot.RequestedRoot}
	}
	return &remoteAttachmentIntent{project: request}
}

func (i *remoteAttachmentIntent) validateResponse(response *connectionpb.AttachmentSuccess) error {
	if i.session != nil {
		session := response.GetSession()
		if session == nil {
			return errors.New("session attach returned a non-session attachment")
		}
		if id, canonical := i.session.SessionId.Value.(*sharedpb.SessionSelector_SessionId); canonical && session.SessionId != id.SessionId {
			return fmt.Errorf("session attach returned session %q, want %q", session.SessionId, id.SessionId)
		}
		return nil
	}
	project := response.GetProject()
	if project == nil {
		return errors.New("project attach returned a non-project attachment")
	}
	if project.ProjectId != i.project.ProjectId {
		return fmt.Errorf("project attach returned project %q, want %q", project.ProjectId, i.project.ProjectId)
	}
	switch requested := i.project.Workspace.(type) {
	case nil:
		if project.WorkspaceSelection != nil {
			return errors.New("project attach returned a different workspace selection")
		}
	case *connectionpb.AttachProjectRequest_WorkspaceId:
		if project.GetSelectedById().GetWorkspaceId() != requested.WorkspaceId {
			return fmt.Errorf("project attach returned workspace %q, want %q", project.WorkspaceId, requested.WorkspaceId)
		}
	case *connectionpb.AttachProjectRequest_WorkspaceRoot:
		selection := project.GetSelectedByRoot()
		if selection.GetRequestedRoot() != requested.WorkspaceRoot {
			return errors.New("project attach returned a different requested workspace root")
		}
	default:
		return errors.New("unknown workspace selection")
	}
	return nil
}

func remoteAttachmentProjectBinding(response *connectionpb.AttachmentSuccess) (ProjectAttachment, bool) {
	if project := response.GetProject(); project != nil {
		return ProjectAttachment{ProjectID: project.ProjectId, WorkspaceID: project.WorkspaceId, WorkspaceRoot: project.WorkspaceRoot}, true
	}
	if session := response.GetSession(); session != nil {
		return ProjectAttachment{ProjectID: session.ProjectId, WorkspaceID: session.WorkspaceId, WorkspaceRoot: session.WorkspaceRoot}, true
	}
	return ProjectAttachment{}, false
}

func validateRemoteAttachmentField(name string, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s is required", name)
	}
	if strings.TrimSpace(value) != value {
		return fmt.Errorf("%s must not have leading or trailing whitespace", name)
	}
	return nil
}
