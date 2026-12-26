package workflowsvc

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"core/server/chatcontext"
	"core/server/workflow"
	"core/server/workflowfile"
	"core/server/workflowstore"
	"core/shared/config"
	"core/shared/fileinstall"
	"core/shared/runtimeids"
)

type WorkflowFileCreateRequest struct {
	Path        string
	Name        string
	ProjectID   *string
	WorkspaceID *string
}

type WorkflowFileCopyRequest struct {
	Path        string
	WorkspaceID *string
	Base        WorkflowFileBase
	Definition  workflowfile.Definition
	Edits       workflowfile.Renames
}

func (s *Service) WorkflowCreateDirectory(ctx context.Context, projectID *string) (string, error) {
	if projectID == nil {
		return s.globalWorkflowDirectory(), nil
	}
	w, err := s.metadata.ResolveProjectSourceWorkspace(ctx, *projectID)
	if err != nil {
		return "", err
	}
	return workspaceWorkflowDirectory(w.CanonicalRootPath), nil
}

func (s *Service) SuggestWorkflowCopyPath(ctx context.Context, path string) (string, error) {
	path, err := config.ResolveExistingAncestorRealPath(path)
	if err != nil {
		return "", err
	}
	stem := strings.TrimSuffix(path, filepath.Ext(path))
	for n := 1; ; n++ {
		candidate := fmt.Sprintf("%s-%d.kwf", stem, n)
		if _, err := os.Lstat(candidate); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		claimed, err := s.metadata.WorkflowSourcePathClaimed(ctx, candidate)
		if err != nil || !claimed {
			return candidate, err
		}
	}
}

func (s *Service) CreateWorkflowFile(ctx context.Context, req WorkflowFileCreateRequest, settings chatcontext.FixedRootWorkspaceResolver) (WorkflowFileSaveResult, error) {
	return observeTaskOperation(ctx, s.currentNodeExecution, func(owned context.Context) (WorkflowFileSaveResult, error) {
		if req.ProjectID != nil {
			req.ProjectID = new(strings.TrimSpace(*req.ProjectID))
			if req.WorkspaceID == nil {
				w, err := s.metadata.ResolveProjectSourceWorkspace(owned, *req.ProjectID)
				if err != nil {
					return WorkflowFileSaveResult{}, err
				}
				req.WorkspaceID = &w.ID
			}
		}
		d := workflowfile.Document{Definition: workflowfile.Definition{
			ID: runtimeids.NewWorkflowID(), Revision: 1, Name: strings.TrimSpace(req.Name),
			Nodes: workflowfile.Keyed[workflowfile.Node]{"start": {Kind: workflow.NodeKindStart}},
		}}
		raw, _, err := d.Render(workflowfile.Renames{})
		if err != nil {
			return WorkflowFileSaveResult{}, err
		}
		return s.installNewWorkflowFile(owned, req.Path, req.WorkspaceID, settings, raw, nil, req.ProjectID)
	})
}

func (s *Service) SaveWorkflowFileCopy(ctx context.Context, req WorkflowFileCopyRequest, settings chatcontext.FixedRootWorkspaceResolver) (WorkflowFileSaveResult, error) {
	return observeTaskOperation(ctx, s.currentNodeExecution, func(owned context.Context) (WorkflowFileSaveResult, error) {
		draft, err := renderWorkflowFileDraft(req.Base, req.Definition, req.Edits)
		if err != nil {
			return WorkflowFileSaveResult{Outcome: FileSaveInvalidDraft, CandidateError: err}, nil
		}
		raw, _, err := draft.renderAt(runtimeids.NewWorkflowID(), 1)
		if err != nil {
			return WorkflowFileSaveResult{Outcome: FileSaveInvalidDraft, CandidateError: err}, nil
		}
		return s.installNewWorkflowFile(owned, req.Path, req.WorkspaceID, settings, raw, draft.evidence, nil)
	})
}

func (s *Service) installNewWorkflowFile(ctx context.Context, path string, workspaceID *string, settings chatcontext.FixedRootWorkspaceResolver, raw []byte, evidence *workflowfile.SavedEdit, project *string) (WorkflowFileSaveResult, error) {
	path, workspaceID, err := s.workflowFileSelectionPath(ctx, path, workspaceID)
	if err != nil {
		return WorkflowFileSaveResult{}, err
	}
	path, err = config.ResolveExistingAncestorRealPath(path)
	if err != nil {
		return WorkflowFileSaveResult{}, err
	}
	if !utf8.ValidString(path) || filepath.Ext(path) != ".kwf" {
		return WorkflowFileSaveResult{}, errors.New("expected a UTF-8 path with a .kwf extension")
	}
	doc, err := workflowfile.Decode(raw)
	if err != nil {
		return WorkflowFileSaveResult{}, err
	}
	base := WorkflowFileBase{Bytes: raw, Fingerprint: sha256.Sum256(raw)}
	f := WorkflowFileSelection{WorkspaceID: workspaceID, Document: doc, Base: &base, Source: workflowstore.FileSourceStatus{Path: path}}
	status, root, err := s.store.InspectWorkflowFileSource(ctx, f.applyRequest())
	if err != nil {
		return WorkflowFileSaveResult{}, err
	}
	result := WorkflowFileSaveResult{Source: &status}
	if status.Outcome == workflowstore.FileSourceIdentityConflict {
		result.Outcome = FileSaveSourceError
		return result, nil
	}
	canWrite, err := result.validateDraftForWrite(doc.Definition, root, evidence, settings)
	if err != nil {
		return result, err
	}
	if !canWrite {
		result.Outcome = FileSaveInvalidDraft
		return result, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return result, err
	}
	published, err := (fileinstall.Options{}).Write(path, raw, fileinstall.Create, nil)
	if !published {
		return result, err
	}
	if err != nil {
		slog.Warn("clean up Workflow file staging", "path", path, "error", err)
	}
	result.Saved = &SavedWorkflowFile{Path: path, ID: doc.ID, Revision: doc.Revision, Base: base, Changed: true}
	s.rememberWorkflowFile(ctx, path, doc.Name)
	result.Outcome = FileSaved
	if project != nil {
		applied, err := s.attachWorkflowFile(ctx, *project, path, workspaceID, &doc.ID, settings)
		result.recordApply(applied, err)
	}
	return result, nil
}
