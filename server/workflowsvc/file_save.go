package workflowsvc

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"os"
	"path/filepath"

	"core/server/chatcontext"
	"core/server/workflow"
	"core/server/workflowfile"
	"core/server/workflowstore"
	"core/shared/fileinstall"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
)

func (s *Service) SaveWorkflowFile(ctx context.Context, req *pb.FileSaveRequest, settings chatcontext.FixedRootWorkspaceResolver) (*pb.FileSaveResponse, error) {
	return observeTaskOperation(ctx, s.currentNodeExecution, func(owned context.Context) (*pb.FileSaveResponse, error) {
		id, draft, err := prepareFileEdit(req.Edit)
		if err != nil {
			return invalidFileDraft(err), nil
		}
		return runWorkflowGraphMutation(owned, s, id, func(ctx context.Context) (result *pb.FileSaveResponse, err error) {
			err = s.store.WithWorkflowFileApply(ctx, id, func(apply workflowstore.FileApply) error {
				result, err = s.saveWorkflowFile(ctx, req, settings, id, draft, apply)
				return err
			})
			return result, err
		})
	})
}

func (s *Service) saveWorkflowFile(ctx context.Context, req *pb.FileSaveRequest, settings chatcontext.FixedRootWorkspaceResolver, id runtimeids.WorkflowID, draft workflowfile.Prepared, apply workflowstore.FileApply) (*pb.FileSaveResponse, error) {
	live, err := s.readSelectedWorkflowFile(ctx, req.Selection.Path, req.Selection.WorkspaceId)
	if err != nil {
		return nil, err
	}
	live.requireWorkflowID(id)
	result := &pb.FileSaveResponse{Source: workflowFileSource(&live.Source), Outcome: pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SOURCE_ERROR}
	if live.id == nil || live.Source.Outcome == workflowstore.FileSourceIdentityConflict || live.Source.Outcome == workflowstore.FileSourceUnsupported {
		return result, nil
	}
	if !req.Overwrite && !bytes.Equal(live.Base.Fingerprint, req.Edit.Base.Fingerprint) {
		result.Outcome = pb.FileSaveOutcome_FILE_SAVE_OUTCOME_CONFLICT
		return result, nil
	}
	if live.Source.Revision == nil {
		return result, nil
	}
	revision := *live.Source.Revision
	status, root, err := s.inspectWorkflowFile(ctx, live)
	if err != nil {
		return result, err
	}
	result.Source = workflowFileSource(&status)
	if status.Outcome == workflowstore.FileSourceIdentityConflict {
		return result, nil
	}

	next := revision
	if status.AppliedRevision != nil {
		next = max(next, *status.AppliedRevision)
	}
	if next < math.MaxInt64 {
		next++
	}
	data, doc, evidence, err := draft(id, next, live.Document)
	if err != nil {
		result.Outcome, result.CandidateDiagnostic = pb.FileSaveOutcome_FILE_SAVE_OUTCOME_INVALID_DRAFT, fileDiagnostic(err)
		return result, nil
	}
	opts := workflowFileApplyOptions{confirmation: workflowFileConfirmation(req.Confirmation), saved: evidence}
	candidate := WorkflowFileSelection{WorkspaceID: live.WorkspaceID, Document: doc, Base: fileBase(data), Source: status}
	return result, s.saveFileCandidate(ctx, result, candidate, root, settings, &live, opts, apply)
}

