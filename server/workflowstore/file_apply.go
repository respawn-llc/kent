package workflowstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"

	"core/server/metadata"
	"core/server/workflow"
	"core/server/workflowfile"
)

type ApplyOutcome string

const (
	FileApplied        ApplyOutcome = "applied"
	FileAlreadyApplied ApplyOutcome = "already_applied"
	FileIneligible     ApplyOutcome = "ineligible"
	FileBlocked        ApplyOutcome = "blocked"
	FileSourceError    ApplyOutcome = "source_error"
)

type FileApplyResult struct {
	Outcome     ApplyOutcome
	SourceError error
	Graph       WorkflowGraphSaveResult
}
type FileApplyRequest struct {
	Definition                  workflowfile.Definition
	Path                        string
	Hash                        [sha256.Size]byte
	WorkspaceID, ValidationRoot *string
	Roles                       workflow.RoleResolver
	Renames                     workflowfile.Renames
	Confirmation                *WorkflowGraphSaveImpact
}

type revisionDisposition struct{ outcome ApplyOutcome }

func (d revisionDisposition) Error() string { return string(d.outcome) }
func (f FileApplyRequest) RevisionOutcome(source metadata.WorkflowSourceResolution) (ApplyOutcome, bool) {
	if source.Applied == nil || f.Definition.Revision > source.Applied.Version {
		return FileApplied, false
	}
	if f.Definition.Revision == source.Applied.Version && bytes.Equal(f.Hash[:], source.AppliedHash) {
		return FileAlreadyApplied, true
	}
	return FileIneligible, true
}

func (s *Store) ApplyWorkflowFile(ctx context.Context, f FileApplyRequest) (FileApplyResult, error) {
	g, err := s.RunWorkflowGraphSaveOperation(ctx, f.Definition.ID, func(ctx context.Context) (WorkflowGraphSaveResult, error) {
		req, plan, first, err := s.prepareFileApply(ctx, f)
		if err != nil {
			return WorkflowGraphSaveResult{}, err
		}
		return s.publishGraph(ctx, req, plan, &f, first)
	})
	var disposition revisionDisposition
	var conflict metadata.WorkflowSourceConflict
	switch {
	case errors.As(err, &disposition):
		return FileApplyResult{Outcome: disposition.outcome}, nil
	case errors.As(err, &conflict):
		return FileApplyResult{Outcome: FileSourceError, SourceError: err}, nil
	case err != nil:
		return FileApplyResult{}, err
	case !g.Saved:
		return FileApplyResult{Outcome: FileBlocked, Graph: g}, nil
	default:
		return FileApplyResult{Outcome: FileApplied, Graph: g}, nil
	}
}

func (s *Store) prepareFileApply(ctx context.Context, f FileApplyRequest) (req WorkflowGraphSaveRequest, plan WorkflowGraphSavePlan, first bool, err error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	d := f.Definition
	source, err := metadata.ResolveWorkflowSource(ctx, q, d.ID, f.Path, f.WorkspaceID)
	if err != nil {
		return
	}
	first = source.Applied == nil
	var record WorkflowRecord
	var current preparedWorkflowGraphSave
	var before workflow.Definition
	switch {
	case first:
		record = WorkflowRecord{ID: d.ID}
		err = nil
	default:
		record = workflowRecordFromGetWorkflow(*source.Applied)
		if status, done := f.RevisionOutcome(source); done {
			err = revisionDisposition{status}
			return
		}
		current, err = currentWorkflowGraphSavePrepared(ctx, q, d.ID)
		if err != nil {
			return
		}
		before, err = workflowDefinitionFromPreparedGraph(current, d.ID, record.Name, record.ExecutionTargetPolicy)
		if err != nil {
			return
		}
	}
	def, err := resolveFileGraph(d, before, f.Renames)
	if err != nil {
		plan.Blockers = []WorkflowGraphSaveBlocker{{Code: "validation_failed", Message: err.Error(), Count: 1}}
		err = nil
		return
	}
	req = NewWorkflowGraphSaveRequest(def, record.Version)
	req.Metadata = &WorkflowGraphSaveMetadata{Name: d.Name, Description: d.Description, ExecutionTargetPolicy: &def.ExecutionTargetPolicy}
	req.fileEdits = &fileReferences{before: before, renames: f.Renames}
	if c := f.Confirmation; c != nil {
		req.Confirmed = true
		req.ExpectedRemovedNodeGroupCount = c.RemovedNodeGroupCount
		req.ExpectedRemovedNodeCount = c.RemovedNodeCount
		req.ExpectedRemovedTransitionGroupCount = c.RemovedTransitionGroupCount
		req.ExpectedRemovedEdgeCount = c.RemovedEdgeCount
		req.ExpectedNodeTaskReferenceCount = c.NodeTaskReferenceCount
		req.ExpectedEdgeTaskReferenceCount = c.EdgeTaskReferenceCount
	}
	plan, err = s.planGraph(ctx, q, req, record, current, &f)
	if err == nil {
		err = tx.Commit()
	}
	return
}
