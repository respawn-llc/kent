package workflowsvc

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"core/server/chatcontext"
	"core/server/workflow"
	"core/server/workflowconfig"
	"core/server/workflowfile"
	"core/server/workflowstore"
	"core/shared/config"
)

// ApplyWorkflowFile observes the selected file once. A GUI edit supplies its
// rename information only for the exact bytes it installed.
func (s *Service) ApplyWorkflowFile(ctx context.Context, path string, workspaceID *string, settings chatcontext.FixedRootWorkspaceResolver, saved *workflowfile.SavedEdit, confirmation *workflowstore.WorkflowGraphSaveImpact) (workflowstore.FileApplyResult, error) {
	sourceError := func(err error) (workflowstore.FileApplyResult, error) {
		return workflowstore.FileApplyResult{Outcome: workflowstore.FileSourceError, SourceError: err}, nil
	}
	if workspaceID != nil {
		workspaceID = new(strings.TrimSpace(*workspaceID))
	}
	if workspaceID != nil && !filepath.IsAbs(path) {
		w, err := s.metadata.GetWorkspaceByID(ctx, *workspaceID)
		if err != nil {
			return workflowstore.FileApplyResult{}, err
		}
		path = filepath.Join(w.CanonicalRootPath, path)
	}
	resolved, err := config.ResolveExistingPathRealPath(path)
	if err != nil {
		return sourceError(err)
	}
	if !utf8.ValidString(resolved) {
		return sourceError(fmt.Errorf("invalid UTF-8 in Workflow path %q", resolved))
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return sourceError(err)
	}
	if !info.Mode().IsRegular() {
		return sourceError(fmt.Errorf("expected a regular Workflow file at %q", resolved))
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return sourceError(err)
	}
	doc, err := workflowfile.Decode(data)
	if err != nil {
		return sourceError(workflowfile.DecodeError{Path: resolved, Cause: err})
	}
	req := workflowstore.FileApplyRequest{Definition: doc.Definition, Path: resolved, WorkspaceID: workspaceID, Hash: sha256.Sum256(data), Confirmation: confirmation, SavedEdit: saved}
	req.ReadRoles = func(root *string) (workflow.RoleResolver, error) {
		app, err := settings.ReadSettings(root)
		if err != nil {
			return nil, err
		}
		return workflowconfig.Catalog{App: app}, nil
	}
	return runWorkflowGraphMutation(ctx, s, doc.ID, func(ctx context.Context) (workflowstore.FileApplyResult, error) {
		return s.store.ApplyWorkflowFile(ctx, req)
	})
}
