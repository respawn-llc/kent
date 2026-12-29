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
	"core/server/metadata"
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
	Source      *pb.FileSourceStatus
	id          *runtimeids.WorkflowID
	permissions *fs.FileMode
}

func (f WorkflowFileSelection) applyRequest() workflowstore.FileApplyRequest {
	req := workflowstore.FileApplyRequest{Path: f.Source.Path, WorkspaceID: f.WorkspaceID, Hash: sha256.Sum256(f.Base.AuthoredBytes)}
	if f.Document != nil {
		req.Definition = f.Document.Definition
	} else {
		req.Definition = workflowfile.Definition{ID: *f.id, Revision: *f.Source.Revision}
	}
	return req
}

func (s *Service) inspectWorkflowFile(ctx context.Context, f WorkflowFileSelection) (*string, error) {
	req := f.applyRequest()
	source, err := s.metadata.ResolveWorkflowSource(ctx, req.Definition.ID, req.Path, req.WorkspaceID)
	if err != nil {
		return nil, f.observeRevision(nil, err)
	}
	f.Source.Revision = &req.Definition.Revision
	return source.ValidationRoot, f.observeRevision(req.CompareRevision(source), nil)
}

var sourceConflicts = map[metadata.SourceConflictReason]pb.FileSourceStatus_Conflict{
	metadata.SourceUUIDChanged:     pb.FileSourceStatus_CONFLICT_CHANGED_UUID,
	metadata.SourceUUIDAtOtherPath: pb.FileSourceStatus_CONFLICT_UUID_AT_OTHER_PATH,
	metadata.SourceMultipleClaims:  pb.FileSourceStatus_CONFLICT_MULTIPLE_CLAIMS,
}

func (f WorkflowFileSelection) identityConflict(conflict metadata.WorkflowSourceConflict) {
	f.Source.Outcome = pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_IDENTITY_CONFLICT
	f.Source.Diagnostic, f.Source.Conflict = fileDiagnostic(conflict), new(sourceConflicts[conflict.Reason])
}

func (f WorkflowFileSelection) observeRevision(r *workflowstore.FileRevision, err error) error {
	if r != nil {
		f.Source.AppliedRevision = r.Applied
		if f.Source.Diagnostic == nil {
			f.Source.Outcome = revisionOutcomes[r.State]
		}
	}
	if conflict, ok := errors.AsType[metadata.WorkflowSourceConflict](err); ok {
		f.identityConflict(conflict)
		return nil
	}
	return err
}

var revisionOutcomes = map[workflowstore.RevisionState]pb.FileSourceOutcome{
	workflowstore.Unapplied:          pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_UNAPPLIED,
	workflowstore.UpdateAvailable:    pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_AVAILABLE,
	workflowstore.RevisionMatches:    pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_MATCHING,
	workflowstore.IneligibleRevision: pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_INELIGIBLE,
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

func (s *Service) readSelectedWorkflowFile(ctx context.Context, selection *pb.FileSelection, project *string, base *workflowfile.Document) (WorkflowFileSelection, error) {
	path, workspaceID, err := s.workflowFilePath(ctx, selection.Path, selection.WorkspaceId, project)
	if err != nil {
		return WorkflowFileSelection{}, err
	}
	return readWorkflowFileAt(path, workspaceID, base), nil
}

func readWorkflowFileAt(path string, workspaceID *string, candidate *workflowfile.Document) WorkflowFileSelection {
	return readWorkflowBytes(path, workspaceID).decode(candidate)
}

func readWorkflowBytes(path string, workspaceID *string) WorkflowFileSelection {
	f := WorkflowFileSelection{WorkspaceID: workspaceID, Source: &pb.FileSourceStatus{Path: path}}
	sourceError := func(err error) WorkflowFileSelection {
		kind := pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_UNREADABLE
		if errors.Is(err, fs.ErrNotExist) {
			kind = pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_MISSING
		}
		f.Source.Outcome, f.Source.Diagnostic = kind, fileDiagnostic(err)
		return f
	}
	resolved, err := resolveWorkflowFilePath(path, config.ResolveExistingPathRealPath)
	f.Source.Path = resolved
	if err != nil {
		return sourceError(err)
	}
	info, err := os.Stat(resolved)
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("expected a regular Workflow file at %q", resolved)
	}
	if err != nil {
		return sourceError(err)
	}
	f.permissions = new(info.Mode().Perm())
	data, err := os.ReadFile(resolved)
	if err != nil {
		return sourceError(err)
	}
	f.Base = &pb.FileDraftBase{AuthoredBytes: data}
	return f
}

