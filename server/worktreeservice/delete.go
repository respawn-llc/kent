package worktree

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"

	"core/server/metadata"
	"core/server/operation"
	"core/shared/config"
	"core/shared/protoapi"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/worktreecontract"
)

func (s *Service) DeleteWorktree(ctx context.Context, req *worktreepb.DeleteRequest) (*worktreepb.DeleteSuccess, error) {
	return operation.Run(ctx, s.operations, func(scope operation.OperationScope) (*worktreepb.DeleteSuccess, error) {
		return s.deleteWorktree(scope.Context(), req)
	})
}

func (s *Service) deleteWorktree(ctx context.Context, req *worktreepb.DeleteRequest) (*worktreepb.DeleteSuccess, error) {
	release, management, err := s.beginManagementMutation(ctx, req.Scope)
	if err != nil {
		return nil, err
	}
	defer release()
	workspaceCtx := management.binding
	resolution, err := s.resolveWorktreeSelector(ctx, workspaceCtx, req.Selector)
	if err != nil {
		return nil, err
	}
	entry := resolution.match.entry
	if _, err := deletionSelector(entry); err != nil {
		return nil, err
	}
	var record *metadata.WorktreeRecord
	if id := topologyWorktreeID(entry); id != nil {
		stored, err := s.metadata.GetWorktreeRecordByID(ctx, *id)
		if err != nil {
			return nil, err
		}
		record = &stored
	}
	target, err := deletionTarget(entry, record)
	if err != nil {
		return nil, err
	}
	retainRecord, err := s.retainManagedTaskWorktreeRecord(ctx, record)
	if err != nil {
		return nil, err
	}
	if err := s.checkDeleteTargetActivity(ctx, record, target.root(), s.authority.HasBlockingWorktreeDeleteActivity); err != nil {
		return nil, err
	}
	if err := s.ensureDeleteFolderRemovalAuthorized(ctx, entry, req.ForceFolderRemoval); err != nil {
		return nil, err
	}
	retargeted, err := s.removeWorktree(ctx, workspaceCtx, target, req.ForceFolderRemoval)
	if err != nil {
		return nil, err
	}
	leftoverRoot := missingLeftoverRoot(entry)
	if record != nil && !retainRecord {
		if err := s.metadata.DeleteWorktreeRecordByID(ctx, record.ID); err != nil {
			return nil, deletionProgressError(retargeted, err)
		}
	}
	cleanup := s.cleanupDeletedBranch(ctx, workspaceCtx.CanonicalRoot, target, req.BranchCleanupPolicy)
	return &worktreepb.DeleteSuccess{Cleanup: cleanup, LeftoverRoot: leftoverRoot}, nil
}

func deletionProgressError(retargeted uint64, err error) error {
	if err == nil || retargeted == 0 {
		return err
	}
	return &worktreecontract.DeletePartialError{RetargetedSessions: retargeted, Cause: err}
}

func (s *Service) ensureDeleteFolderRemovalAuthorized(
	ctx context.Context,
	entry *worktreepb.TopologyEntry,
	forceFolderRemoval bool,
) error {
	dirtyState, err := s.evaluateDeleteCleanliness(ctx, entry)
	if err != nil {
		return err
	}
	if dirtyState.Kind != worktreepb.DirtyStateKind_DIRTY_STATE_CLEAN && !forceFolderRemoval {
		return worktreecontract.NewDeletePreconditionError(dirtyState)
	}
	return nil
}

type worktreeDeletion struct {
	record *metadata.WorktreeRecord
	live   *GitWorktree
}

func (target worktreeDeletion) root() string {
	if target.record != nil {
		return target.record.CanonicalRoot
	}
	return target.live.Root
}

func deletionTarget(entry *worktreepb.TopologyEntry, record *metadata.WorktreeRecord) (worktreeDeletion, error) {
	target := worktreeDeletion{record: record}
	var facts *worktreepb.GitFacts
	switch {
	case entry.GetRegistered() != nil:
		facts = entry.GetRegistered().GetGit()
	case entry.GetExternal() != nil:
		facts = entry.GetExternal().GetGit()
	case entry.GetMissing() != nil:
		return target, nil
	default:
		return target, errors.New("worktree topology variant is invalid")
	}
	live, err := gitWorktreeFromFacts(facts)
	if err != nil {
		return target, err
	}
	target.live = &live
	return target, nil
}

