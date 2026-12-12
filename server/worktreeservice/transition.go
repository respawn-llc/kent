package worktree

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"core/server/metadata"
	"core/server/operation"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/shared/clientui"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeinput"
	"core/shared/worktreecontract"

	"github.com/google/uuid"
)

type worktreeTransitionRequest struct {
	operationID clientui.WorktreeTransitionID
	sessionID   string
	kind        clientui.WorktreeTransitionKind
	selector    string
	workspace   sessionWorkspaceContext
}

type transitionAuthority = sessionruntime.WorktreeTransitionAuthority
type transitionTargetSync = sessionruntime.WorktreeTransitionTargetSync

func (s *Service) EnterWorktree(ctx context.Context, req *worktreepb.EnterRequest) (*worktreepb.ScheduledAcknowledgement, error) {
	type reply struct {
		ack *worktreepb.ScheduledAcknowledgement
		err error
	}
	result := make(chan reply, 1)
	_, err := s.operations.Start(ctx, func(scope operation.OperationScope) error {
		scheduled := false
		ack, runErr := s.enterWorktree(scope, req, func(ack *worktreepb.ScheduledAcknowledgement) {
			scheduled = true
			result <- reply{ack: ack}
		})
		if !scheduled {
			result <- reply{ack: ack, err: runErr}
		}
		return runErr
	})
	if err != nil {
		return nil, err
	}
	select {
	case outcome := <-result:
		return outcome.ack, outcome.err
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func (s *Service) enterWorktree(scope operation.OperationScope, req *worktreepb.EnterRequest, scheduled func(*worktreepb.ScheduledAcknowledgement)) (*worktreepb.ScheduledAcknowledgement, error) {
	ctx := scope.Context()
	id, err := s.metadata.ResolveSessionTarget(ctx, req.SessionId)
	if err != nil {
		return nil, err
	}
	operationID, err := clientui.WorktreeTransitionIDFromProto(req.OperationId)
	if err != nil {
		return nil, err
	}
	request := worktreeTransitionRequest{
		operationID: operationID,
		sessionID:   id.String(),
		kind:        clientui.WorktreeTransitionEnter,
		selector:    runtimeinput.NormalizePendingWorkArgument(req.Selector),
	}
	request.workspace, err = s.transitionWorkspaceContext(ctx, request.sessionID, req.TargetWorkspace)
	if err != nil {
		return nil, err
	}
	currentTarget, err := s.metadata.ResolveSessionExecutionTarget(ctx, request.sessionID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(currentTarget.GetWorkspaceId()) != request.workspace.workspaceID {
		return s.enterWorktreeAcrossWorkspace(scope, request, req.Origin, scheduled)
	}
	selector := request.selector
	return s.runWorktreeTransition(ctx, request, runtimeinput.PendingWorkWorktreeTransition{
		Transition: runtimeinput.PendingWorkWorktreeTransitionEnter,
		Selector:   &selector,
	}, func(runCtx context.Context, authority transitionAuthority, sync transitionTargetSync) error {
		return s.executeEnterWorktree(runCtx, request.sessionID, request.selector, authority, sync)
	})
}

func (s *Service) transitionWorkspaceContext(
	ctx context.Context,
	sessionID string,
	target *worktreepb.TransitionWorkspace,
) (sessionWorkspaceContext, error) {
	binding, err := s.metadata.LookupWorkspaceBindingByID(ctx, strings.TrimSpace(target.WorkspaceId))
	if err != nil {
		return sessionWorkspaceContext{}, err
	}
	if binding.CanonicalRoot != strings.TrimSpace(target.WorkspaceRoot) {
		return sessionWorkspaceContext{}, errors.New("target workspace identity does not match the registered workspace")
	}
	return sessionWorkspaceContext{
		projectID:     binding.ProjectID,
		workspaceID:   binding.WorkspaceID,
		workspaceRoot: binding.CanonicalRoot,
		sessionID:     strings.TrimSpace(sessionID),
	}, nil
}

func (s *Service) enterWorktreeAcrossWorkspace(
	scope operation.OperationScope,
	request worktreeTransitionRequest,
	origin *worktreepb.TransitionRuntimeStepOrigin,
	scheduled func(*worktreepb.ScheduledAcknowledgement),
) (*worktreepb.ScheduledAcknowledgement, error) {
	if s.sessionRetargeter == nil {
		return nil, errors.New("session workspace retargeter is required")
	}
	resolve := func(resolveCtx context.Context) (metadata.SessionWorkspaceRetargetRequest, error) {
		return s.resolveCrossWorkspaceEnter(resolveCtx, request)
	}
	complete := func(runErr error) {
		if runErr != nil {
			runErr = worktreeTransitionFailure(runErr)
		}
		_ = s.publishWorktreeTransitionResult(request, runErr, nil)
	}
	var runtimeOrigin *sessionlaunchpb.RuntimeStepOrigin
	if origin != nil && origin.SessionId == request.sessionID {
		runtimeOrigin = &sessionlaunchpb.RuntimeStepOrigin{
			SessionId: origin.SessionId,
			StepId:    strings.TrimSpace(origin.StepId),
		}
	}
	if _, err := s.sessionRetargeter.RetargetWorkspace(
		scope,
		metadata.SessionWorkspaceRetargetRequest{
			SessionID: request.sessionID, WorkspaceRoot: request.workspace.workspaceRoot,
			ProjectID: &request.workspace.projectID,
		},
		runtimeOrigin,
		worktreecontract.OperationID(request.operationID),
		resolve,
		scheduled,
		complete,
	); err != nil {
		return nil, err
	}
	return &worktreepb.ScheduledAcknowledgement{OperationId: request.operationID.String()}, nil
}

func (s *Service) resolveCrossWorkspaceEnter(
	ctx context.Context,
	request worktreeTransitionRequest,
) (metadata.SessionWorkspaceRetargetRequest, error) {
	lease, err := s.acquireWorkspaceMutationLease(ctx, request.workspace.workspaceID)
	if err != nil {
		return metadata.SessionWorkspaceRetargetRequest{}, err
	}
	defer lease.Release()
	topology, err := s.projectTopology(ctx, request.workspace.workspaceID, request.workspace.workspaceRoot)
	if err != nil {
		return metadata.SessionWorkspaceRetargetRequest{}, err
	}
	entry, err := transitionDestination(topology, request.selector)
	if err != nil {
		return metadata.SessionWorkspaceRetargetRequest{}, err
	}
	next, err := s.enterTransitionWorktree(ctx, request.workspace, entry)
	if err != nil {
		return metadata.SessionWorkspaceRetargetRequest{}, err
	}
	previousTarget, err := s.metadata.ResolveSessionExecutionTarget(ctx, request.sessionID)
	if err != nil {
		return metadata.SessionWorkspaceRetargetRequest{}, err
	}
	if err := validatePresentExecutionTargetWorktreeID(previousTarget); err != nil {
		return metadata.SessionWorkspaceRetargetRequest{}, err
	}
	retargetRequest := metadata.SessionWorkspaceRetargetRequest{
		SessionID:     request.sessionID,
		WorkspaceRoot: request.workspace.workspaceRoot,
		ProjectID:     &request.workspace.projectID,
	}
	if next != nil {
		retargetRequest.TargetWorktreeID = &next.record.ID
		retargetRequest.WorktreeReminder = next.reminder(session.WorktreeReminderModeEnter, request.workspace.workspaceRoot, next.record.CanonicalRoot)
	}
	return retargetRequest, nil
}

func (s *Service) LeaveWorktree(ctx context.Context, req *worktreepb.LeaveRequest) (*worktreepb.ScheduledAcknowledgement, error) {
	return operation.Run(ctx, s.operations, func(scope operation.OperationScope) (*worktreepb.ScheduledAcknowledgement, error) {
		return s.leaveWorktree(scope.Context(), req)
	})
}

func (s *Service) leaveWorktree(ctx context.Context, req *worktreepb.LeaveRequest) (*worktreepb.ScheduledAcknowledgement, error) {
	id, err := s.metadata.ResolveSessionTarget(ctx, req.SessionId)
	if err != nil {
		return nil, err
	}
	operationID, err := clientui.WorktreeTransitionIDFromProto(req.OperationId)
	if err != nil {
		return nil, err
	}
	request := worktreeTransitionRequest{
		operationID: operationID,
		sessionID:   id.String(),
		kind:        clientui.WorktreeTransitionLeave,
	}
	return s.runWorktreeTransition(ctx, request, runtimeinput.PendingWorkWorktreeTransition{
		Transition: runtimeinput.PendingWorkWorktreeTransitionLeave,
	}, func(runCtx context.Context, authority transitionAuthority, sync transitionTargetSync) error {
		return s.executeLeaveWorktree(runCtx, request.sessionID, authority, sync)
	})
}

func (s *Service) runWorktreeTransition(
	ctx context.Context,
	request worktreeTransitionRequest,
	transition runtimeinput.PendingWorkWorktreeTransition,
	execute func(context.Context, transitionAuthority, transitionTargetSync) error,
) (*worktreepb.ScheduledAcknowledgement, error) {
	if s == nil || s.authority == nil || s.publisher == nil {
		return nil, errors.New("worktree transition runtime is required")
	}
	if execute == nil {
		return nil, errors.New("worktree transition executor is required")
	}
	return s.authority.RunWorktreeTransition(
		ctx,
		request.sessionID,
		request.operationID,
		transition,
		func(
			ctx context.Context,
			authority transitionAuthority,
			sync transitionTargetSync,
			syncFailure func(clientui.WorktreeTransitionOutcome) error,
		) error {
			runErr := execute(ctx, authority, func(
				syncCtx context.Context,
				target *worktreepb.SessionExecutionTarget,
				reminder *session.WorktreeReminderState,
			) error {
				if err := sync(syncCtx, target, reminder); err != nil {
					return err
				}
				if err := s.publisher.PublishSessionIdentity(request.sessionID); err != nil {
					return worktreeApplied(fmt.Errorf("publish session identity: %w", err))
				}
				return nil
			})
			if isWorktreeIndeterminate(runErr) {
				return runErr
			}
			return s.publishWorktreeTransitionResult(request, runErr, syncFailure)
		},
	)
}

func (s *Service) publishWorktreeTransitionResult(
	request worktreeTransitionRequest,
	runErr error,
	syncFailure func(clientui.WorktreeTransitionOutcome) error,
) error {
	outcome := clientui.WorktreeTransitionOutcome{
		OperationID: request.operationID,
		Transition:  request.kind,
		State:       clientui.WorktreeTransitionCompleted,
	}
	if runErr != nil && !isWorktreeApplied(runErr) {
		outcome.State = clientui.WorktreeTransitionFailed
		outcome.Failure = projectWorktreeTransitionFailure(runErr)
	}
	if isWorktreeUnapplied(runErr) && syncFailure != nil {
		if syncErr := syncFailure(outcome); syncErr != nil {
			runErr = errors.Join(runErr, syncErr)
		}
	}
	s.publisher.PublishWorktreeTransitionOutcome(request.sessionID, outcome)
	return runErr
}

func projectWorktreeTransitionFailure(err error) *clientui.WorktreeTransitionFailure {
	failure := &clientui.WorktreeTransitionFailure{Diagnostic: err.Error()}
	var selector *worktreecontract.SelectorError
	if errors.As(err, &selector) && selector.Details != nil {
		failure.SelectorError = selector.Details
	}
	return failure
}

func (s *Service) executeEnterWorktree(ctx context.Context, sessionID string, selector string, authority transitionAuthority, sync transitionTargetSync) error {
	release, workspaceCtx, err := s.beginWorkspaceMutation(ctx, sessionID)
	if err != nil {
		return worktreeTransitionFailure(err)
	}
	defer release()
	topology, err := s.projectTopology(ctx, workspaceCtx.workspaceID, workspaceCtx.workspaceRoot)
	if err != nil {
		return worktreeUnappliedTechnical(err)
	}
	entry, err := transitionDestination(topology, selector)
	if err != nil {
		return worktreeTransitionFailure(err)
	}
	apply := func(applyCtx context.Context, previousReminder *session.WorktreeReminderState) error {
		if topologyIsCurrent(entry, workspaceCtx.target) {
			return nil
		}
		previous, err := s.currentTransitionWorktree(applyCtx, topology, workspaceCtx.target)
		if err != nil {
			return worktreeTransitionFailure(err)
		}
		next, err := s.enterTransitionWorktree(applyCtx, workspaceCtx, entry)
		if err != nil {
			return worktreeTransitionFailure(err)
		}
		return s.switchSessionTarget(applyCtx, workspaceCtx, previous, next, previousReminder, sync)
	}
	return worktreeUnappliedTechnicalUnlessClassified(authority(apply))
}

func (s *Service) executeLeaveWorktree(ctx context.Context, sessionID string, authority transitionAuthority, sync transitionTargetSync) error {
	release, workspaceCtx, err := s.beginWorkspaceMutation(ctx, sessionID)
	if err != nil {
		return worktreeTransitionFailure(err)
	}
	defer release()
	if workspaceCtx.target.Worktree == nil {
		return nil
	}
	topology, err := s.projectTopology(ctx, workspaceCtx.workspaceID, workspaceCtx.workspaceRoot)
	if err != nil {
		return worktreeUnappliedTechnical(err)
	}
	previous, err := s.currentTransitionWorktree(ctx, topology, workspaceCtx.target)
	if err != nil {
		return worktreeTransitionFailure(err)
	}
	var main *worktreepb.MainWorkspaceFacts
	for _, entry := range topology {
		if main = entry.GetMainWorkspace(); main != nil {
			break
		}
	}
	if main == nil {
		return worktreeTransitionFailure(errors.New("main worktree not found"))
	}
	if _, err := gitWorktreeFromFacts(main.Git); err != nil {
		return worktreeTransitionFailure(err)
	}
	apply := func(applyCtx context.Context, previousReminder *session.WorktreeReminderState) error {
		return s.switchSessionTarget(applyCtx, workspaceCtx, previous, nil, previousReminder, sync)
	}
	return worktreeUnappliedTechnicalUnlessClassified(authority(apply))
}

func worktreeTransitionFailure(err error) error {
	var selector *worktreecontract.SelectorError
	if errors.As(err, &selector) ||
		errors.Is(err, worktreecontract.ErrWorktreeNotFound) ||
		errors.Is(err, worktreecontract.ErrWorktreeBlocked) ||
		errors.Is(err, session.ErrSessionNotFound) {
		return worktreeUnappliedUserCorrectable(err)
	}
	return worktreeUnappliedTechnical(err)
}

func transitionDestination(topology []*worktreepb.TopologyEntry, selector string) (*worktreepb.TopologyEntry, error) {
	match, err := resolveTopologySelector(topology, selector)
	if err != nil {
		return nil, err
	}
	if match.entry.GetMissing() != nil {
		return nil, worktreecontract.NewSelectorError(worktreepb.SelectorErrorKind_WORKTREE_SELECTOR_ERROR_KIND_UNAVAILABLE, selector, nil)
	}
	return match.entry, nil
}

func (s *Service) enterTransitionWorktree(ctx context.Context, workspaceCtx sessionWorkspaceContext, entry *worktreepb.TopologyEntry) (*syncedWorktree, error) {
	switch {
	case entry.GetRegistered() != nil:
		return s.registeredTransitionWorktree(ctx, entry)
	case entry.GetExternal() != nil:
		return s.adoptExternalWorktree(ctx, workspaceCtx.workspaceID, entry.GetExternal().GetGit())
	case entry.GetMainWorkspace() != nil:
		_, err := gitWorktreeFromFacts(entry.GetMainWorkspace().GetGit())
		return nil, err
	default:
		return nil, errors.New("worktree topology variant is invalid")
	}
}

func (s *Service) adoptExternalWorktree(ctx context.Context, workspaceID string, facts *worktreepb.GitFacts) (*syncedWorktree, error) {
	gitEntry, err := gitWorktreeFromFacts(facts)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	record := metadata.WorktreeRecord{
		ID:            uuid.NewString(),
		WorkspaceID:   strings.TrimSpace(workspaceID),
		CanonicalRoot: strings.TrimSpace(facts.CanonicalRoot),
		DisplayName:   filepath.Base(strings.TrimSpace(facts.CanonicalRoot)),
		Availability:  string(PathAvailability(facts.CanonicalRoot)),
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	record.GitMetadataJSON, err = marshalGitMetadata(gitEntry)
	if err != nil {
		return nil, err
	}
	if err := s.metadata.UpsertWorktreeRecord(ctx, record); err != nil {
		return nil, err
	}
	return &syncedWorktree{record: record, git: gitEntry}, nil
}

func (s *Service) currentTransitionWorktree(
	ctx context.Context,
	topology []*worktreepb.TopologyEntry,
	target *worktreepb.SessionExecutionTarget,
) (*syncedWorktree, error) {
	if target.Worktree == nil {
		return nil, nil
	}
	targetID := strings.TrimSpace(target.Worktree.Id)
	entry, found := topologyEntryByWorktreeID(topology, targetID)
	if !found {
		return nil, fmt.Errorf("current worktree %q is absent from projected topology: %w", targetID, worktreecontract.ErrWorktreeNotFound)
	}
	return s.registeredTransitionWorktree(ctx, entry)
}

func (s *Service) registeredTransitionWorktree(ctx context.Context, entry *worktreepb.TopologyEntry) (*syncedWorktree, error) {
	record, err := s.metadata.GetWorktreeRecordByID(ctx, topologyKentFacts(entry).GetWorktreeId())
	if err != nil {
		return nil, err
	}
	var gitEntry GitWorktree
	if entry.GetMissing() != nil {
		gitEntry, err = worktreeGitMetadataFromRecord(record)
	} else {
		gitEntry, err = gitWorktreeFromFacts(entry.GetRegistered().GetGit())
	}
	if err != nil {
		return nil, err
	}
	return &syncedWorktree{record: record, git: gitEntry}, nil
}

func gitWorktreeFromFacts(facts *worktreepb.GitFacts) (GitWorktree, error) {
	if facts == nil {
		return GitWorktree{}, errors.New("worktree Git facts are required")
	}
	branch, err := optionalLocalBranch(facts.BranchRef, facts.BranchName)
	if err != nil {
		return GitWorktree{}, err
	}
	entry := GitWorktree{
		Root:           strings.TrimSpace(facts.CanonicalRoot),
		HeadOID:        strings.TrimSpace(facts.HeadObject),
		Branch:         branch,
		Detached:       facts.Detached,
		Bare:           facts.Bare,
		LockedReason:   optionalString(facts.LockedReason),
		PrunableReason: optionalString(facts.PrunableReason),
		IsMainWorktree: facts.IsMainWorktree,
	}
	if err := entry.validateHead(); err != nil {
		return GitWorktree{}, err
	}
	return entry, nil
}

func optionalString(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}
