package workflowsvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"math"

	"core/server/chatcontext"
	"core/server/workflow"
	"core/server/workflowfile"
	"core/server/workflowstore"
	"core/shared/fileinstall"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
)

type WorkflowFileSaveRequest struct {
	Path         string
	WorkspaceID  *string
	Base         WorkflowFileBase
	Definition   workflowfile.Definition
	Edits        workflowfile.Renames
	Overwrite    bool
	Confirmation *workflowstore.WorkflowGraphSaveImpact
}

const (
	FileSaved            = pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SAVED
	FileSavedNotApplied  = pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SAVED_NOT_APPLIED
	FileSaveConflict     = pb.FileSaveOutcome_FILE_SAVE_OUTCOME_CONFLICT
	FileSaveInvalidDraft = pb.FileSaveOutcome_FILE_SAVE_OUTCOME_INVALID_DRAFT
	FileSaveSourceError  = pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SOURCE_ERROR
)

type SavedWorkflowFile struct {
	Path     string
	ID       runtimeids.WorkflowID
	Revision int64
	Base     WorkflowFileBase
	Changed  bool
}

type WorkflowFileSaveResult struct {
	Outcome           pb.FileSaveOutcome
	Saved             *SavedWorkflowFile
	Apply             *workflowstore.FileApplyResult
	ApplyError        error
	Source            *workflowstore.FileSourceStatus
	ValidationResults map[workflow.ValidationContext]workflow.ValidationResult
	CandidateError    error
}

func (s *Service) SaveWorkflowFile(ctx context.Context, req WorkflowFileSaveRequest, settings chatcontext.FixedRootWorkspaceResolver) (WorkflowFileSaveResult, error) {
	return observeTaskOperation(ctx, s.currentNodeExecution, func(owned context.Context) (WorkflowFileSaveResult, error) {
		return s.saveWorkflowFile(owned, req, settings)
	})
}

func (s *Service) saveWorkflowFile(ctx context.Context, req WorkflowFileSaveRequest, settings chatcontext.FixedRootWorkspaceResolver) (WorkflowFileSaveResult, error) {
	live, err := s.readSelectedWorkflowFile(ctx, req.Path, req.WorkspaceID)
	if err != nil {
		return WorkflowFileSaveResult{}, err
	}
	result := WorkflowFileSaveResult{Source: &live.Source}
	if live.Document == nil {
		result.Outcome = FileSaveSourceError
		return result, nil
	}
	status, root, err := s.store.InspectWorkflowFileSource(ctx, live.applyRequest())
	if err != nil {
		return result, err
	}
	result.Source = &status
	if status.Outcome != workflowstore.FileSourceIdentityConflict {
		live.Source = status
		live.requireWorkflowID(req.Definition.ID)
		status = live.Source
	}
	if status.Outcome == workflowstore.FileSourceIdentityConflict {
		result.Outcome = FileSaveSourceError
		return result, nil
	}
	if !req.Overwrite && live.Base.Fingerprint != req.Base.Fingerprint {
		result.Outcome = FileSaveConflict
		return result, nil
	}

	draft, err := renderWorkflowFileDraft(req.Base, req.Definition, req.Edits)
	if err != nil {
		result.Outcome, result.CandidateError = FileSaveInvalidDraft, err
		return result, nil
	}
	canWrite, err := result.validateDraftForWrite(draft.definition, root, draft.evidence, settings)
	if err != nil {
		return result, err
	}
	if !canWrite {
		result.Outcome = FileSaveInvalidDraft
		return result, nil
	}
	revision := live.Document.Revision
	normalized, _, err := live.Document.Render(workflowfile.Renames{})
	if err != nil {
		return result, err
	}
	// Compare authored documents with the same header revision. The live
	// bytes are retained if only the YAML formatter would change them.
	data, _, err := draft.renderAt(live.Document.ID, revision)
	if err != nil {
		return result, err
	}
	changed := !bytes.Equal(data, normalized)
	var evidence *workflowfile.SavedEdit
	if changed {
		if status.AppliedRevision != nil {
			revision = max(revision, *status.AppliedRevision)
		}
		if revision == math.MaxInt64 {
			return result, errors.New("Workflow revision cannot be incremented")
		}
		revision++
		data, evidence, err = draft.renderAt(live.Document.ID, revision)
		if err != nil {
			return result, err
		}
		if _, err := (fileinstall.Options{Permissions: &live.permissions}).Write(status.Path, data, fileinstall.Replace, nil); err != nil {
			return result, err
		}
	} else {
		data = live.Base.Bytes
	}
	result.Saved = &SavedWorkflowFile{Path: status.Path, ID: live.Document.ID, Revision: revision, Changed: changed,
		Base: WorkflowFileBase{Bytes: data, Fingerprint: sha256.Sum256(data)}}
	applied, err := s.applyWorkflowFile(ctx, status.Path, live.WorkspaceID, settings, evidence, req.Confirmation)
	result.recordApply(applied, err)
	return result, nil
}

func (result *WorkflowFileSaveResult) validateDraftForWrite(definition workflowfile.Definition, root *string, evidence *workflowfile.SavedEdit, settings chatcontext.FixedRootWorkspaceResolver) (bool, error) {
	roles, err := workflowFileRoleLoader(settings)(root)
	if err != nil {
		return false, err
	}
	var canWrite bool
	result.ValidationResults, canWrite, result.CandidateError = workflowstore.ValidateWorkflowFileDraftForWrite(
		definition, workflow.ValidationOptions{RoleResolver: roles}, root, evidence,
	)
	return canWrite, nil
}

func (result *WorkflowFileSaveResult) recordApply(applied workflowstore.FileApplyResult, err error) {
	result.Outcome = FileSavedNotApplied
	result.Source, result.ApplyError = applied.Source, err
	if err != nil {
		return
	}
	result.Apply = &applied
	if applied.Outcome == workflowstore.FileApplied || applied.Outcome == workflowstore.FileAlreadyApplied {
		result.Outcome = FileSaved
	}
}

type renderedWorkflowFileDraft struct {
	base       workflowfile.Document
	edits      workflowfile.Renames
	definition workflowfile.Definition
	evidence   *workflowfile.SavedEdit
}

func renderWorkflowFileDraft(base WorkflowFileBase, definition workflowfile.Definition, edits workflowfile.Renames) (renderedWorkflowFileDraft, error) {
	if sha256.Sum256(base.Bytes) != base.Fingerprint {
		return renderedWorkflowFileDraft{}, errors.New("Workflow Draft base fingerprint does not match its bytes")
	}
	doc, err := workflowfile.Decode(base.Bytes)
	if err != nil {
		return renderedWorkflowFileDraft{}, err
	}
	if doc.ID != definition.ID {
		return renderedWorkflowFileDraft{}, errors.New("Workflow Draft UUID does not match its base")
	}
	definition.Revision = doc.Revision
	doc.Definition = definition
	raw, evidence, err := doc.RenderDraft(edits)
	if err != nil {
		return renderedWorkflowFileDraft{}, err
	}
	rendered, err := workflowfile.Decode(raw)
	if err != nil {
		return renderedWorkflowFileDraft{}, err
	}
	return renderedWorkflowFileDraft{base: *doc, edits: edits, definition: rendered.Definition, evidence: evidence}, nil
}

func (draft renderedWorkflowFileDraft) renderAt(id runtimeids.WorkflowID, revision int64) ([]byte, *workflowfile.SavedEdit, error) {
	draft.base.ID = id
	draft.base.Revision = revision
	return draft.base.Render(draft.edits)
}
