package workflowstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"

	"core/server/metadata"
	"core/server/metadata/sqlitegen"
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
	Definition   workflowfile.Definition
	Path         string
	Hash         [sha256.Size]byte
	WorkspaceID  *string
	ReadRoles    func(*string) (workflow.RoleResolver, error)
	SavedEdit    *workflowfile.SavedEdit
	Confirmation *WorkflowGraphSaveImpact
}

type revisionDisposition struct{ outcome ApplyOutcome }

func (d revisionDisposition) Error() string { return string(d.outcome) }
func (f FileApplyRequest) revisionOutcome(source metadata.WorkflowSourceResolution) (ApplyOutcome, bool) {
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
		return s.publishFile(ctx, req, plan, f, first)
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

func (s *Store) prepareFileApply(ctx context.Context, f FileApplyRequest) (req WorkflowGraphSaveRequest, plan WorkflowGraphSavePlan, publication filePublication, err error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	d := f.Definition
	source, err := metadata.ResolveWorkflowSource(ctx, q, d.ID, f.Path, f.WorkspaceID, metadata.PrepareWorkflowSource)
	if err != nil {
		return
	}
	publication.newWorkflow = source.Applied == nil
	var record WorkflowRecord
	var current preparedWorkflowGraphSave
	var before workflow.Definition
	switch {
	case publication.newWorkflow:
		record = WorkflowRecord{ID: d.ID}
		err = nil
	default:
		record = workflowRecordFromGetWorkflow(*source.Applied)
		if status, done := f.revisionOutcome(source); done {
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
	// Settings resolution needs the same connection pool. Release the source
	// and graph snapshot before calling it, even with a single free connection.
	if err = tx.Commit(); err != nil {
		return
	}
	def, moves, err := resolveFileGraph(d, before, f.SavedEdit.PairsFor(f.Hash))
	if err != nil {
		plan = WorkflowGraphSavePlan{WorkflowID: d.ID, Version: record.Version, Record: record}
		var invalid WorkflowValidationError
		if errors.As(err, &invalid) {
			plan.rejectCandidate(invalid.Diagnostics)
		} else {
			plan.Blockers = []WorkflowGraphSaveBlocker{{Code: "validation_failed", CandidateError: err, Message: err.Error(), Count: 1}}
		}
		err = nil
		return
	}
	req = NewWorkflowGraphSaveRequest(def, record.Version)
	req.Metadata = &WorkflowGraphSaveMetadata{Name: d.Name, Description: d.Description, ExecutionTargetPolicy: &def.ExecutionTargetPolicy}
	if c := f.Confirmation; c != nil {
		req.Confirmed = true
		req.ExpectedRemovedNodeGroupCount = c.RemovedNodeGroupCount
		req.ExpectedRemovedNodeCount = c.RemovedNodeCount
		req.ExpectedRemovedTransitionGroupCount = c.RemovedTransitionGroupCount
		req.ExpectedRemovedEdgeCount = c.RemovedEdgeCount
		req.ExpectedNodeTaskReferenceCount = c.NodeTaskReferenceCount
		req.ExpectedEdgeTaskReferenceCount = c.EdgeTaskReferenceCount
	}
	var opts workflow.ValidationOptions
	if f.ReadRoles != nil {
		opts.RoleResolver, err = f.ReadRoles(source.ValidationRoot)
		if err != nil {
			return
		}
	}
	plan, err = s.planGraph(ctx, s.queries, req, record, current, opts, source.ValidationRoot)
	if err != nil {
		return
	}
	if !publication.newWorkflow && plan.GraphChanged {
		publication.references = &fileReferences{before: before, renames: moves}
	}
	if len(plan.Blockers) > 0 && publication.references != nil {
		var blockers []WorkflowGraphSaveBlocker
		blockers, err = s.fileImpact(ctx, s.queries, publication.references, plan.Definition, nil)
		plan.Blockers = append(plan.Blockers, blockers...)
	}
	return
}

type filePublication struct {
	newWorkflow bool
	references  *fileReferences
}

func (s *Store) publishFile(ctx context.Context, req WorkflowGraphSaveRequest, plan WorkflowGraphSavePlan, file FileApplyRequest, p filePublication) (WorkflowGraphSaveResult, error) {
	workflowID := req.WorkflowID
	if len(plan.Blockers) > 0 {
		return plan.workflowGraphSaveResult(false), nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := deferWorkflowGraphForeignKeys(ctx, tx); err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	q := s.queries.WithTx(tx)
	created := false
	if p.newWorkflow {
		m := plan.Metadata
		inserted, err := q.InsertWorkflow(ctx, sqlitegen.InsertWorkflowParams{ID: workflowID, Name: m.Name, Description: m.Description, Version: file.Definition.Revision, ExecutionTargetPolicy: string(m.ExecutionTargetPolicy.Mode), ExecutionTargetCustomRef: workflowCustomRefForQuery(m.ExecutionTargetPolicy.CustomRef), CreatedAtUnixMs: s.now().UnixMilli(), UpdatedAtUnixMs: s.now().UnixMilli()})
		if err != nil {
			return WorkflowGraphSaveResult{}, err
		}
		created = inserted == 1
	} else if err := lockWorkflow(ctx, q, workflowID); err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	source, err := metadata.ResolveWorkflowSource(ctx, q, workflowID, file.Path, file.WorkspaceID, metadata.PublishWorkflowSource)
	if err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	if !created {
		if status, done := file.revisionOutcome(source); done {
			return WorkflowGraphSaveResult{}, revisionDisposition{status}
		}
		current := source.Applied
		if current.Version != plan.Version {
			plan.Version = current.Version
			plan.Blockers = workflowGraphSaveVersionChangedBlockers(current.Version)
			return plan.workflowGraphSaveResult(false), nil
		}
	}
	if err := plan.recheckImpact(ctx, q, req); err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	var updates referenceUpdates
	if p.references != nil {
		fb, err := s.fileImpact(ctx, q, p.references, plan.Definition, &updates)
		if err != nil {
			return WorkflowGraphSaveResult{}, err
		}
		plan.Blockers = append(plan.Blockers, fb...)
	}
	if len(plan.Blockers) > 0 {
		return plan.workflowGraphSaveResult(false), nil
	}
	if err := updates.apply(ctx, q); err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	if err := plan.writeRows(ctx, q); err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	version := file.Definition.Revision
	if !created {
		if err := s.writeWorkflowRecord(ctx, q, plan, version); err != nil {
			return WorkflowGraphSaveResult{}, err
		}
	}
	var ws sql.NullString
	if source.Location.WorkspaceID != nil {
		ws = sql.NullString{String: *source.Location.WorkspaceID, Valid: true}
	}
	if err := q.PutWorkflowSource(ctx, sqlitegen.PutWorkflowSourceParams{WorkflowID: workflowID, WorkspaceID: ws, Path: source.Location.Path, AppliedHash: file.Hash[:]}); err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	return plan.saved(version), nil
}