func (f WorkflowFileSelection) decode(candidate *workflowfile.Document) WorkflowFileSelection {
	if f.Base == nil {
		return f
	}
	data := f.Base.AuthoredBytes
	var header workflowfile.Header
	var err error
	f.Document = candidate
	if !candidate.Matches(data) {
		f.Document, err = header.Decode(data)
	}
	if err != nil {
		f.id, f.Source.Revision = header.ID, header.Revision
		if header.Version == nil || header.Revision != nil && *header.Revision <= 0 {
			f.Source.Revision = nil
		}
		kind := pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_MALFORMED
		var unsupported workflowfile.UnsupportedVersion
		if errors.As(err, &unsupported) {
			kind = pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_UNSUPPORTED
		}
		f.Source.Outcome = kind
		f.Source.Diagnostic = fileDiagnostic(workflowfile.DecodeError{Path: f.Source.Path, Cause: err})
		return f
	}
	f.id, f.Source.Outcome, f.Source.Revision = &f.Document.ID, pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_READ, &f.Document.Revision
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

func (s *Service) WorkflowFileSourceStatus(ctx context.Context, selection *pb.FileTarget) (*pb.FileSourceStatus, error) {
	f, err := s.readFileTarget(ctx, selection)
	if err != nil || f.Source.Diagnostic != nil {
		return f.Source, err
	}
	_, err = s.inspectWorkflowFile(ctx, f)
	return f.Source, err
}

func (s *Service) readFileTarget(ctx context.Context, req *pb.FileTarget) (f WorkflowFileSelection, err error) {
	if selection := req.GetIsolated(); selection != nil {
		return s.readSelectedWorkflowFile(ctx, selection, nil, nil)
	}
	project := req.GetProject()
	link, err := s.store.GetProjectWorkflowLink(ctx, project.GetLinkId())
	if err != nil {
		return f, err
	}
	workspaceID, _, err := s.projectWorkflowWorkspace(ctx, link.ProjectID, project.WorkspaceId)
	if err != nil {
		return f, err
	}
	path, err := s.metadata.WorkflowSourcePath(ctx, link.WorkflowID)
	if err != nil {
		return f, err
	}
	f = readWorkflowFileAt(path, &workspaceID, nil)
	f.requireWorkflowID(link.WorkflowID)
	return f, nil
}

func (s *Service) OpenWorkflowFile(ctx context.Context, req *pb.FileTarget, settings chatcontext.FixedRootWorkspaceResolver) (*pb.FileOpenResponse, error) {
	f, err := s.readFileTarget(ctx, req)
	if err != nil {
		return nil, err
	}
	if req.GetIsolated() != nil {
		f.WorkspaceID = nil
	}
	result := &pb.FileOpenResponse{Selection: &pb.FileSelection{Path: f.Source.Path, WorkspaceId: f.WorkspaceID}, Source: f.Source}
	if f.Source.Diagnostic != nil {
		return result, nil
	}
	root, err := s.inspectWorkflowFile(ctx, f)
	if err == nil && f.Source.Outcome == pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_IDENTITY_CONFLICT {
		if req.GetProject() != nil {
			return result, nil
		}
		root, err = s.metadata.WorkflowValidationRoot(ctx, f.Source.Path, f.WorkspaceID)
	}
	if err != nil {
		return nil, err
	}
	result.ValidationRoot = root
	result.Edit = &pb.FileDraftEdit{Base: f.Base, Draft: fileDraft(f.Document.Definition)}
	roles, err := workflowFileRoleLoader(settings)(root)
	s.rememberWorkflowFile(ctx, f.Source.Path, f.Document.Name)
	if err != nil {
		result.CandidateDiagnostic = fileCandidateDiagnostic(err)
		return result, nil
	}
	definition, validations, diagnostic := workflowstore.EvaluateWorkflowFileDraft(
		f.Document.Definition, workflow.ValidationOptions{RoleResolver: roles}, root,
	)
	result.CandidateDiagnostic = fileCandidateDiagnostic(diagnostic)
	result.ValidationResults, err = fileValidation(definition, validations)
	return result, err
}
