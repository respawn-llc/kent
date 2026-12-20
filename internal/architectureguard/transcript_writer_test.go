package architectureguard

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTranscriptWriterOwnership(t *testing.T) {
	for _, tc := range []struct {
		dir, code string
		allowed   bool
	}{
		{"server/agentruntime", `func (e *Engine) applySteering() { w := e.eventLog.BorrowTranscriptWriter(); defer w.Release() }`, true},
		{"server/agentruntime", `func (e *Engine) bypass() { e.eventLog.BorrowTranscriptWriter() }`, false},
		{"server/agentruntime", `func (e *Engine) bypass() { l, _ := e.store.MaterializeEventLog(); borrow := l.BorrowTranscriptWriter; borrow() }`, false},
		{"server/agentruntime", `func (e *Other) applySteering() { e.log.BorrowTranscriptWriter() }`, false},
		{"server/other", `func (e *Engine) applySteering() { e.log.BorrowTranscriptWriter() }`, false},
		{"server/other", `var borrow = session.MaterializedEventLog.BorrowTranscriptWriter`, false},
		{"server/other", `func write(log Log) { log.AppendGeneratedRecoveredWarning("text") }`, false},
		{"server/sessionruntime", `func appendRecoveredWarning() { store.AppendGeneratedRecoveredWarning("text") }`, true},
		{"server/sessionruntime", `var bypass = appendRecoveredWarning`, false},
		{"server/sessionruntime", `func (a *Authority) buildAgentResource() { appendRecoveredWarning() }`, true},
		{"server/sessionstore", `func bypass() { snapshot.PrepareAppend(records) }`, false},
		{"server/sessionstore", `func bypass() { log.appendRecordInputsAtomic(inputs, nil) }`, false},
		{"server/sessionstore", `func bypass() { log.appendRecords(records) }`, false},
		{"server/sessionstore", `func bypass() { replay := log.appendReplayRecords; replay(records) }`, false},
		{"server/sessionstore", `func streamChildFromParent() { replay(log.appendReplayRecords) }`, true},
		{"server/other", `func read(store Store) { l, _ := store.MaterializeEventLog(); l.ReadRecentRecords(1) }`, true},
	} {
		t.Run(tc.code, func(t *testing.T) {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, tc.dir), 0o700); err != nil {
				t.Fatal(err)
			}
			writeGuardFixture(t, root, filepath.Join(tc.dir, "fixture.go"), "package fixture\n"+tc.code)
			if err := CheckTranscriptWriterOwnership(root); (err == nil) != tc.allowed {
				t.Fatalf("allowed=%t, err=%v", tc.allowed, err)
			}
		})
	}
}
