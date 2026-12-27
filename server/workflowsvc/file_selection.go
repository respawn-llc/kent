package workflowsvc

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"core/server/chatcontext"
	"core/server/workflow"
	"core/server/workflowfile"
	"core/server/workflowstore"
	"core/shared/config"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

func (s *Service) projectWorkflowWorkspace(ctx context.Context, projectID string, workspaceID *string) (string, string, error) {
	if workspaceID == nil {
		w, err := s.metadata.ResolveProjectSourceWorkspace(ctx, projectID)
		return w.ID, w.CanonicalRootPath, err
	}
	w, err := s.metadata.GetProjectWorkspaceCatalogRow(ctx, projectID, serverapi.NewProjectWorkspaceSelectorForID(*workspaceID))
	return w.WorkspaceID, w.CanonicalRoot, err
}

type WorkflowFileSelection struct {
	WorkspaceID *string
	Document    *workflowfile.Document
	Base        *pb.FileDraftBase
	Source      workflowstore.FileSourceStatus
	id          *runtimeids.WorkflowID
	permissions *fs.FileMode
}

func (f WorkflowFileSelection) applyRequest() workflowstore.FileApplyRequest {
	req := workflowstore.FileApplyRequest{Path: f.Source.Path, WorkspaceID: f.WorkspaceID, Hash: [sha256.Size]byte(f.Base.Fingerprint)}
	if f.Document != nil {
		req.Definition = f.Document.Definition
	} else {
		req.Definition = workflowfile.Definition{ID: *f.id, Revision: *f.Source.Revision}
	}
	return req
}

func (s *Service) inspectWorkflowFile(ctx context.Context, f WorkflowFileSelection) (workflowstore.FileSourceStatus, *string, error) {
	status, root, err := s.store.InspectWorkflowFileSource(ctx, f.applyRequest())
	if f.Source.Diagnostic != nil && status.Outcome != workflowstore.FileSourceIdentityConflict {
		status.Outcome, status.Diagnostic = f.Source.Outcome, f.Source.Diagnostic
	}
	return status, root, err
}

func (s *Service) workflowFilePath(ctx context.Context, path string, workspaceID, projectID *string) (string, *string, error) {
	if projectID != nil {
		id, root, err := s.projectWorkflowWorkspace(ctx, *projectID, workspaceID)
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		return path, &id, err
	}
	if workspaceID != nil {
		workspaceID = new(strings.TrimSpace(*workspaceID))
		if !filepath.IsAbs(path) {
			w, err := s.metadata.GetWorkspaceByID(ctx, *workspaceID)
			return filepath.Join(w.CanonicalRootPath, path), workspaceID, err
		}
	}
	return path, workspaceID, nil
}

func (s *Service) readSelectedWorkflowFile(ctx context.Context, path string, workspaceID *string) (WorkflowFileSelection, error) {
	path, workspaceID, err := s.workflowFilePath(ctx, path, workspaceID, nil)
	if err != nil {
		return WorkflowFileSelection{}, err
	}
	return readWorkflowFileAt(path, workspaceID, nil), nil
}

func readWorkflowFileAt(path string, workspaceID *string, candidate *workflowfile.Document) WorkflowFileSelection {
	f := WorkflowFileSelection{WorkspaceID: workspaceID, Source: workflowstore.FileSourceStatus{Path: path}}
	sourceError := func(kind workflowstore.FileSourceOutcome, err error) WorkflowFileSelection {
		if errors.Is(err, fs.ErrNotExist) {
			kind = workflowstore.FileSourceMissing
		}
		f.Source.Outcome, f.Source.Diagnostic = kind, err
		return f
	}
	resolved, err := resolveWorkflowFilePath(path, config.ResolveExistingPathRealPath)
	f.Source.Path = resolved
	if err != nil {
		return sourceError(workflowstore.FileSourceUnreadable, err)
	}
	info, err := os.Stat(resolved)
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("expected a regular Workflow file at %q", resolved)
	}
	if err != nil {
		return sourceError(workflowstore.FileSourceUnreadable, err)
	}
	f.permissions = new(info.Mode().Perm())
	data, err := os.ReadFile(resolved)
	if err != nil {
		return sourceError(workflowstore.FileSourceUnreadable, err)
	}
	f.Base = fileBase(data)
	var header workflowfile.Header
	f.Document = candidate
	if !candidate.Matches(data) {
		f.Document, err = header.Decode(data)
	}
	if err != nil {
		f.id, f.Source.Revision = header.ID, header.Revision
		if header.Revision != nil && *header.Revision <= 0 {
			f.Source.Revision = nil
		}
		kind := workflowstore.FileSourceMalformed
		var unsupported workflowfile.UnsupportedVersion
		if errors.As(err, &unsupported) {
			kind = workflowstore.FileSourceUnsupported
		}
		return sourceError(kind, workflowfile.DecodeError{Path: resolved, Cause: err})
	}
	f.id, f.Source.Outcome, f.Source.Revision = &f.Document.ID, workflowstore.FileSourceRead, &f.Document.Revision
	return f
}

