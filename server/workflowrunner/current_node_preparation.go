package workflowrunner

import (
	"context"
	"errors"
	"path/filepath"

	"core/server/agentruntime"
	"core/server/launch"
	"core/server/metadata"
	"core/server/sessionstore"
	"core/server/workflow"
	"core/server/workflowconfig"
	"core/server/workflowexecution"
	"core/server/workflowruntime"
	"core/server/workflowstore"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/textutil"
	"core/shared/toolspec"
)

// plannedCurrentNodeSession contains private preparation for the admitted queue
// to materialize after the cutover.
type plannedCurrentNodeSession struct {
	creation       *session.CreationPlan
	outgoing       *launch.SessionPlan
	finalizeTarget func(context.Context, *config.ConnectionID) (preparedCurrentNodeAgentSession, runtime.WorkflowAssignment, error)
}

func (s *Starter) PrepareCurrentNode(
	ctx context.Context,
	input workflowstore.CurrentNodeStartContext,
	delivery workflowruntime.TaskPromptDelivery,
) (workflowexecution.CurrentNodePreparation, error) {
	if s.closed.Load() {
		return workflowexecution.CurrentNodePreparation{}, errors.New("workflow runtime starter closed")
	}
	if input.Node.Kind == workflow.NodeKindScript {
		_, err := currentNodeScriptCommand(input, s.connectionResolver.PersistenceRoot())
		return workflowexecution.CurrentNodePreparation{}, err
	}
	if input.Node.Kind != workflow.NodeKindAgent {
		return workflowexecution.CurrentNodePreparation{}, errors.New("Current Node preparation requires an executable Node")
	}
	root, err := requireCurrentNodeExecutionRoot(input)
	if err != nil {
		return workflowexecution.CurrentNodePreparation{}, err
	}
	policy, err := resolveCurrentNodeSessionPolicy(input)
	if err != nil {
		return workflowexecution.CurrentNodePreparation{}, err
	}
	id := input.CurrentNode.SessionID
	clone := policy.cloneRetainedSession && delivery != workflowruntime.TaskPromptDeliveryResume
	fresh := id == nil || clone
	if clone {
		delivery = workflowruntime.TaskPromptDeliveryAssignment
	}
	if fresh {
		id = textutil.Value(runtimeids.NewSessionID())
	}
	update := currentNodeSessionExecutionTargetUpdate(root, *id)
	target, err := s.metadata.PrepareSessionExecutionTarget(ctx, update)
	if err != nil {
		return workflowexecution.CurrentNodePreparation{}, err
	}
	roots, err := s.metadata.ListManagedWorktreeRoots(ctx)
	if err != nil {
		return workflowexecution.CurrentNodePreparation{}, err
	}
	execution := launch.PreparedExecutionContext{ExecutionTarget: target, ProjectID: input.Task.ProjectID, ManagedWorktreeRoots: roots}
	cfg, err := s.workspaceConfig.Resolve(root.SourceWorkspaceRoot)
	if err != nil {
		return workflowexecution.CurrentNodePreparation{}, err
	}
	planner := launch.Planner{
		Rotation: s.connectionRotation,
		Config:   cfg, ContainerDir: filepath.Join(cfg.PersistenceRoot, "projects", input.Task.ProjectID, "sessions"),
		StoreOptions: s.storeOptions, PersistedSessions: s.metadata,
	}
	selection, err := currentNodeAgentExecutionSelection(input)
	if err != nil {
		return workflowexecution.CurrentNodePreparation{}, err
	}
	if delivery != workflowruntime.TaskPromptDeliveryResume || fresh {
		if err := validateRole(cfg.Settings, selection.Assignee); err != nil {
			return workflowexecution.CurrentNodePreparation{}, err
		}
	}
	var freshOverrides *launch.PreparedRunPromptOverrides
	if fresh {
		prepared, err := launch.PrepareRunPromptOverridesWithContext(ctx, cfg, workflowPromptOverrides(selection.Assignee), launch.RunPromptPreparationContext{
			Mode: launch.ModeHeadless, Rotation: s.connectionRotation, AllocateConnection: true,
		})
		if err != nil {
			return workflowexecution.CurrentNodePreparation{}, err
		}
		freshOverrides = &prepared
	}
	preparation := plannedCurrentNodeSession{}
	var plan launch.SessionPlan
	var meta session.Meta
	var cloneSourceMeta *session.Meta
	resume := launch.SessionRequest{
		Mode: launch.ModeHeadless, Intent: serverapi.OpenExistingSessionLaunchIntent(*id),
		SkipContinuationAgentRoleValidation: input.ContextMode == workflow.ContextModeCompactAndContinueSession,
	}
	if fresh && input.CurrentNode.SessionID == nil {
		prepared, err := planner.PrepareSession(ctx, launch.SessionPreparationRequest{
			Request:   launch.SessionRequest{Mode: launch.ModeHeadless, Intent: serverapi.CreateNewSessionLaunchIntent(serverapi.IndependentSessionCreateOrigin()), PreparedPromptFacingTarget: freshOverrides.Target},
			SessionID: *id, ExecutionTarget: target, ProjectID: input.Task.ProjectID, ManagedWorktreeRoots: roots,
		})
		if err != nil {
			return workflowexecution.CurrentNodePreparation{}, err
		}
		plan, preparation.creation = prepared.Plan, &prepared.Creation
		meta = prepared.Creation.Snapshot().Meta
	} else {
		record, err := session.ResolvePersistedSessionRecord(ctx, s.metadata, input.CurrentNode.SessionID.String())
		if err != nil {
			return workflowexecution.CurrentNodePreparation{}, err
		}
		meta = *record.Meta
		if fresh {
			cloneSourceMeta = record.Meta
			creation, err := s.prepareCurrentNodeClone(ctx, planner, record, *id)
			if err != nil {
				return workflowexecution.CurrentNodePreparation{}, err
			}
			preparation.creation = &creation
			meta = creation.Snapshot().Meta
			meta.ConnectionID, err = freshOverrides.Target.Settings.Connection.ConcreteID()
			if err != nil {
				return workflowexecution.CurrentNodePreparation{}, err
			}
		} else if meta.LastSequence == 0 && !meta.ConversationEstablished && meta.ModelRequestCount == 0 {
			var thinking session.ForkThinking
			var sourceRecord *session.PersistedSessionRecord
			if meta.PreviousSessionID != nil {
				source, err := session.ResolvePersistedSessionRecord(ctx, s.metadata, meta.PreviousSessionID.String())
				if err != nil {
					return workflowexecution.CurrentNodePreparation{}, err
				}
				sourceRecord = &source
				thinking, err = launch.ResolveForkThinking(cfg, *source.Meta, true)
				if err != nil {
					return workflowexecution.CurrentNodePreparation{}, err
				}
			}
			creation, err := session.ResumeCreation(record, sourceRecord, thinking)
			if err != nil {
				return workflowexecution.CurrentNodePreparation{}, err
			}
			if creation != nil {
				recovery := plannedCurrentNodeSession{creation: creation}
				if err := recovery.materializeCreation(ctx, s); err != nil {
					return workflowexecution.CurrentNodePreparation{}, err
				}
				record, err = session.ResolvePersistedSessionRecord(ctx, s.metadata, id.String())
				if err != nil {
					return workflowexecution.CurrentNodePreparation{}, err
				}
				meta = *record.Meta
				if sourceRecord != nil {
					cloneSourceMeta = sourceRecord.Meta
				}
				delivery = workflowruntime.TaskPromptDeliveryAssignment
			}
		}
		plan, err = planner.PlanPreparedSession(ctx, resume, meta, execution)
		if err != nil {
			return workflowexecution.CurrentNodePreparation{}, err
		}
	}
	// The remaining plans describe the same Session. Carry its selected binding
	// through the projected reset and target Agent preparation.
	meta.ConnectionID, err = plan.ActiveSettings.Connection.ConcreteID()
	if err != nil {
		return workflowexecution.CurrentNodePreparation{}, err
	}
	if input.ContextMode == workflow.ContextModeCompactAndContinueSession {
		needsCompaction := delivery != workflowruntime.TaskPromptDeliveryResume
		if !needsCompaction {
			prepared, err := s.currentNodeResumeUsesPreparedSession(ctx, input)
			if err != nil {
				return workflowexecution.CurrentNodePreparation{}, err
			}
			needsCompaction = !prepared
		}
		if needsCompaction {
			outgoing := plan
			if cloneSourceMeta != nil {
				outgoingMeta := *cloneSourceMeta
				outgoingMeta.SessionID = id.String()
				outgoingMeta.ConnectionID = meta.ConnectionID
				outgoing, err = planner.PlanPreparedSession(ctx, resume, outgoingMeta, execution)
				if err != nil {
					return workflowexecution.CurrentNodePreparation{}, err
				}
			}
			preparation.outgoing = &outgoing
			meta = session.ProjectSnapshotBoundary(meta, session.SnapshotBoundaryWorkflowContextReset)
			plan, err = planner.PlanPreparedSession(ctx, resume, meta, execution)
			if err != nil {
				return workflowexecution.CurrentNodePreparation{}, err
			}
		}
	}
	overrides := serverapi.RunPromptOverrides{}
	if policy.assignee == currentNodeSessionAssigneeEstablishTarget &&
		(delivery != workflowruntime.TaskPromptDeliveryResume || preparation.outgoing != nil) {
		overrides = workflowPromptOverrides(selection.Assignee)
	}
	thinking := workflowThinkingMutationFor(input, selection, delivery)
	prepareTarget := func(ctx context.Context, planner launch.Planner, plan launch.SessionPlan, meta session.Meta, prepared *launch.PreparedRunPromptOverrides) (launch.SessionPlan, error) {
		var err error
		if selection.Origin == workflow.AssigneeOriginTransitionSelected {
			plan, err = launch.WithRequiredRunPromptTools(plan, []toolspec.ID{toolspec.ToolAskQuestion})
			if err != nil {
				return launch.SessionPlan{}, err
			}
		}
		if prepared == nil {
			resolved, err := launch.PrepareRunPromptOverridesWithContext(ctx, planner.Config, overrides, launch.RunPromptPreparationContext{
				Mode: launch.ModeHeadless, LockedContract: meta.Locked,
				Rotation: planner.Rotation, ConnectionID: meta.ConnectionID,
				OmittedTarget: &launch.PreparedBaseTarget{ConnectionScope: plan.ConnectionScope, Settings: plan.ActiveSettings, Source: plan.Source, EnabledTools: plan.EnabledTools},
			})
			if err != nil {
				return launch.SessionPlan{}, err
			}
			prepared = &resolved
		}
		target, _, err := planner.ApplyPreparedRunPromptOverridesFromMeta(plan, meta, overrides, *prepared, launch.RunPromptOverrideOptions{
			RequiredTools: plan.RequiredTools, WorkflowThinking: thinking,
		})
		return target, err
	}
	targetPlan, err := prepareTarget(ctx, planner, plan, meta, freshOverrides)
	if err != nil {
		return workflowexecution.CurrentNodePreparation{}, err
	}
	if delivery == workflowruntime.TaskPromptDeliveryResume {
		request := workflow.TransitionParameterContractRequest{
			Edge: input.EnteringEdge, SourceKind: input.SourceNodeKind, TargetKind: input.Node.Kind,
			TargetRole: selection.Assignee, FanOut: input.IsFanoutBranch, Catalog: workflowconfig.Catalog{App: cfg},
		}
		request.Edge.PromptTemplate = input.TransitionPrompt
		if policy.assignee == currentNodeSessionAssigneePreserve {
			request.RetainedSession = &selection
		}
		input.ParameterValues, err = workflow.ResumePromptParameters(request,
			workflowconfig.RoleFromSettings(selection.Assignee, targetPlan.ActiveSettings, false), input.ParameterValues)
		if err != nil {
			return workflowexecution.CurrentNodePreparation{}, err
		}
	}
	name, err := workflowSessionNameFromCurrentNode(input)
	if err != nil {
		return workflowexecution.CurrentNodePreparation{}, err
	}
	preview, err := renderCurrentNodePrompt(ctx, s.metadata, input.TransitionPrompt, input)
	if err != nil {
		return workflowexecution.CurrentNodePreparation{}, err
	}
	reminder, err := s.currentNodeWorktreeReminder(ctx, input)
	if err != nil {
		return workflowexecution.CurrentNodePreparation{}, err
	}
	input.CurrentNode.SessionID = id
	finalizeTarget := func(ctx context.Context, saved *config.ConnectionID) (preparedCurrentNodeAgentSession, runtime.WorkflowAssignment, error) {
		target := targetPlan
		if saved != nil && *saved != *meta.ConnectionID {
			refreshed := planner
			if err := s.connectionResolver.RefreshCatalog(&refreshed.Config.Settings); err != nil {
				return preparedCurrentNodeAgentSession{}, runtime.WorkflowAssignment{}, err
			}
			if _, defined := refreshed.Config.Settings.Connections[*saved]; defined {
				rebound := meta
				rebound.ConnectionID = saved
				base, err := refreshed.PlanPreparedSession(ctx, resume, rebound, execution)
				if err != nil {
					return preparedCurrentNodeAgentSession{}, runtime.WorkflowAssignment{}, err
				}
				target, err = prepareTarget(ctx, refreshed, base, rebound, nil)
				if err != nil {
					return preparedCurrentNodeAgentSession{}, runtime.WorkflowAssignment{}, err
				}
			}
		}
		target.SessionName, target.FirstPromptPreview, target.WorktreeReminder = &name, preview, reminder
		return s.finalizeCurrentNodeAgent(ctx, input, preparedCurrentNodeAgentSession{root: root, plan: target})
	}
	prepared := preparedCurrentNodeAgentSession{root: root, plan: plan}
	var assignment runtime.WorkflowAssignment
	if preparation.outgoing != nil {
		preparation.finalizeTarget = finalizeTarget
	} else {
		prepared, assignment, err = finalizeTarget(ctx, nil)
		if err != nil {
			return workflowexecution.CurrentNodePreparation{}, err
		}
		plan = prepared.plan
	}
	binding := &workflowstore.PlannedCurrentNodeSession{CurrentNode: input.CurrentNode.Reference, SessionID: *id}
	if preparation.creation != nil {
		creation := *preparation.creation
		continuation := session.ContinuationContext{}
		if plan.Continuation != nil {
			continuation = *plan.Continuation
		}
		creation, err = creation.WithLaunchMetadata(plan.SessionName, continuation)
		if err == nil {
			creation, err = creation.WithListingMetadata(&name, preview)
		}
		if err == nil {
			creation, err = creation.WithWorktreeReminder(reminder)
		}
		if err != nil {
			return workflowexecution.CurrentNodePreparation{}, err
		}
		preparation.creation = &creation
		snapshot, err := s.metadata.PrepareSessionSnapshot(ctx, creation.Snapshot(), update)
		if err != nil {
			return workflowexecution.CurrentNodePreparation{}, err
		}
		binding.Snapshot = &snapshot
	}
	return workflowexecution.CurrentNodePreparation{
		Session: binding,
		Assignment: &currentNodeAgentAssignmentSteer{
			reference: input.CurrentNode.Reference, input: input, prepared: prepared,
			starter: s, assignment: assignment, ready: make(chan struct{}),
			planned: preparation, delivery: delivery,
		},
	}, nil
}

