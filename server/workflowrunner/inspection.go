package workflowrunner

import (
	"context"
	"errors"
	"fmt"

	"core/server/launch"
	"core/server/metadata"
	"core/server/sessionstore"
	"core/server/workflowruntime"
	"core/server/workflowstore"
	"core/shared/config"
	"core/shared/runtimeids"
)

// PersistedWorkflowInspection is the workflow-owned prompt reconstruction for
// a persisted Session-bound Current Node.
type PersistedWorkflowInspection struct {
	Plan          launch.SessionPlan
	Prompt        *workflowruntime.PromptContract
	ExecutionRoot string
}

// BuildPersistedWorkflowInspection reconstructs the same workflow session plan
// and prompt contract that live execution uses immediately before a model turn. The
// supplied session store controls persistence, so callers can use an isolated
// diagnostic Session copy for read-only source inspection.
func BuildPersistedWorkflowInspection(
	ctx context.Context,
	metadataStore *metadata.Store,
	app config.App,
	sessionStore *session.Store,
	store *workflowstore.Store,
	taskAwarenessSource workflowruntime.TaskAwarenessSource,
) (PersistedWorkflowInspection, error) {
	if sessionStore == nil {
		return PersistedWorkflowInspection{}, errors.New("session store is required")
	}
	sessionID, err := runtimeids.ParseSessionID(sessionStore.Meta().SessionID)
	if err != nil {
		return PersistedWorkflowInspection{}, fmt.Errorf("parse persisted session id: %w", err)
	}
	if store == nil {
		return PersistedWorkflowInspection{}, errors.New("workflow store is required")
	}
	input, err := store.ResolveCurrentSessionStartContext(ctx, sessionID)
	if err != nil {
		return PersistedWorkflowInspection{}, fmt.Errorf("resolve persisted workflow context: %w", err)
	}
	executionRoot, err := requireCurrentNodeExecutionRoot(input)
	if err != nil {
		return PersistedWorkflowInspection{}, err
	}
	app.WorkspaceRoot = executionRoot.SourceWorkspaceRoot
	plan, err := launch.ResolvePromptFacingSnapshotPlan(app, sessionStore, false)
	if err != nil {
		return PersistedWorkflowInspection{}, err
	}
	mode, err := persistedInspectionCompletionMode(ctx, plan, input)
	if err != nil {
		return PersistedWorkflowInspection{}, err
	}
	prompt, err := currentNodePrompt(ctx, metadataStore, input, plan, taskAwarenessSource)
	if err != nil {
		return PersistedWorkflowInspection{}, fmt.Errorf("load persisted workflow prompt: %w", err)
	}
	prompt.CompletionMode = mode
	return PersistedWorkflowInspection{
		Plan:          plan,
		Prompt:        &prompt,
		ExecutionRoot: executionRoot.EffectiveRoot(),
	}, nil
}

func requireCurrentNodeExecutionRoot(input workflowstore.CurrentNodeStartContext) (workflowstore.ExecutionRoot, error) {
	if input.ExecutionRoot == nil {
		return workflowstore.ExecutionRoot{}, fmt.Errorf("current workflow node %v has no execution root", input.CurrentNode.Reference)
	}
	root := *input.ExecutionRoot
	if err := root.Validate(); err != nil {
		return workflowstore.ExecutionRoot{}, fmt.Errorf("current workflow node %v has an invalid execution root: %w", input.CurrentNode.Reference, err)
	}
	return root, nil
}

func persistedInspectionCompletionMode(ctx context.Context, plan launch.SessionPlan, input workflowstore.CurrentNodeStartContext) (workflowruntime.CompletionMode, error) {
	configured, err := configuredCompletionMode(plan, input, plan.ActiveSettings.Workflow.CompletionMode)
	if err != nil {
		return "", err
	}
	if plan.WorkflowSnapshot != nil || configured == config.WorkflowCompletionModeStructuredOutput {
		return workflowruntime.CompletionMode(configured), nil
	}
	mode, err := selectCompletionMode(ctx, plan, input, configured, plan.Locked)
	if err != nil {
		return "", fmt.Errorf("select persisted workflow completion mode: %w", err)
	}
	return mode, nil
}
