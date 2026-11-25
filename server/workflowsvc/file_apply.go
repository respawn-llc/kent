package workflowsvc

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"

	"core/server/chatcontext"
	"core/server/metadata"
	"core/server/workflowconfig"
	"core/server/workflowfile"
	"core/server/workflowstore"
	"core/shared/config"
)

type SavedFileRenames struct {
	Hash    [sha256.Size]byte
	Renames workflowfile.Renames
}

// ApplyWorkflowFile observes the selected file once. A GUI edit supplies its
// rename information only for the exact bytes it installed.
func (s *Service) ApplyWorkflowFile(ctx context.Context, path string, workspaceID *string, settings chatcontext.FixedRootWorkspaceResolver, saved *SavedFileRenames, confirmation *workflowstore.WorkflowGraphSaveImpact) (workflowstore.FileApplyResult, error) {
	sourceError := func(err error) (workflowstore.FileApplyResult, error) {
		return workflowstore.FileApplyResult{Outcome: workflowstore.FileSourceError, SourceError: err}, nil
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
	data, err := os.ReadFile(resolved)
	if err != nil {
		return sourceError(err)
	}
	doc, err := workflowfile.Decode(data)
	if err != nil {
		return sourceError(err)
	}
	source, err := s.metadata.ResolveWorkflowSource(ctx, doc.ID, resolved, workspaceID)
	if err != nil {
		var conflict metadata.WorkflowSourceConflict
		if errors.As(err, &conflict) {
			return sourceError(err)
		}
		return workflowstore.FileApplyResult{}, err
	}
	hash := sha256.Sum256(data)
	req := workflowstore.FileApplyRequest{Definition: doc.Definition, Path: resolved, WorkspaceID: workspaceID, Hash: hash, Confirmation: confirmation, ValidationRoot: source.ValidationRoot}
	if status, done := req.RevisionOutcome(source); done {
		return workflowstore.FileApplyResult{Outcome: status}, nil
	}
	if saved != nil && saved.Hash == hash {
		req.Renames = saved.Renames
	}
	app, err := settings.ReadSettings(source.ValidationRoot)
	if err != nil {
		return workflowstore.FileApplyResult{}, err
	}
	req.Roles = workflowconfig.Catalog{App: app}
	return runWorkflowGraphMutation(ctx, s, doc.ID, func(ctx context.Context) (workflowstore.FileApplyResult, error) {
		return s.store.ApplyWorkflowFile(ctx, req)
	})
}