func (s *Service) removeWorktree(ctx context.Context, workspace metadata.Binding, target worktreeDeletion, force bool) (moved uint64, err error) {
	defer func() { err = deletionProgressError(moved, err) }()
	if target.record != nil {
		moved, err = s.retargetDeleteSessions(ctx, workspace, *target.record)
		if err != nil {
			return moved, err
		}
	}
	if err := s.checkDeleteBackgroundProcesses(target.root()); err != nil {
		return moved, err
	}
	if target.live != nil {
		return moved, s.git.Remove(ctx, workspace.CanonicalRoot, target.root(), force)
	}
	return moved, nil
}

func (s *Service) retainManagedTaskWorktreeRecord(ctx context.Context, record *metadata.WorktreeRecord) (bool, error) {
	if record == nil {
		return false, nil
	}
	taskManagers, err := s.metadata.Queries().CountInProgressTasksByManagedWorktree(ctx, sql.NullString{
		String: strings.TrimSpace(record.ID),
		Valid:  strings.TrimSpace(record.ID) != "",
	})
	if err != nil {
		return false, err
	}
	return taskManagers > 0, nil
}

func (s *Service) checkDeleteTargetActivity(
	ctx context.Context,
	record *metadata.WorktreeRecord,
	worktreeRoot string,
	hasBlockingActivity func(context.Context, string) (bool, error),
) error {
	if hasBlockingActivity == nil {
		return errors.New("delete Runtime activity check is required")
	}
	if strings.TrimSpace(worktreeRoot) == "" {
		return errors.New("delete target root is required")
	}
	if err := s.checkDeleteBackgroundProcesses(worktreeRoot); err != nil {
		return err
	}
	if record != nil {
		const blockerLimit = 50
		activeBlockers := &worktreepb.ActiveSessionBlockers{}
		var cursor *metadata.WorktreeSessionCursor
		for {
			page, err := s.metadata.ListSessionsTargetingWorktreePage(ctx, record.ID, cursor)
			if err != nil {
				return err
			}
			for _, target := range page.Sessions {
				active, err := hasBlockingActivity(ctx, target.SessionID)
				if err != nil {
					return err
				}
				if !active {
					continue
				}
				if len(activeBlockers.Sessions) == blockerLimit {
					activeBlockers.HasMore = true
					return &worktreecontract.BlockedError{Details: &worktreepb.BlockedDetails{ActiveSessions: activeBlockers}}
				}
				activeBlockers.Sessions = append(activeBlockers.Sessions, &worktreepb.BlockingSession{
					SessionId: target.SessionID, ShortId: protoapi.SessionShortIDToProto(target.ShortID), Name: target.SessionName,
				})
			}
			if page.Next == nil {
				break
			}
			cursor = page.Next
		}
		if len(activeBlockers.Sessions) > 0 {
			return &worktreecontract.BlockedError{Details: &worktreepb.BlockedDetails{
				ActiveSessions: activeBlockers,
			}}
		}
	}
	return nil
}

func (s *Service) checkDeleteBackgroundProcesses(worktreeRoot string) error {
	if s.processes == nil {
		return nil
	}
	canonicalTarget, err := config.CanonicalWorkspaceRoot(worktreeRoot)
	if err != nil {
		return errors.Join(worktreecontract.ErrWorktreeBlocked, err)
	}
	var blockers []*worktreepb.BlockingShell
	for _, entry := range s.processes.RunningProcesses() {
		candidate, err := config.CanonicalWorkspaceRoot(entry.Workdir)
		if err == nil && sameOrDescendantPath(canonicalTarget, candidate) {
			blockers = append(blockers, &worktreepb.BlockingShell{Id: entry.ID, Command: entry.Command})
		}
	}
	if len(blockers) > 0 {
		return &worktreecontract.BlockedError{Details: &worktreepb.BlockedDetails{RunningShells: blockers}}
	}
	return nil
}

