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
	"core/shared/runtimeids"
)

type ApplyOutcome string

const (
	FileApplied        ApplyOutcome = "applied"
	FileAttached       ApplyOutcome = "attached"
	FileAlreadyApplied ApplyOutcome = "already_applied"
	FileIneligible     ApplyOutcome = "ineligible"
	FileBlocked        ApplyOutcome = "blocked"
	FileSourceError    ApplyOutcome = "source_error"
)

type FileApplyResult struct {
	Outcome ApplyOutcome
	Source  *FileSourceStatus
	Graph   WorkflowGraphSaveResult
	Link    *ProjectWorkflowLinkRecord
}

type FileSourceOutcome string

const (
	FileSourceRead             FileSourceOutcome = "read"
	FileSourceUnapplied        FileSourceOutcome = "unapplied"
	FileSourceMatching         FileSourceOutcome = "matching"
	FileSourceAvailable        FileSourceOutcome = "available"
	FileSourceIneligible       FileSourceOutcome = "ineligible"
	FileSourceMissing          FileSourceOutcome = "missing"
	FileSourceUnreadable       FileSourceOutcome = "unreadable"
	FileSourceMalformed        FileSourceOutcome = "malformed"
	FileSourceUnsupported      FileSourceOutcome = "unsupported"
	FileSourceIdentityConflict FileSourceOutcome = "identity_conflict"
)

type FileSourceStatus struct {
	Path            string
	Outcome         FileSourceOutcome
	Revision        *int64
	AppliedRevision *int64
	Diagnostic      error
}

type FileApplyRequest struct {
	Definition    workflowfile.Definition
	Path          string
	Hash          [sha256.Size]byte
	WorkspaceID   *string
	ReadRoles     func(*string) (workflow.RoleResolver, error)
	SavedEdit     *workflowfile.SavedEdit
	Confirmation  *WorkflowGraphSaveImpact
	AttachProject *string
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

func (f FileApplyRequest) readStatus() FileSourceStatus {
	return FileSourceStatus{Path: f.Path, Revision: &f.Definition.Revision, Outcome: FileSourceRead}
}

func (f FileApplyRequest) sourceStatus(source metadata.WorkflowSourceResolution) FileSourceStatus {
	status := f.readStatus()
	if source.Applied == nil {
		status.Outcome = FileSourceUnapplied
		return status
	}
	status.AppliedRevision = &source.Applied.Version
	switch outcome, _ := f.revisionOutcome(source); outcome {
	case FileApplied:
		status.Outcome = FileSourceAvailable
	case FileAlreadyApplied:
		status.Outcome = FileSourceMatching
	default:
		status.Outcome = FileSourceIneligible
	}
	return status
}

func (s *Store) InspectWorkflowFileSource(ctx context.Context, f FileApplyRequest) (FileSourceStatus, *string, error) {
	source, err := s.metadata.ResolveWorkflowSource(ctx, f.Definition.ID, f.Path, f.WorkspaceID)
	if err != nil {
		status, err := f.readStatus().withSourceConflict(err)
		return status, nil, err
	}
	return f.sourceStatus(source), source.ValidationRoot, nil
}

func (s FileSourceStatus) withSourceConflict(err error) (FileSourceStatus, error) {
	if _, ok := errors.AsType[metadata.WorkflowSourceConflict](err); ok {
		s.Outcome, s.Diagnostic = FileSourceIdentityConflict, err
		return s, nil
	}
	return s, err
}

type FileApply func(FileApplyRequest) (FileApplyResult, error)

// WithWorkflowFileApply holds the Workflow mutation lane across the live read,
// file write, and Apply. The supplied Apply uses that same admission.
func (s *Store) WithWorkflowFileApply(ctx context.Context, id runtimeids.WorkflowID, mutate func(FileApply) error) error {
	lease, err := s.graphSaves.Acquire(ctx, id)
	if err != nil {
		return err
	}
	defer lease.Release()
	return mutate(func(req FileApplyRequest) (FileApplyResult, error) {
		if req.Definition.ID != id {
			return FileApplyResult{}, errors.New("Workflow file identity differs from admitted mutation")
		}
		return s.applyWorkflowFile(ctx, req)
	})
}

func (s *Store) ApplyWorkflowFile(ctx context.Context, f FileApplyRequest) (result FileApplyResult, err error) {
	err = s.WithWorkflowFileApply(ctx, f.Definition.ID, func(apply FileApply) error {
		result, err = apply(f)
		return err
	})
	return result, err
}

func (s *Store) applyWorkflowFile(ctx context.Context, f FileApplyRequest) (FileApplyResult, error) {
	source := f.readStatus()
	result := FileApplyResult{Source: &source}
	req, plan, first, err := s.prepareFileApply(ctx, f, &source)
	if err == nil {
		result.Graph, err = s.publishFile(ctx, req, plan, f, &first, &source)
	}
	var disposition revisionDisposition
	switch {
	case errors.As(err, &disposition):
		result.Outcome = disposition.outcome
	case err != nil:
		source, err = source.withSourceConflict(err)
		if err == nil {
			result.Outcome = FileSourceError
		}
		return result, err
	case first.link != nil && !result.Graph.Saved:
		result.Outcome = FileAttached
	case !result.Graph.Saved:
		result.Outcome = FileBlocked
	default:
		result.Outcome = FileApplied
		source.Outcome, source.AppliedRevision = FileSourceMatching, source.Revision
	}
	result.Link = first.link
	return result, nil
}

func (s *Store) prepareFileApply(ctx context.Context, f FileApplyRequest, status *FileSourceStatus) (req WorkflowGraphSaveRequest, plan workflowGraphSavePlan, publication filePublication, err error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	d := f.Definition
	source, err := metadata.ResolveWorkflowSource(ctx, q, d.ID, f.Path, f.WorkspaceID, f.AttachProject, metadata.PrepareWorkflowSource)
	if err != nil {
		return
	}
	*status = f.sourceStatus(source)
	if f.AttachProject != nil && len(source.AppliedHash) != 0 {
		publication.linkOnly = true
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
		plan.Version, plan.Record = record.Version, record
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
	linkOnly    bool
	link        *ProjectWorkflowLinkRecord
}

func (s *Store) publishFile(ctx context.Context, req WorkflowGraphSaveRequest, plan workflowGraphSavePlan, file FileApplyRequest, p *filePublication, status *FileSourceStatus) (WorkflowGraphSaveResult, error) {
	workflowID := file.Definition.ID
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
	source, err := metadata.ResolveWorkflowSource(ctx, q, workflowID, file.Path, file.WorkspaceID, file.AttachProject, metadata.PublishWorkflowSource)
	if err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	commit := func() error {
		if file.AttachProject != nil {
			link, err := s.linkWorkflowInTx(ctx, q, s.now().UnixMilli(), *file.AttachProject, workflowID, WorkflowLinkDefaultIfProjectHasNone)
			if err != nil {
				return err
			}
			p.link = &link
		}
		return tx.Commit()
	}
	if !created {
		*status = file.sourceStatus(source)
		if p.linkOnly {
			if len(source.AppliedHash) == 0 {
				return WorkflowGraphSaveResult{}, sql.ErrNoRows
			}
			return WorkflowGraphSaveResult{}, commit()
		}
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
	if err := source.Location.Save(ctx, q, workflowID, file.Hash[:]); err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	if err := commit(); err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	return plan.saved(version), nil
}
