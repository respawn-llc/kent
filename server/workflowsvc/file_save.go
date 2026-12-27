package workflowsvc

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"

	"core/server/chatcontext"
	"core/server/workflow"
	"core/server/workflowstore"
	"core/shared/fileinstall"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
)

func (s *Service) SaveWorkflowFile(ctx context.Context, req *pb.FileSaveRequest, settings chatcontext.FixedRootWorkspaceResolver) (*pb.FileSaveResponse, error) {
	return observeTaskOperation(ctx, s.currentNodeExecution, func(owned context.Context) (*pb.FileSaveResponse, error) {
		draft, err := prepareFileEdit(req.Edit)
		if err != nil {
			return invalidFileDraft(err), nil
		}
		id := draft.base.ID
		return runWorkflowGraphMutation(owned, s, id, func(ctx context.Context) (result *pb.FileSaveResponse, err error) {
			err = s.store.WithWorkflowFileApply(ctx, id, func(apply workflowstore.FileApply) error {
				result, err = s.saveWorkflowFile(ctx, req, settings, draft, apply)
				return err
			})
			return result, err
		})
	})
}

func (s *Service) saveWorkflowFile(ctx context.Context, req *pb.FileSaveRequest, settings chatcontext.FixedRootWorkspaceResolver, draft fileEdit, apply workflowstore.FileApply) (*pb.FileSaveResponse, error) {
	live, err := s.readSelectedWorkflowFile(ctx, req.Selection, nil, draft.base)
	if err != nil {
		return nil, err
	}
	live.requireWorkflowID(draft.base.ID)
	result := &pb.FileSaveResponse{Source: live.Source, Outcome: pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SOURCE_ERROR}
	if live.id == nil || live.Source.Outcome == pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_IDENTITY_CONFLICT || live.Source.Outcome == pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_UNSUPPORTED {
		return result, nil
	}
	if !req.Overwrite && !bytes.Equal(live.Base.Fingerprint, req.Edit.Base.Fingerprint) {
		result.Outcome = pb.FileSaveOutcome_FILE_SAVE_OUTCOME_CONFLICT
		return result, nil
	}
	if live.Source.Revision == nil {
		return result, nil
	}
	status, root, err := s.inspectWorkflowFile(ctx, live)
	if err != nil {
		return result, err
	}
	result.Source = status
	if status.Outcome == pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_IDENTITY_CONFLICT {
		return result, nil
	}

	draft.next.Revision = max(*live.Source.Revision, status.GetAppliedRevision())
	if draft.next.Revision < math.MaxInt64 {
		draft.next.Revision++
	}
	data, doc, evidence, err := draft.base.Render(draft.next, draft.edits, live.Document)
	if err != nil {
		result.Outcome, result.CandidateDiagnostic = pb.FileSaveOutcome_FILE_SAVE_OUTCOME_INVALID_DRAFT, fileCandidateDiagnostic(err)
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
	result.CandidateDiagnostic = fileCandidateDiagnostic(diagnostic)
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
		blocked := errors.New("Workflow file installation blocked")
		published, err := options.Write(path, candidate.Base.AuthoredBytes, mode, func(stage string) error {
			if live == nil {
				// Staging already gives us a real name on the destination filesystem.
				dir, name := filepath.Split(stage)
				alias, err := os.Lstat(filepath.Join(dir, strings.ToUpper(name)))
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				if err != nil {
					return err
				}
				actual, err := os.Lstat(stage)
				if err != nil || !os.SameFile(alias, actual) {
					return err
				}
				err = s.metadata.CheckWorkflowSourceReservation(ctx, doc.ID, path)
				if err != nil && workflowstore.SetSourceConflict(result.Source, err) == nil {
					result.Outcome = pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SOURCE_ERROR
					return blocked
				}
				return err
			}
			current := readWorkflowFileAt(path, live.WorkspaceID, live.Document)
			if current.Source.Path != path || !bytes.Equal(current.Base.GetAuthoredBytes(), live.Base.AuthoredBytes) {
				result.Source, result.Outcome = current.Source, pb.FileSaveOutcome_FILE_SAVE_OUTCOME_CONFLICT
				return blocked
			}
			return nil
		})
		if !published && !errors.Is(err, blocked) {
			return err
		}
		if err != nil && err != blocked {
			slog.Warn("clean up Workflow file staging", "path", path, "error", err)
		}
		if !published {
			return nil
		}
	}
	result.Outcome = pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SAVED
	result.Saved = &pb.FileSaveResponse_Saved{Path: path, Draft: fileDraft(doc.Definition), Revision: doc.Revision, Changed: changed, Base: candidate.Base}
	if live == nil {
		s.rememberWorkflowFile(ctx, path, doc.Name)
	}
	if apply != nil || opts.project != nil {
		selected := readWorkflowFileAt(path, candidate.WorkspaceID, doc)
		selected.requireWorkflowID(doc.ID)
		applied, err := workflowFileApplyResponse(s.applySelectedWorkflowFile(ctx, selected, settings, opts, apply))
		result.Source, result.Apply = applied.Source, applied.Apply
		result.ApplyDiagnostic = fileDiagnostic(err)
		if outcome := result.Apply.GetOutcome(); err != nil || (outcome != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_APPLIED && outcome != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_ALREADY_APPLIED) {
			result.Outcome = pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SAVED_NOT_APPLIED
		}
	}
	return nil
}

func invalidFileDraft(err error) *pb.FileSaveResponse {
	return &pb.FileSaveResponse{Outcome: pb.FileSaveOutcome_FILE_SAVE_OUTCOME_INVALID_DRAFT, CandidateDiagnostic: fileCandidateDiagnostic(err)}
}
