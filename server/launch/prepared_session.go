package launch

import (
	"context"
	"errors"
	"path/filepath"

	"core/server/sessionstore"
	"core/shared/clientui"
	"core/shared/config"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
)

type PreparedExecutionContext struct {
	ExecutionTarget      *worktreepb.SessionExecutionTarget
	ProjectID            string
	ManagedWorktreeRoots []string
}

type SessionPreparationRequest struct {
	Request              SessionRequest
	SessionID            runtimeids.SessionID
	ExecutionTarget      *worktreepb.SessionExecutionTarget
	ProjectID            string
	ManagedWorktreeRoots []string
}

type PreparedSession struct {
	Plan     SessionPlan
	Creation session.CreationPlan
}

func (p Planner) PrepareSession(ctx context.Context, request SessionPreparationRequest) (PreparedSession, error) {
	if err := validateInitialChatSessionRequest(request.Request); err != nil {
		return PreparedSession{}, err
	}
	origin, ok := request.Request.Intent.CreateOrigin()
	if !ok {
		return PreparedSession{}, errors.New("Session preparation requires a create intent")
	}
	// Workflow preparation uses headless role selection with Workflow prompts.
	creation, err := p.prepareCreation(ctx, origin, request.Request.Mode, request.SessionID, session.CreationRequest{
		InitialChat: request.Request.InitialChat,
	})
	if err != nil {
		return PreparedSession{}, err
	}
	plan, err := p.PlanPreparedSession(ctx, request.Request, creation.Snapshot().Meta, PreparedExecutionContext{
		ExecutionTarget:      request.ExecutionTarget,
		ProjectID:            request.ProjectID,
		ManagedWorktreeRoots: request.ManagedWorktreeRoots,
	})
	if err != nil {
		return PreparedSession{}, err
	}
	continuation := session.ContinuationContext{}
	if plan.Continuation != nil {
		continuation = *plan.Continuation
	}
	creation, err = creation.WithLaunchMetadata(plan.SessionName, continuation)
	if err != nil {
		return PreparedSession{}, err
	}
	return PreparedSession{Plan: plan, Creation: creation}, nil
}

// PlanPreparedSession resolves the same settings as ordinary launch against
// private target facts. Neither retained metadata nor artifacts are mutated.
func (p Planner) PlanPreparedSession(ctx context.Context, request SessionRequest, meta session.Meta, executionContext PreparedExecutionContext) (SessionPlan, error) {
	if id, present := request.Intent.SessionID(); present && id.String() != meta.SessionID {
		return SessionPlan{}, errors.New("Session preparation identity does not match")
	}
	if executionContext.ProjectID == "" {
		return SessionPlan{}, errors.New("Session Project identity is required")
	}
	return p.planSessionWithExecutionContext(ctx, request, meta, nil, &executionContext, session.SessionDescriptor{})
}

func (p Planner) ApplyPreparedRunPromptOverridesFromMeta(plan SessionPlan, meta session.Meta, overrides serverapi.RunPromptOverrides, prepared PreparedRunPromptOverrides, options RunPromptOverrideOptions) (SessionPlan, []string, error) {
	next, warnings, err := p.applyPreparedRunPromptOverrides(plan, meta, nil, overrides, prepared, options)
	if err != nil {
		return SessionPlan{}, nil, err
	}
	next, err = finalizeRunPromptOverrides(next, overrides, options)
	return next, warnings, err
}

func (p Planner) resolveSessionPlanExecutionContext(ctx context.Context, sessionID string, prepared *PreparedExecutionContext) (PreparedExecutionContext, error) {
	if prepared != nil {
		copy := *prepared
		copy.ExecutionTarget = clientui.NormalizeSessionExecutionTarget(prepared.ExecutionTarget)
		return copy, nil
	}
	target, err := p.resolvePlannedExecutionTarget(ctx, sessionID)
	if err != nil {
		return PreparedExecutionContext{}, err
	}
	if p.SessionProjects == nil {
		return PreparedExecutionContext{}, errors.New("Session Project resolver is required")
	}
	projectID, err := p.SessionProjects.ResolveSessionProjectID(ctx, sessionID)
	if err != nil {
		return PreparedExecutionContext{}, err
	}
	if p.ManagedWorktreeRoots == nil {
		return PreparedExecutionContext{}, errors.New("project managed worktree roots resolver is required")
	}
	roots, err := p.ManagedWorktreeRoots.ListManagedWorktreeRoots(ctx)
	return PreparedExecutionContext{ExecutionTarget: target, ProjectID: projectID, ManagedWorktreeRoots: roots}, err
}

func (p Planner) prepareCreation(ctx context.Context, origin serverapi.SessionCreateOrigin, mode Mode, id runtimeids.SessionID, request session.CreationRequest) (session.CreationPlan, error) {
	if err := ctx.Err(); err != nil {
		return session.CreationPlan{}, err
	}
	category := sessioncontract.SessionCategoryMain
	if mode == ModeHeadless {
		category = sessioncontract.SessionCategorySubagent
	}
	request.Target = session.CreationTarget{
		SessionID: id, ContainerDir: p.ContainerDir, ContainerName: filepath.Base(p.ContainerDir),
		WorkspaceRoot: p.Config.WorkspaceRoot, Category: category,
	}
	if origin.Kind() != serverapi.SessionCreateOriginIndependent {
		sourceID, present := origin.SessionID()
		if !present {
			return session.CreationPlan{}, errors.New("Session creation source is required")
		}
		record, err := session.ResolvePersistedSessionRecord(ctx, p.PersistedSessions, sourceID.String())
		if err != nil {
			return session.CreationPlan{}, err
		}
		request.Source = session.CreationContextSourceFromMeta(*record.Meta)
		switch origin.Kind() {
		case serverapi.SessionCreateOriginNavigationOnly:
			request.SourceKind = session.SessionCreationSourceNavigationOnly
		case serverapi.SessionCreateOriginParentAgent:
			maxDepth := p.Config.Settings.MaxSubagentDepth
			if roleName := session.ContinuationAgentRole(*record.Meta); roleName != nil {
				_, role, err := lookupSubagentRole(p.Config.Settings, *roleName)
				if err != nil {
					return session.CreationPlan{}, err
				}
				effective, _, err := config.OverlaySubagentRoleSettings(p.Config, role, true)
				if err != nil {
					return session.CreationPlan{}, err
				}
				maxDepth = effective.MaxSubagentDepth
			}
			if err := session.CheckChildDepth(ctx, p.PersistedSessions, *record.Meta, maxDepth, p.Config.Settings.Debug); err != nil {
				return session.CreationPlan{}, err
			}
			request.SourceKind = session.SessionCreationSourceParentAgent
		case serverapi.SessionCreateOriginPreviousSession:
			request.SourceKind = session.SessionCreationSourcePreviousSession
			request.ContextOptions = session.ChildContextOptions{LockedContract: session.InheritFullContract, InheritContinuation: true}
		default:
			return session.CreationPlan{}, errors.New("Session creation origin is invalid")
		}
	}
	return session.PrepareCreation(request, p.StoreOptions...)
}
