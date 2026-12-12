package sessionruntime

import (
	"errors"
	"fmt"
	"strings"

	"core/server/workflow"
	"core/shared/runtimeids"
)

type WorkflowExecutionRef struct {
	ProjectID   string
	WorkflowID  runtimeids.WorkflowID
	CurrentNode workflow.CurrentNodeReference
}

func (r WorkflowExecutionRef) Validate() error {
	if strings.TrimSpace(r.ProjectID) == "" {
		return errors.New("workflow project id is required")
	}
	if r.WorkflowID.IsZero() {
		return errors.New("workflow id is required")
	}
	if err := r.CurrentNode.Validate(); err != nil {
		return fmt.Errorf("workflow current node: %w", err)
	}
	return nil
}

type ExecutionScopeKind uint8

const (
	ExecutionScopeAgent ExecutionScopeKind = iota + 1
	ExecutionScopeScript
)

type ExecutionScope struct {
	id       runtimeids.ExecutionScopeID
	resource *runtimeids.SessionResourceRef
	workflow *WorkflowExecutionRef
}

func newScriptExecutionScope(id runtimeids.ExecutionScopeID, ref *WorkflowExecutionRef) ExecutionScope {
	return ExecutionScope{id: id, workflow: cloneWorkflowExecutionRef(ref)}
}

func newAgentExecutionScope(id runtimeids.ExecutionScopeID, resource runtimeids.SessionResourceRef, ref *WorkflowExecutionRef) ExecutionScope {
	if err := resource.Validate(); err != nil {
		panic(fmt.Sprintf("new agent execution scope: %v", err))
	}
	return ExecutionScope{id: id, resource: &resource, workflow: cloneWorkflowExecutionRef(ref)}
}

func (s ExecutionScope) ID() runtimeids.ExecutionScopeID {
	if s.id.IsZero() {
		panic("execution scope is uninitialized")
	}
	return s.id
}

func (s ExecutionScope) Kind() ExecutionScopeKind {
	s.ID()
	if s.resource != nil {
		return ExecutionScopeAgent
	}
	return ExecutionScopeScript
}

func (s ExecutionScope) Workflow() (WorkflowExecutionRef, bool) {
	s.ID()
	if s.workflow == nil {
		return WorkflowExecutionRef{}, false
	}
	return *s.workflow, true
}

func (s ExecutionScope) Resource() (runtimeids.SessionResourceRef, bool) {
	if s.resource == nil {
		return runtimeids.SessionResourceRef{}, false
	}
	return *s.resource, true
}

func cloneWorkflowExecutionRef(ref *WorkflowExecutionRef) *WorkflowExecutionRef {
	if ref == nil {
		return nil
	}
	cloned := *ref
	return &cloned
}
