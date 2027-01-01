package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"core/shared/runtimeids"
)

func TestHistoricalWorkflowRejectsInvalidTaskIDs(t *testing.T) {
	for _, raw := range []string{
		"task-1", "task-aaaaaaaa-aaaa-1aaa-8aaa-aaaaaaaaaaaa",
		"task-AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA", "task-task-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		"task- aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "task-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa ",
	} {
		var node CompactionCurrentNode
		if err := json.Unmarshal([]byte(fmt.Sprintf(`{"task_id":%q,"node_id":"node"}`, raw)), &node); err == nil {
			t.Errorf("accepted invalid continuing task %q", raw)
		}
		key := "workflow-current-node/" + raw + "/node/branch/review"
		if got := StoredWorkflowAssignmentIdentity(&key); got == nil || *got != key {
			t.Errorf("resolved invalid assignment %q", key)
		}
	}
}

func TestHistoricalWorkflowAssignmentSources(t *testing.T) {
	task := runtimeids.NewTaskID().String()
	stored := "workflow-current-node/task-" + task + "/node"
	want := "workflow-current-node/" + task + "/node"
	for _, version := range []int{EventLogVersionV1, EventLogVersionV2} {
		line := fmt.Sprintf(`{"seq":1,"kind":"generation_context","payload":{"before_summary":[
			{"role":"developer","message_type":"workflow_mode","content":%[1]q,"source_path":%[1]q},
			{"role":"developer","message_type":"agents.md","content":%[1]q,"source_path":%[1]q}]}}`, stored)
		record, err := decodeEventRecordForVersion(version, []byte(line))
		if err != nil {
			t.Fatal(err)
		}
		payload, err := record.Payload()
		if err != nil {
			t.Fatal(err)
		}
		messages := payload.(GenerationContextRecord).BeforeSummary
		if *messages[0].SourcePath != want || *messages[0].Content != stored || *messages[1].SourcePath != stored {
			t.Fatalf("unexpected assignment projection: %+v", messages)
		}
		line = fmt.Sprintf(`{"seq":2,"kind":"history_replaced","payload":{"engine":"remote","mode":"workflow_post_completion","items":[
			{"type":"message","role":"developer","message_type":"workflow_mode","source_path":%[1]q,"content":%[1]q,
			"raw":{"type":"message","role":"developer","content":[{"type":"input_text","text":%[1]q}]}}]}}`, stored)
		record, err = decodeEventRecordForVersion(version, []byte(line))
		if err != nil {
			t.Fatal(err)
		}
		payload, err = record.Payload()
		if err != nil {
			t.Fatal(err)
		}
		item := payload.(HistoryReplacementRecord).Items[0]
		if *item.SourcePath != want || *item.Content != stored {
			t.Fatalf("unexpected history assignment: %+v", item)
		}
	}
}

func TestHistoricalWorkflowCompactionReopenAndFork(t *testing.T) {
	store := newSessionTestStore(t)
	seed := materializedForkEventLog(t, store)
	path := filepath.Join(store.Dir(), eventsFile)
	header, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Commit sequence 1 before installing the historical event at that revision.
	appendForkTestRecords(t, seed, 1, 0)
	task := runtimeids.NewTaskID()
	line := fmt.Sprintf(`{"seq":1,"kind":"history_replaced","payload":{"engine":"remote","mode":"workflow_post_completion","compaction_number":1,"committed_entry_start":1,"compacted_output":{"summary":[{"type":"compaction","encrypted_content":"checkpoint","raw":{"type":"compaction","encrypted_content":"checkpoint"}}],"continuing_current_node":{"task_id":"task-%s","node_id":"node","transition_branch_key":"review"}}}}`, task)
	original := append(header, line+"\n"...)
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	log := materializedForkEventLog(t, mustOpenSessionTestStore(t, store))
	check := func(log MaterializedEventLog) {
		t.Helper()
		window, err := log.ReadRecentRecords(1)
		if err != nil {
			t.Fatal(err)
		}
		if len(window.Records) != 1 {
			t.Fatalf("expected one compaction, got %d records", len(window.Records))
		}
		payload, err := window.Records[0].Payload()
		if err != nil {
			t.Fatal(err)
		}
		node := payload.(HistoryReplacementRecord).CompactedOutput.ContinuingCurrentNode
		if node.TaskID != task || node.NodeID != "node" || node.TransitionBranchKey == nil || *node.TransitionBranchKey != "review" {
			t.Fatalf("restored node = %+v", node)
		}
	}
	check(log)
	appendForkTestRecords(t, log, 1, 0)
	fork, _, err := ForkAtUserMessage(log, 2, "fork", testSessionCategory, ForkThinking{Desired: "medium"})
	if err != nil {
		t.Fatal(err)
	}
	check(materializedForkEventLog(t, fork))
	after, err := os.ReadFile(path)
	if err != nil || !bytes.HasPrefix(after, original) {
		t.Fatalf("historical bytes changed: %v", err)
	}
}
