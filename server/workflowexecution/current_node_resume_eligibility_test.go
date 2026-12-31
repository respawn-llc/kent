package workflowexecution

import (
	"context"
	"core/internal/testharness/idfixture"

	"errors"
	"testing"

	"core/server/sessionruntime"
	"core/server/workflow"
	"core/server/workflowstore"
)

func TestCurrentNodeControllerResumeEligibilityRejectsTaskWithoutInterruptedExecutableCurrentNodes(t *testing.T) {
	taskID := idfixture.TaskID("task-resume-eligibility-empty")
	store := &currentNodeControllerStore{}
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	controller := newCurrentNodeControllerForTest(t, store, &countingCurrentNodeRunner{}, authority, 1)
	t.Cleanup(func() {
		if err := controller.Close(); err != nil {
			t.Errorf("close controller: %v", err)
		}
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})

	_, err := controller.PreflightTaskResume(context.Background(), taskID)

	var conflict *TaskResumeConflictError
	if !errors.As(err, &conflict) || conflict.TaskID != taskID {
		t.Fatalf("PreflightTaskResume error = %T %v, want conflict for %q", err, err, taskID)
	}

}

func TestCurrentNodeControllerResumeEligibilityReturnsAllInvalidClassificationErrors(t *testing.T) {
	taskID := idfixture.TaskID("task-resume-eligibility-invalid")
	reference := currentNodeReferenceForControllerTest(t, taskID.String(), "node-review")
	node := workflow.CurrentNode{Reference: reference, Scheduling: &workflow.CurrentNodeScheduling{State: workflow.CurrentNodeSchedulingInterrupted}}
	store := &currentNodeControllerStore{
		interrupted: []workflow.CurrentNode{node},
		resumeClassifications: []workflowstore.CurrentNodeResumeClassification{{
			CurrentNode: node,
			Diagnostics: []workflowstore.CurrentNodeResumeValidationDiagnostic{{
				Code:           workflowstore.CurrentNodeResumeParameterNotMaterializedCode,
				CurrentNode:    reference,
				EnteringEdgeID: workflow.EdgeID("edge-review"),
				ParameterKey:   "reviewer",
			}},
		}},
	}
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	controller := newCurrentNodeControllerForTest(t, store, &countingCurrentNodeRunner{}, authority, 1)
	t.Cleanup(func() {
		if err := controller.Close(); err != nil {
			t.Errorf("close controller: %v", err)
		}
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})

	_, err := controller.PreflightTaskResume(context.Background(), taskID)

	var validationErr *workflowstore.CurrentNodeResumeValidationError
	if !errors.As(err, &validationErr) || len(validationErr.Diagnostics) != 1 {
		t.Fatalf("PreflightTaskResume error = %T %v, want typed validation error", err, err)
	}

}

func TestCurrentNodeControllerResumeEligibilityAcceptsMixedValidAndInvalidClassifications(t *testing.T) {
	taskID := idfixture.TaskID("task-resume-eligibility-mixed")
	invalidReference := currentNodeReferenceForControllerTest(t, taskID.String(), "node-invalid")
	validReference := currentNodeReferenceForControllerTest(t, taskID.String(), "node-valid")
	invalid := workflow.CurrentNode{Reference: invalidReference, Scheduling: &workflow.CurrentNodeScheduling{State: workflow.CurrentNodeSchedulingInterrupted}}
	valid := workflow.CurrentNode{Reference: validReference, Scheduling: &workflow.CurrentNodeScheduling{State: workflow.CurrentNodeSchedulingInterrupted}}
	store := &currentNodeControllerStore{
		interrupted: []workflow.CurrentNode{invalid, valid},
		resumeClassifications: []workflowstore.CurrentNodeResumeClassification{
			{
				CurrentNode: invalid,
				Diagnostics: []workflowstore.CurrentNodeResumeValidationDiagnostic{{
					Code:           workflowstore.CurrentNodeResumeParameterNotMaterializedCode,
					CurrentNode:    invalidReference,
					EnteringEdgeID: workflow.EdgeID("edge-invalid"),
					ParameterKey:   "reviewer",
				}},
			},
			{CurrentNode: valid},
		},
	}
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	controller := newCurrentNodeControllerForTest(t, store, &countingCurrentNodeRunner{}, authority, 1)
	t.Cleanup(func() {
		if err := controller.Close(); err != nil {
			t.Errorf("close controller: %v", err)
		}
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})

	preflight, err := controller.PreflightTaskResume(context.Background(), taskID)
	if err != nil {
		t.Fatalf("PreflightTaskResume: %v", err)
	}
	if preflight.Outcome != TaskResumePreflightResumable ||
		len(preflight.CurrentNodes) != 1 ||
		!preflight.CurrentNodes[0].Reference.Equal(validReference) {
		t.Fatalf("PreflightTaskResume result = %+v, want resumable %v", preflight, validReference)
	}

}

func TestCurrentNodeControllerResumeEligibilityRejectsUnavailableTaskBeforeStorePreflight(t *testing.T) {
	taskID := idfixture.TaskID("task-resume-eligibility-unavailable")
	reference := currentNodeReferenceForControllerTest(t, taskID.String(), "node-review")
	key, err := reference.Key()
	if err != nil {
		t.Fatalf("Current Node key: %v", err)
	}
	store := &currentNodeControllerStore{}
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	controller := newCurrentNodeControllerForTest(t, store, &countingCurrentNodeRunner{}, authority, 1)
	t.Cleanup(func() {
		if err := controller.Close(); err != nil {
			t.Errorf("close controller: %v", err)
		}
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})
	controller.mu.Lock()
	fence, err := controller.interrupts.beginTask(taskID)
	if err != nil {
		controller.mu.Unlock()
		t.Fatalf("begin Task interrupt fence: %v", err)
	}
	controller.interrupts.addCurrentNode(fence, key)
	controller.mu.Unlock()

	_, err = controller.PreflightTaskResume(context.Background(), taskID)

	if !errors.Is(err, ErrTaskExecutionNotQuiescent) {
		t.Fatalf("PreflightTaskResume error = %v, want %v", err, ErrTaskExecutionNotQuiescent)
	}
	if store.preflightResumeCalls != 0 {
		t.Fatalf("store preflight calls = %d, want none", store.preflightResumeCalls)
	}

}