func resolveWorkflowFilePath(path string, resolve func(string) (string, error)) (string, error) {
	if workflowfile.IsNativePath(path) {
		resolved, err := resolve(path)
		if err != nil {
			return path, err
		}
		path = resolved
		if workflowfile.IsNativePath(path) {
			return path, nil
		}
	}
	return path, fmt.Errorf("%q: expected a UTF-8 path with a .kwf extension", path)
}

func (s *Service) WorkflowFileSourceStatus(ctx context.Context, selection *pb.FileSelection) (*pb.FileSourceStatus, error) {
	f, err := s.readSelectedWorkflowFile(ctx, selection.Path, selection.WorkspaceId)
	if err != nil || f.Document == nil {
		return workflowFileSource(&f.Source), err
	}
	status, _, err := s.inspectWorkflowFile(ctx, f)
	return workflowFileSource(&status), err
}

func (s *Service) OpenWorkflowFile(ctx context.Context, req *pb.FileOpenRequest, settings chatcontext.FixedRootWorkspaceResolver) (*pb.FileOpenResponse, error) {
	if project := req.GetProject(); project != nil {
		link, err := s.store.GetProjectWorkflowLink(ctx, project.LinkId)
		if err != nil {
			return nil, err
		}
		workspaceID, _, err := s.projectWorkflowWorkspace(ctx, link.ProjectID, project.WorkspaceId)
		if err != nil {
			return nil, err
		}
		path, err := s.metadata.WorkflowSourcePath(ctx, link.WorkflowID)
		if err != nil {
			return nil, err
		}
		return s.openWorkflowFile(ctx, readWorkflowFileAt(path, &workspaceID, nil), &link.WorkflowID, settings)
	}
	selection := req.GetIsolated()
	if selection == nil {
		return nil, errors.New("a Workflow file or Project link is required")
	}
	path, _, err := s.workflowFilePath(ctx, selection.Path, selection.WorkspaceId, nil)
	if err != nil {
		return nil, err
	}
	return s.openWorkflowFile(ctx, readWorkflowFileAt(path, nil, nil), nil, settings)
}

func (s *Service) openWorkflowFile(ctx context.Context, f WorkflowFileSelection, expected *runtimeids.WorkflowID, settings chatcontext.FixedRootWorkspaceResolver) (*pb.FileOpenResponse, error) {
	if expected != nil {
		f.requireWorkflowID(*expected)
	}
	result := &pb.FileOpenResponse{Selection: &pb.FileSelection{Path: f.Source.Path, WorkspaceId: f.WorkspaceID}, Source: workflowFileSource(&f.Source)}
	if f.Source.Diagnostic != nil {
		return result, nil
	}
	status, root, err := s.inspectWorkflowFile(ctx, f)
	result.Source = workflowFileSource(&status)
	if err == nil && status.Outcome == workflowstore.FileSourceIdentityConflict {
		if expected != nil {
			return result, nil
		}
		root, err = s.metadata.WorkflowValidationRoot(ctx, f.Source.Path, f.WorkspaceID)
	}
	if err != nil {
		return nil, err
	}
	draft, err := fileDraft(f.Document.Definition)
	if err != nil {
		return nil, err
	}
	result.ValidationRoot = root
	result.Edit = &pb.FileDraftEdit{Base: f.Base, Draft: draft}
	roles, err := workflowFileRoleLoader(settings)(root)
	s.rememberWorkflowFile(ctx, f.Source.Path, f.Document.Name)
	if err != nil {
		result.CandidateDiagnostic = fileDiagnostic(err)
		return result, nil
	}
	definition, validations, diagnostic := workflowstore.EvaluateWorkflowFileDraft(
		f.Document.Definition, workflow.ValidationOptions{RoleResolver: roles}, root,
	)
	result.CandidateDiagnostic = fileDiagnostic(diagnostic)
	result.ValidationResults, err = fileValidation(definition, validations)
	return result, err
}