func (s *Starter) finalizeCurrentNodeAgent(ctx context.Context, input workflowstore.CurrentNodeStartContext, prepared preparedCurrentNodeAgentSession) (preparedCurrentNodeAgentSession, runtime.WorkflowAssignment, error) {
	if input.CurrentNode.Scheduling == nil {
		return preparedCurrentNodeAgentSession{}, runtime.WorkflowAssignment{}, errors.New("Agent preparation requires scheduling state")
	}
	var err error
	prepared.client, err = s.newWorkflowProviderClient(ctx, prepared.plan)
	if err != nil {
		return preparedCurrentNodeAgentSession{}, runtime.WorkflowAssignment{}, err
	}
	if _, err := s.buildCurrentNodeAgentRuntimePlan(input, prepared); err != nil {
		return preparedCurrentNodeAgentSession{}, runtime.WorkflowAssignment{}, err
	}
	assignment, err := s.currentNodeAgentAssignment(ctx, input, prepared)
	if err != nil {
		return preparedCurrentNodeAgentSession{}, runtime.WorkflowAssignment{}, err
	}
	return prepared, assignment, nil
}

func currentNodeSessionExecutionTargetUpdate(root workflowstore.ExecutionRoot, id runtimeids.SessionID) metadata.SessionExecutionTargetUpdate {
	update := metadata.SessionExecutionTargetUpdate{
		SessionID: id.String(), Workspace: &metadata.SessionExecutionTargetUpdateWorkspace{ID: root.SourceWorkspaceID}, CwdRelpath: ".",
	}
	if root.Managed != nil {
		update.Worktree = &metadata.SessionExecutionTargetUpdateWorktree{ID: root.Managed.WorktreeID}
	}
	return update
}

