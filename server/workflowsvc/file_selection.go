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
	"unicode/utf8"

	"core/server/chatcontext"
	"core/server/workflow"
	"core/server/workflowfile"
	"core/server/workflowstore"
	"core/shared/config"
)

type WorkflowFileBase struct {
	Bytes       []byte
	Fingerprint [sha256.Size]byte
}

type WorkflowFileSelection struct {
	WorkspaceID *string
	Document    *workflowfile.Document
	Base        *WorkflowFileBase
	Source      workflowstore.FileSourceStatus
	regular     bool
	permissions fs.FileMode
}

func (f WorkflowFileSelection) applyRequest() workflowstore.FileApplyRequest {
	return workflowstore.FileApplyRequest{
		Definition: f.Document.Definition, Path: f.Source.Path, WorkspaceID: f.WorkspaceID, Hash: f.Base.Fingerprint,
	}
}

func (s *Service) workflowFileSelectionPath(ctx context.Context, path string, workspaceID *string) (string, *string, error) {
	if workspaceID != nil {
		workspaceID = new(strings.TrimSpace(*workspaceID))
		if !filepath.IsAbs(path) {
			w, err := s.metadata.GetWorkspaceByID(ctx, *workspaceID)
			if err != nil {
				return path, workspaceID, err
			}
			path = filepath.Join(w.CanonicalRootPath, path)
		}
	}
	return path, workspaceID, nil
}

func (s *Service) readSelectedWorkflowFile(ctx context.Context, path string, workspaceID *string) (WorkflowFileSelection, error) {
	path, workspaceID, err := s.workflowFileSelectionPath(ctx, path, workspaceID)
	if err != nil {
		return WorkflowFileSelection{}, err
	}
	f := WorkflowFileSelection{WorkspaceID: workspaceID, Source: workflowstore.FileSourceStatus{Path: path}}
	sourceError := func(kind workflowstore.FileSourceOutcome, err error) (WorkflowFileSelection, error) {
		f.Source.Outcome, f.Source.Diagnostic = kind, err
		return f, nil
	}
	resolved, err := config.ResolveExistingPathRealPath(path)
	if err != nil {
		return sourceError(workflowFileIOOutcome(err), err)
	}
	f.Source.Path = resolved
	if !utf8.ValidString(resolved) {
		return sourceError(workflowstore.FileSourceUnreadable, fmt.Errorf("invalid UTF-8 in Workflow path %q", resolved))
	}
	info, err := os.Stat(resolved)
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("expected a regular Workflow file at %q", resolved)
	}
	if err != nil {
		return sourceError(workflowFileIOOutcome(err), err)
	}
	f.regular = true
	f.permissions = info.Mode().Perm()
	data, err := os.ReadFile(resolved)
	if err != nil {
		return sourceError(workflowFileIOOutcome(err), err)
	}
	f.Base = &WorkflowFileBase{Bytes: data, Fingerprint: sha256.Sum256(data)}
	f.Document, err = workflowfile.Decode(data)
	if err != nil {
		kind := workflowstore.FileSourceMalformed
		var unsupported workflowfile.UnsupportedVersion
		if errors.As(err, &unsupported) {
			kind = workflowstore.FileSourceUnsupported
		}
		return sourceError(kind, workflowfile.DecodeError{Path: resolved, Cause: err})
	}
	f.Source.Outcome, f.Source.Revision = workflowstore.FileSourceRead, &f.Document.Revision
	return f, nil
}

func workflowFileIOOutcome(err error) workflowstore.FileSourceOutcome {
	if errors.Is(err, fs.ErrNotExist) {
		return workflowstore.FileSourceMissing
	}
	return workflowstore.FileSourceUnreadable
}

func (s *Service) WorkflowFileSourceStatus(ctx context.Context, path string, workspaceID *string) (workflowstore.FileSourceStatus, error) {
	f, err := s.readSelectedWorkflowFile(ctx, path, workspaceID)
	if err != nil || f.Document == nil {
		return f.Source, err
	}
	status, _, err := s.store.InspectWorkflowFileSource(ctx, f.applyRequest())
	return status, err
}

type WorkflowFileOpenResult struct {
	WorkflowFileSelection
	ValidationRoot    *string
	ValidationResults map[workflow.ValidationContext]workflow.ValidationResult
	CandidateError    error
}

func (s *Service) OpenWorkflowFile(ctx context.Context, path string, workspaceID *string, settings chatcontext.FixedRootWorkspaceResolver) (WorkflowFileOpenResult, error) {
	f, err := s.readSelectedWorkflowFile(ctx, path, workspaceID)
	result := WorkflowFileOpenResult{WorkflowFileSelection: f}
	if err != nil || f.Document == nil {
		return result, err
	}
	result.Source, result.ValidationRoot, err = s.store.InspectWorkflowFileSource(ctx, f.applyRequest())
	if err == nil && result.Source.Outcome == workflowstore.FileSourceIdentityConflict {
		result.ValidationRoot, err = s.metadata.WorkflowValidationRoot(ctx, f.Source.Path, f.WorkspaceID)
	}
	if err != nil {
		return result, err
	}
	roles, err := workflowFileRoleLoader(settings)(result.ValidationRoot)
	s.rememberWorkflowFile(ctx, f.Source.Path, f.Document.Name)
	if err != nil {
		result.CandidateError = err
		return result, nil
	}
	result.ValidationResults, result.CandidateError = workflowstore.EvaluateWorkflowFileDraft(
		f.Document.Definition, workflow.ValidationOptions{RoleResolver: roles}, result.ValidationRoot,
	)
	return result, nil
}
