package workflowexecution

import (
	"fmt"

	"core/server/workflow"
)

type currentNodeAutomaticQueueLane uint8

const (
	currentNodeAutomaticAgentLane currentNodeAutomaticQueueLane = iota
	currentNodeAutomaticScriptLane
)

type currentNodeAutomaticQueueLaneState struct {
	first *currentNodeAutomaticQueueEntry
	last  *currentNodeAutomaticQueueEntry
}

type currentNodeAutomaticQueueLanes [2]currentNodeAutomaticQueueLaneState

type currentNodeAutomaticTaskQueue struct {
	lanes currentNodeAutomaticQueueLanes
}

type currentNodeAutomaticQueue struct {
	lanes     currentNodeAutomaticQueueLanes
	tasks     map[workflow.TaskID]*currentNodeAutomaticTaskQueue
	nextOrder uint64
}

type currentNodeAutomaticQueueEntry struct {
	*currentNodeAdmission
	order      uint64
	policyPrev *currentNodeAutomaticQueueEntry
	policyNext *currentNodeAutomaticQueueEntry
	taskPrev   *currentNodeAutomaticQueueEntry
	taskNext   *currentNodeAutomaticQueueEntry
}

func currentNodeAutomaticQueueLaneForPolicy(policy currentNodeAdmissionPolicy) currentNodeAutomaticQueueLane {
	switch policy {
	case currentNodeAdmissionAutomaticAgent:
		return currentNodeAutomaticAgentLane
	case currentNodeAdmissionAutomaticScript:
		return currentNodeAutomaticScriptLane
	default:
		panic(fmt.Sprintf("automatic queue received non-automatic policy %d", policy))
	}
}

func (lanes *currentNodeAutomaticQueueLanes) lane(policy currentNodeAdmissionPolicy) *currentNodeAutomaticQueueLaneState {
	return &lanes[currentNodeAutomaticQueueLaneForPolicy(policy)]
}

func (q *currentNodeAutomaticQueue) append(admission *currentNodeAdmission) {
	start := admission.start
	q.nextOrder++
	if q.nextOrder == 0 {
		panic("automatic queue order overflow")
	}
	entry := &currentNodeAutomaticQueueEntry{
		currentNodeAdmission: admission,
		order:                q.nextOrder,
	}
	admission.automaticEntry = entry

	if q.tasks == nil {
		q.tasks = make(map[workflow.TaskID]*currentNodeAutomaticTaskQueue)
	}
	taskQueue := q.tasks[start.reference.TaskID]
	if taskQueue == nil {
		taskQueue = &currentNodeAutomaticTaskQueue{}
		q.tasks[start.reference.TaskID] = taskQueue
	}
	policyLane := q.lanes.lane(start.policy)
	taskLane := taskQueue.lanes.lane(start.policy)
	entry.policyPrev = policyLane.last
	entry.taskPrev = taskLane.last
	if policyLane.last == nil {
		policyLane.first = entry
	} else {
		policyLane.last.policyNext = entry
	}
	policyLane.last = entry
	if taskLane.last == nil {
		taskLane.first = entry
	} else {
		taskLane.last.taskNext = entry
	}
	taskLane.last = entry
}

func (q *currentNodeAutomaticQueue) remove(entry *currentNodeAutomaticQueueEntry) *currentNodeAdmission {
	taskQueue := q.tasks[entry.start.reference.TaskID]
	if taskQueue == nil {
		panic("automatic queue task index lost an entry")
	}
	policyLane := q.lanes.lane(entry.start.policy)
	taskLane := taskQueue.lanes.lane(entry.start.policy)
	if entry.policyPrev == nil {
		policyLane.first = entry.policyNext
	} else {
		entry.policyPrev.policyNext = entry.policyNext
	}
	if entry.policyNext == nil {
		policyLane.last = entry.policyPrev
	} else {
		entry.policyNext.policyPrev = entry.policyPrev
	}
	if entry.taskPrev == nil {
		taskLane.first = entry.taskNext
	} else {
		entry.taskPrev.taskNext = entry.taskNext
	}
	if entry.taskNext == nil {
		taskLane.last = entry.taskPrev
	} else {
		entry.taskNext.taskPrev = entry.taskPrev
	}
	if taskQueue.lanes[currentNodeAutomaticAgentLane].first == nil &&
		taskQueue.lanes[currentNodeAutomaticScriptLane].first == nil {
		delete(q.tasks, entry.start.reference.TaskID)
	}
	entry.automaticEntry = nil
	return entry.currentNodeAdmission
}

func (q *currentNodeAutomaticQueue) taskHead(taskID workflow.TaskID) *currentNodeAutomaticQueueEntry {
	if task := q.tasks[taskID]; task != nil {
		return firstEligibleAutomaticEntry(task.lanes, true)
	}
	return nil
}

func (q *currentNodeAutomaticQueue) clear() {
	*q = currentNodeAutomaticQueue{}
}

func (q *currentNodeAutomaticQueue) selectEntry(lastTask *workflow.TaskID, agentAvailable bool) *currentNodeAutomaticQueueEntry {
	if lastTask != nil {
		if taskQueue := q.tasks[*lastTask]; taskQueue != nil {
			candidate := firstEligibleAutomaticEntry(taskQueue.lanes, agentAvailable)
			if candidate != nil {
				return candidate
			}
		}
	}
	return firstEligibleAutomaticEntry(q.lanes, agentAvailable)
}

func firstEligibleAutomaticEntry(lanes currentNodeAutomaticQueueLanes, agentAvailable bool) *currentNodeAutomaticQueueEntry {
	script := lanes[currentNodeAutomaticScriptLane].first
	if agentAvailable {
		agent := lanes[currentNodeAutomaticAgentLane].first
		if agent != nil && (script == nil || agent.order < script.order) {
			return agent
		}
	}
	return script
}