func missingLeftoverRoot(entry *worktreepb.TopologyEntry) *string {
	if entry.GetMissing() == nil {
		return nil
	}
	root := strings.TrimSpace(entry.GetMissing().GetKent().GetCanonicalRoot())
	if _, err := os.Stat(root); err != nil {
		return nil
	}
	return &root
}

func (s *Service) cleanupDeletedBranch(
	ctx context.Context,
	workspaceRoot string,
	target worktreeDeletion,
	policy worktreepb.BranchCleanupMode,
) *worktreepb.BranchCleanupOutcome {
	record, live := target.record, target.live
	var gitEntry GitWorktree
	if live != nil {
		gitEntry = *live
	} else {
		var err error
		gitEntry, err = worktreeGitMetadataFromRecord(*record)
		if err != nil {
			return &worktreepb.BranchCleanupOutcome{Kind: worktreepb.BranchCleanupOutcomeKind_WORKTREE_BRANCH_CLEANUP_OUTCOME_NOT_APPLICABLE}
		}
	}
	branchName, named := worktreeNamedBranch(gitEntry)
	if !named {
		return &worktreepb.BranchCleanupOutcome{
			Kind: worktreepb.BranchCleanupOutcomeKind_WORKTREE_BRANCH_CLEANUP_OUTCOME_NOT_APPLICABLE,
		}
	}
	switch policy {
	case worktreepb.BranchCleanupMode_WORKTREE_BRANCH_CLEANUP_MODE_RETAIN:
		return &worktreepb.BranchCleanupOutcome{
			Kind: worktreepb.BranchCleanupOutcomeKind_WORKTREE_BRANCH_CLEANUP_OUTCOME_NOT_REQUESTED,
		}
	case worktreepb.BranchCleanupMode_WORKTREE_BRANCH_CLEANUP_MODE_AUTO_IF_KENT_CREATED:
		if record == nil {
			diagnostic := "Kent cannot prove this worktree created the branch"
			return &worktreepb.BranchCleanupOutcome{
				Kind:       worktreepb.BranchCleanupOutcomeKind_WORKTREE_BRANCH_CLEANUP_OUTCOME_RETAINED,
				BranchName: &branchName,
				Diagnostic: &diagnostic,
			}
		}
		createdBranch, proven, err := kentCreatedBranchForCleanup(*record, live)
		if err != nil {
			diagnostic := err.Error()
			return &worktreepb.BranchCleanupOutcome{
				Kind:       worktreepb.BranchCleanupOutcomeKind_WORKTREE_BRANCH_CLEANUP_OUTCOME_RETAINED,
				BranchName: &branchName,
				Diagnostic: &diagnostic,
			}
		}
		if !proven {
			diagnostic := "Kent cannot prove this worktree created the branch"
			return &worktreepb.BranchCleanupOutcome{
				Kind:       worktreepb.BranchCleanupOutcomeKind_WORKTREE_BRANCH_CLEANUP_OUTCOME_RETAINED,
				BranchName: &branchName,
				Diagnostic: &diagnostic,
			}
		}
		branchName = createdBranch
	case worktreepb.BranchCleanupMode_WORKTREE_BRANCH_CLEANUP_MODE_DELETE_SAFE:
	case worktreepb.BranchCleanupMode_WORKTREE_BRANCH_CLEANUP_MODE_DELETE_FORCE:
	default:
		panic(fmt.Sprintf("invalid branch cleanup policy %q", policy))
	}
	force := policy == worktreepb.BranchCleanupMode_WORKTREE_BRANCH_CLEANUP_MODE_DELETE_FORCE
	if err := s.git.deleteBranch(ctx, workspaceRoot, branchName, force); err != nil {
		diagnostic := err.Error()
		return &worktreepb.BranchCleanupOutcome{
			Kind:       worktreepb.BranchCleanupOutcomeKind_WORKTREE_BRANCH_CLEANUP_OUTCOME_RETAINED,
			BranchName: &branchName,
			Diagnostic: &diagnostic,
		}
	}
	return &worktreepb.BranchCleanupOutcome{
		Kind:       worktreepb.BranchCleanupOutcomeKind_WORKTREE_BRANCH_CLEANUP_OUTCOME_DELETED,
		BranchName: &branchName,
	}
}
