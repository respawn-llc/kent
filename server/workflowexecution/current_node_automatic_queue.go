package workflowexecution

import (
	"container/list"
	"fmt"

	"core/server/workflow"
)

// Each entry participates in global FIFO and Task-local FIFO. Separate Script
// lanes let selection skip Agents at capacity without walking either queue.
type currentNodeAutomaticQueue struct {
	global    automaticLanes
	tasks     map[workflow.TaskID]*automaticLanes
	nextOrder uint64
}

type automaticLanes struct {
	agents  list.List
	scripts list.List
}

type currentNodeAutomaticQueueEntry struct {
	*currentNodeAdmission
	order  uint64
	global *list.Element
	task   *list.Element
}

func (lanes *automaticLanes) lane(kind workflow.NodeKind) *list.List {
	switch kind {
	case workflow.NodeKindAgent:
		return &lanes.agents
	case workflow.NodeKindScript:
		return &lanes.scripts
	default:
		panic(fmt.Sprintf("automatic queue received invalid Node kind %v", kind))
	}
}

func (lanes *automaticLanes) first(agentAvailable bool) *currentNodeAutomaticQueueEntry {
	if lanes == nil {
		return nil
	}
	var first *currentNodeAutomaticQueueEntry
	if script := lanes.scripts.Front(); script != nil {
		first = script.Value.(*currentNodeAutomaticQueueEntry)
	}
	if agent := lanes.agents.Front(); agentAvailable && agent != nil {
		entry := agent.Value.(*currentNodeAutomaticQueueEntry)
		if first == nil || entry.order < first.order {
			return entry
		}
	}
	return first
}

func (q *currentNodeAutomaticQueue) append(admission *currentNodeAdmission) {
	q.nextOrder++
	if q.nextOrder == 0 {
		panic("automatic queue order overflow")
	}
	if q.tasks == nil {
		q.tasks = make(map[workflow.TaskID]*automaticLanes)
	}
	id := admission.start.reference.TaskID
	if q.tasks[id] == nil {
		q.tasks[id] = &automaticLanes{}
	}
	entry := &currentNodeAutomaticQueueEntry{currentNodeAdmission: admission, order: q.nextOrder}
	entry.global = q.global.lane(admission.start.nodeKind).PushBack(entry)
	entry.task = q.tasks[id].lane(admission.start.nodeKind).PushBack(entry)
	admission.automaticEntry = entry
}

func (q *currentNodeAutomaticQueue) remove(entry *currentNodeAutomaticQueueEntry) *currentNodeAdmission {
	id := entry.start.reference.TaskID
	task := q.tasks[id]
	q.global.lane(entry.start.nodeKind).Remove(entry.global)
	task.lane(entry.start.nodeKind).Remove(entry.task)
	if task.agents.Len() == 0 && task.scripts.Len() == 0 {
		delete(q.tasks, id)
	}
	entry.automaticEntry = nil
	return entry.currentNodeAdmission
}

func (q *currentNodeAutomaticQueue) taskHead(taskID workflow.TaskID) *currentNodeAutomaticQueueEntry {
	return q.tasks[taskID].first(true)
}

func (q *currentNodeAutomaticQueue) clear() {
	*q = currentNodeAutomaticQueue{}
}

func (q *currentNodeAutomaticQueue) collectQueuedAgents(queued map[workflow.TaskID][]workflow.CurrentNodeReference) {
	for element := q.global.agents.Front(); element != nil; element = element.Next() {
		ref := element.Value.(*currentNodeAutomaticQueueEntry).start.reference
		queued[ref.TaskID] = append(queued[ref.TaskID], ref)
	}
}

func (q *currentNodeAutomaticQueue) selectEntry(lastTask *workflow.TaskID, agentAvailable bool) *currentNodeAutomaticQueueEntry {
	if lastTask != nil {
		if candidate := q.tasks[*lastTask].first(agentAvailable); candidate != nil {
			return candidate
		}
	}
	return q.global.first(agentAvailable)
}