func (s *Starter) prepareCurrentNodeClone(ctx context.Context, planner launch.Planner, source session.PersistedSessionRecord, id runtimeids.SessionID) (session.CreationPlan, error) {
	target := session.CreationTarget{
		SessionID: id, ContainerDir: planner.ContainerDir, ContainerName: filepath.Base(planner.ContainerDir),
		WorkspaceRoot: planner.Config.WorkspaceRoot, Category: sessioncontract.SessionCategorySubagent,
	}
	thinking, err := launch.ResolveForkThinking(planner.Config, *source.Meta, true)
	if err != nil {
		return session.CreationPlan{}, err
	}
	return session.PrepareClone(target, source, nil, thinking, s.storeOptions...)
}

func (p *plannedCurrentNodeSession) materialize(ctx context.Context, starter *Starter, input workflowstore.CurrentNodeStartContext, prepared *preparedCurrentNodeAgentSession, assignment *runtime.WorkflowAssignment) error {
	if err := starter.store.ValidateCurrentNodeSessionBinding(ctx, prepared.plan.Descriptor.SessionID(), input.CurrentNode.Reference); err != nil {
		return err
	}
	if p.creation != nil {
		if err := p.materializeCreation(ctx, starter); err != nil {
			return err
		}
	}
	if p.outgoing != nil {
		if err := starter.compactOutgoingCurrentNodeSession(ctx, input, prepared.root, *p.outgoing); err != nil {
			return err
		}
		var saved *config.ConnectionID
		if err := starter.withSessionStore(ctx, prepared.plan.Descriptor, func(_ context.Context, store *session.Store) error {
			saved = store.Meta().ConnectionID
			return nil
		}); err != nil {
			return err
		}
		target, targetAssignment, err := p.finalizeTarget(ctx, saved)
		if err != nil {
			return err
		}
		*prepared, *assignment = target, targetAssignment
	}
	return starter.withSessionStore(ctx, prepared.plan.Descriptor, func(_ context.Context, store *session.Store) error {
		plan := &prepared.plan
		if err := starter.connectionResolver.RefreshCatalog(&plan.ActiveSettings); err != nil {
			return err
		}
		meta := store.Meta()
		id, _, err := starter.connectionRotation.ApplyPreparedSessionConnection(ctx, meta, &plan.ActiveSettings, plan.Source.Sources, plan.ConnectionScope)
		if err != nil {
			return err
		}
		mode, err := starter.resolveCurrentNodeCompletionMode(input, *plan)
		if err != nil {
			return err
		}
		prepared.mode = mode
		assignment.CompletionMode, assignment.Prompt.CompletionMode = mode, mode
		if meta.ConnectionID == nil {
			if err := store.SetConnectionID(id); err != nil {
				return err
			}
		}
		if err := store.SetWorkflowSnapshot(session.WorkflowSnapshot{CompletionMode: prepared.mode}); err != nil {
			return err
		}
		if prepared.plan.Continuation != nil {
			if err := store.SetContinuationContext(*prepared.plan.Continuation); err != nil {
				return err
			}
		}
		if err := store.SetListingMetadata(prepared.plan.SessionName, prepared.plan.FirstPromptPreview); err != nil {
			return err
		}
		return store.SetWorktreeReminderState(prepared.plan.WorktreeReminder)
	})
}

func (p *plannedCurrentNodeSession) materializeCreation(ctx context.Context, starter *Starter) error {
	if source := p.creation.SourceDescriptor(); source != nil {
		return starter.withSessionStore(ctx, *source, func(ctx context.Context, store *session.Store) error {
			log, err := store.MaterializeEventLog()
			if err != nil {
				return err
			}
			_, err = session.MaterializeCommittedClone(ctx, *p.creation, log, starter.storeOptions...)
			return err
		})
	}
	_, err := session.MaterializeCommittedCreation(ctx, *p.creation, starter.storeOptions...)
	return err
}