func (s *Service) saveFileCandidate(ctx context.Context, result *pb.FileSaveResponse, candidate WorkflowFileSelection, root *string, settings chatcontext.FixedRootWorkspaceResolver, live *WorkflowFileSelection, opts workflowFileApplyOptions, apply workflowstore.FileApply) error {
	roles, err := workflowFileRoleLoader(settings)(root)
	if err != nil {
		return err
	}
	graph, validations, canWrite, diagnostic := workflowstore.ValidateWorkflowFileDraftForWrite(
		candidate.Document.Definition, workflow.ValidationOptions{RoleResolver: roles}, root, opts.saved,
	)
	result.CandidateDiagnostic = fileDiagnostic(diagnostic)
	result.ValidationResults, err = fileValidation(graph, validations)
	if err != nil {
		return err
	}
	if !canWrite {
		result.Outcome = pb.FileSaveOutcome_FILE_SAVE_OUTCOME_INVALID_DRAFT
		return nil
	}
	path, doc := candidate.Source.Path, candidate.Document
	changed := live == nil || !doc.Matches(live.Base.AuthoredBytes)
	if changed {
		mode, options := fileinstall.Create, fileinstall.Options{}
		if live != nil {
			if max(result.Source.GetRevision(), result.Source.GetAppliedRevision()) == math.MaxInt64 {
				return errors.New("Workflow revision cannot be incremented")
			}
			mode, options.Permissions = fileinstall.Replace, live.permissions
		} else if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		stale := errors.New("Workflow file changed during Save")
		published, err := options.Write(path, candidate.Base.AuthoredBytes, mode, func(string) error {
			if live != nil {
				current := readWorkflowFileAt(path, live.WorkspaceID, live.Document)
				if current.Source.Path != path || !bytes.Equal(current.Base.GetAuthoredBytes(), live.Base.AuthoredBytes) {
					result.Source, result.Outcome = workflowFileSource(&current.Source), pb.FileSaveOutcome_FILE_SAVE_OUTCOME_CONFLICT
					return stale
				}
			}
			return nil
		})
		if !published && !errors.Is(err, stale) {
			return err
		}
		if err != nil && err != stale {
			slog.Warn("clean up Workflow file staging", "path", path, "error", err)
		}
		if !published {
			return nil
		}
	}
	result.Outcome = pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SAVED
	result.Saved = &pb.FileSaveResponse_Saved{Path: path, WorkflowId: doc.ID.String(), Revision: doc.Revision, Changed: changed, Base: candidate.Base}
	if live == nil {
		s.rememberWorkflowFile(ctx, path, doc.Name)
	}
	if apply != nil || opts.project != nil {
		selected := readWorkflowFileAt(path, candidate.WorkspaceID, doc)
		selected.requireWorkflowID(doc.ID)
		applied, err := s.applySelectedWorkflowFile(ctx, selected, settings, opts, apply)
		result.Source = workflowFileSource(applied.Source)
		if err == nil {
			result.Apply, err = fileApplyResult(applied)
		}
		result.ApplyDiagnostic = fileDiagnostic(err)
		if err != nil || (applied.Outcome != workflowstore.FileApplied && applied.Outcome != workflowstore.FileAlreadyApplied) {
			result.Outcome = pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SAVED_NOT_APPLIED
		}
	}
	return nil
}

func invalidFileDraft(err error) *pb.FileSaveResponse {
	return &pb.FileSaveResponse{Outcome: pb.FileSaveOutcome_FILE_SAVE_OUTCOME_INVALID_DRAFT, CandidateDiagnostic: fileDiagnostic(err)}
}

func prepareFileEdit(edit *pb.FileDraftEdit) (id runtimeids.WorkflowID, prepared workflowfile.Prepared, err error) {
	definition, edits, err := fileEdit(edit)
	if err != nil {
		return id, nil, err
	}
	id = definition.ID
	base := edit.GetBase()
	if !bytes.Equal(fileBase(base.GetAuthoredBytes()).Fingerprint, base.GetFingerprint()) {
		return id, nil, errors.New("Workflow Draft base fingerprint does not match its bytes")
	}
	doc, err := workflowfile.Decode(base.GetAuthoredBytes())
	if err != nil {
		return id, nil, err
	}
	if doc.ID != definition.ID {
		return id, nil, errors.New("Workflow Draft UUID does not match its base")
	}
	prepared, err = doc.Prepare(definition, edits)
	return id, prepared, err
}
