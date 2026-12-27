package workflowexecution

import (
	"fmt"
	"testing"

	"core/server/workflow"
)

func TestCurrentNodeControllerLargeMixedKindQueueSelection(t *testing.T) {
	queue := currentNodeAutomaticQueue{}
	for index := 0; index < 4096; index++ {
		nodeKind := workflow.NodeKindScript
		if index%2 == 0 {
			nodeKind = workflow.NodeKindAgent
		}
		queue.append(&currentNodeAdmission{start: currentNodeQueuedStart{
			reference: workflow.CurrentNodeReference{
				TaskID: workflow.TaskID("task-large-mixed-kind-queue"),
				NodeID: workflow.NodeID(fmt.Sprintf("node-%d", index)),
			},
			nodeKind: nodeKind,
		}})
	}
	agentAvailable := false
	for remaining := 4096; remaining != 0; {
		entry := queue.selectEntry(nil, agentAvailable)
		if entry == nil {
			if agentAvailable {
				t.Fatalf("queue lost an eligible entry with %d remaining", remaining)
			}
			agentAvailable = true
			continue
		}
		if !agentAvailable && entry.start.nodeKind != workflow.NodeKindScript {
			t.Fatalf("selected queue entry = %+v, want an admissible Script", entry)
		}
		queue.remove(entry)
		remaining--
	}
}

func TestCurrentNodeAutomaticQueueSelectionPreservesTaskLocalityAndFIFO(t *testing.T) {
	queue := currentNodeAutomaticQueue{}
	taskOne := workflow.TaskID("task-automatic-queue-one")
	taskTwo := workflow.TaskID("task-automatic-queue-two")
	entries := []currentNodeQueuedStart{
		{reference: workflow.CurrentNodeReference{TaskID: taskOne, NodeID: "agent-one"}, nodeKind: workflow.NodeKindAgent},
		{reference: workflow.CurrentNodeReference{TaskID: taskTwo, NodeID: "script-two"}, nodeKind: workflow.NodeKindScript},
		{reference: workflow.CurrentNodeReference{TaskID: taskOne, NodeID: "script-one"}, nodeKind: workflow.NodeKindScript},
		{reference: workflow.CurrentNodeReference{TaskID: taskTwo, NodeID: "agent-two"}, nodeKind: workflow.NodeKindAgent},
	}
	for _, entry := range entries {
		queue.append(&currentNodeAdmission{start: entry})
	}

	lastTask := taskOne
	entry := queue.selectEntry(&lastTask, true)
	if entry == nil || !entry.start.reference.Equal(entries[0].reference) {
		t.Fatalf("same-Task Agent selection = %+v, want first Agent", entry)
	}
	queue.remove(entry)

	lastTask = taskTwo
	entry = queue.selectEntry(&lastTask, true)
	if entry == nil || !entry.start.reference.Equal(entries[1].reference) {
		t.Fatalf("same-Task FIFO selection = %+v, want first Script", entry)
	}
	queue.remove(entry)

	entry = queue.selectEntry(nil, false)
	if entry == nil || !entry.start.reference.Equal(entries[2].reference) {
		t.Fatalf("Script selection at saturated Agent capacity = %+v, want Script", entry)
	}
}

func TestCurrentNodeAutomaticQueueRemovalKeepsEligibleSiblingOrder(t *testing.T) {
	queue := currentNodeAutomaticQueue{}
	entries := []currentNodeQueuedStart{
		{reference: workflow.CurrentNodeReference{TaskID: "task-a", NodeID: "agent-a"}, nodeKind: workflow.NodeKindAgent},
		{reference: workflow.CurrentNodeReference{TaskID: "task-a", NodeID: "script-a"}, nodeKind: workflow.NodeKindScript},
		{reference: workflow.CurrentNodeReference{TaskID: "task-b", NodeID: "agent-b"}, nodeKind: workflow.NodeKindAgent},
		{reference: workflow.CurrentNodeReference{TaskID: "task-b", NodeID: "script-b"}, nodeKind: workflow.NodeKindScript},
	}
	for _, entry := range entries {
		queue.append(&currentNodeAdmission{start: entry})
	}
	for _, want := range entries[:2] {
		entry := queue.taskHead(want.reference.TaskID)
		if entry == nil || !entry.start.reference.Equal(want.reference) {
			t.Fatalf("Task queue selection = %v, want %v", entry, want.reference)
		}
		queue.remove(entry)
	}
	for _, want := range entries[2:] {
		entry := queue.selectEntry(nil, true)
		if entry == nil || !entry.start.reference.Equal(want.reference) {
			t.Fatalf("remaining queue selection = %v, want %v", entry, want.reference)
		}
		queue.remove(entry)
	}
	if queue.selectEntry(nil, true) != nil {
		t.Fatal("queue selected drained work")
	}
}
