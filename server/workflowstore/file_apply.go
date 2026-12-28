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
)

type FileApplyResult struct {
	Outcome ApplyOutcome
	Source  *FileRevision
	Graph   WorkflowGraphSaveResult
	Link    *ProjectWorkflowLinkRecord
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

type RevisionState uint8

const (
	Unapplied RevisionState = iota
	UpdateAvailable
	RevisionMatches
	IneligibleRevision
)

// FileRevision records the comparison made against the applied graph.
// A nil comparison means the source lookup did not complete.
type FileRevision struct {
	Applied *int64
	State   RevisionState
}

func (f FileApplyRequest) CompareRevision(source metadata.WorkflowSourceResolution) *FileRevision {
	if source.Applied == nil {
		return &FileRevision{State: Unapplied}
	}
	state := IneligibleRevision
	if f.Definition.Revision > source.Applied.Version {
		state = UpdateAvailable
	} else if f.Definition.Revision == source.Applied.Version && bytes.Equal(f.Hash[:], source.AppliedHash) {
		state = RevisionMatches
	}
	return &FileRevision{Applied: &source.Applied.Version, State: state}
}

func (r FileRevision) checkApply() error {
	switch r.State {
	case RevisionMatches:
		return revisionDisposition{FileAlreadyApplied}
	case IneligibleRevision:
		return revisionDisposition{FileIneligible}
	}
	return nil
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
	var result FileApplyResult
	req, plan, first, err := s.prepareFileApply(ctx, f)
	if err == nil {
		result.Graph, err = s.publishFile(ctx, req, plan, f, &first)
	}
	result.Source = first.revision
	var disposition revisionDisposition
	switch {
	case errors.As(err, &disposition):
		result.Outcome = disposition.outcome
	case err != nil:
		return result, err
	case first.link != nil && !result.Graph.Saved:
		result.Outcome = FileAttached
	case !result.Graph.Saved:
		result.Outcome = FileBlocked
	default:
		result.Outcome = FileApplied
		result.Source = &FileRevision{Applied: &f.Definition.Revision, State: RevisionMatches}
	}
	result.Link = first.link
	return result, nil
}

func (s *Store) prepareFileApply(ctx context.Context, f FileApplyRequest) (req WorkflowGraphSaveRequest, plan workflowGraphSavePlan, publication filePublication, err error) {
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
	publication.revision = f.CompareRevision(source)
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
		if err = publication.revision.checkApply(); err != nil {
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
		plan.Blockers = []WorkflowGraphSaveBlocker{{Code: "validation_failed", CandidateError: err, Message: err.Error(), Count: 1}}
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
	revision    *FileRevision
	newWorkflow bool
	references  *fileReferences
	linkOnly    bool
	link        *ProjectWorkflowLinkRecord
}

func (s *Store) publishFile(ctx context.Context, req WorkflowGraphSaveRequest, plan workflowGraphSavePlan, file FileApplyRequest, p *filePublication) (WorkflowGraphSaveResult, error) {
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
		p.revision = file.CompareRevision(source)
		if p.linkOnly {
			if len(source.AppliedHash) == 0 {
				return WorkflowGraphSaveResult{}, sql.ErrNoRows
			}
			return WorkflowGraphSaveResult{}, commit()
		}
		if err := p.revision.checkApply(); err != nil {
			return WorkflowGraphSaveResult{}, err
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
