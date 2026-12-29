package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// RecordLocation identifies a Session's records and their committed boundary.
type RecordLocation struct {
	SessionID string
	Dir       string
	Revision  int64
}

// RecordSnapshot is an independently bounded view of committed records.
type RecordSnapshot interface {
	OpenRecordCursor() (RecordCursor, error)
}

type RecordDirection bool

const (
	RecordsForward  RecordDirection = false
	RecordsBackward RecordDirection = true
)

type PositionedRecord struct {
	Record     EventRecord
	Start, End int64
}

// RecordCursor reads within one opened snapshot. Next returns nil at the
// exhaustion of the selected direction.
type RecordCursor interface {
	Bounds() (first, end int64)
	SeekRecord(offset int64, direction RecordDirection) error
	Next() (*PositionedRecord, error)
	Close() error
}

// MutableRecordSnapshot prepares a candidate against its current boundary.
// Only the metadata receipt authorizes publishing that candidate.
type MutableRecordSnapshot interface {
	RecordSnapshot
	Version() int
	Revision() int64
	PrepareAppend(RecordBatch) (RecordAppendCandidate, error)
	Relocated(string) MutableRecordSnapshot
	OpenReplaySnapshot(revision int64) (RecordSnapshot, int64, error)
}

// RecordBatch keeps admitted records private until storage has prepared the append.
type RecordBatch struct {
	records []EventRecord
}

func (b RecordBatch) Len() int { return len(b.records) }

func (b RecordBatch) StoredRecord(version, index int) (EventRecord, int64, error) {
	return roundTripRecord(version, b.records[index])
}

type RecordAppendCandidate struct {
	Snapshot  MutableRecordSnapshot
	EndOffset int64
	Publish   func()
}

// EventLogHeaderSize returns the byte offset after the versioned header line.
func EventLogHeaderSize(version int) (int64, error) {
	line, err := encodeEventLogHeader(version)
	return int64(len(line) + 1), err
}

// PrepareStoredEventRecord returns the record as read back from its versioned
// encoding and the length of its complete record line.
func PrepareStoredEventRecord(version int, record EventRecord) (EventRecord, int64, error) {
	normalized, err := newEventRecord(record.seq, record.stepID, record.payload, record.committedAtUnixMs)
	if err != nil {
		return EventRecord{}, 0, err
	}
	return roundTripRecord(version, normalized)
}

func roundTripRecord(version int, record EventRecord) (EventRecord, int64, error) {
	line, err := encodeEventRecordForVersion(version, record)
	if err != nil {
		return EventRecord{}, 0, err
	}
	stored, err := decodeEventRecordForVersion(version, line)
	return stored, int64(len(line) + 1), err
}

// RecordStorage owns Session record preparation and snapshot construction.
// Production uses fileRecordStorage; explicit fixture construction may inject
// an owner that stores only typed records.
type RecordStorage interface {
	Initialize(RecordLocation) error
	InstallCreation(context.Context, RecordCreation) error
	Materialize(*Store) (MutableRecordSnapshot, error)
	LockMutation(RecordLocation) (release func() error, err error)
	OpenSnapshot(RecordLocation) (RecordSnapshot, error)
}

// RecordCreation carries the committed inputs required to install records for
// a planned Session. The original plan still controls clone replay.
type RecordCreation struct {
	plan   CreationPlan
	record PersistedSessionRecord
	source *MaterializedEventLog
	opts   storeOptions
}

func (c RecordCreation) Location() RecordLocation {
	return recordLocationFor(c.record)
}

func (c RecordCreation) IsClone() bool {
	return c.source != nil
}

type fileRecordStorage struct{}

func FileRecordStorage() RecordStorage { return fileRecordStorage{} }

func (fileRecordStorage) Initialize(location RecordLocation) error {
	fp, err := os.OpenFile(filepath.Join(location.Dir, eventsFile), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("initialize events file: %w", err)
	}
	if err := fp.Close(); err != nil {
		return fmt.Errorf("close initialized events file: %w", err)
	}
	return initializeEventLogPersistenceLock(location.Dir)
}

func (fileRecordStorage) LockMutation(location RecordLocation) (func() error, error) {
	lock, path, err := acquireEventLogPersistenceLock(location.Dir)
	if err != nil {
		return nil, err
	}
	return func() (err error) {
		joinEventLogPersistenceLockRelease(&err, lock, path)
		return err
	}, nil
}

func (fileRecordStorage) OpenSnapshot(location RecordLocation) (RecordSnapshot, error) {
	log, err := openCommittedEventLog(filepath.Join(location.Dir, eventsFile), currentEventLogPersistedSnapshot, location.Revision)
	if err != nil {
		return nil, err
	}
	return fileRecordSnapshot{*log}, nil
}

type fileRecordSnapshot struct{ currentEventLog }

func (s fileRecordSnapshot) Version() int    { return s.version }
func (s fileRecordSnapshot) Revision() int64 { return s.lastSequence }

func (s fileRecordSnapshot) OpenRecordCursor() (RecordCursor, error) {
	return s.openRecordCursor(activeTailReverseChunkBytes)
}

func (s fileRecordSnapshot) PrepareAppend(batch RecordBatch) (RecordAppendCandidate, error) {
	end, err := s.appendRecords(batch.records)
	return RecordAppendCandidate{Snapshot: s, EndOffset: end}, err
}

func (s fileRecordSnapshot) Relocated(dir string) MutableRecordSnapshot {
	s.path = filepath.Join(dir, eventsFile)
	return s
}

func (s fileRecordSnapshot) OpenReplaySnapshot(revision int64) (RecordSnapshot, int64, error) {
	log, err := openCommittedEventLog(s.path, currentEventLogReadOnly, revision)
	if err != nil {
		return nil, 0, err
	}
	return fileRecordSnapshot{*log}, log.firstEventOffset, nil
}

func (s *Store) recordLocationLocked() RecordLocation {
	return RecordLocation{SessionID: s.meta.SessionID, Dir: s.sessionDir, Revision: s.meta.LastSequence}
}

func recordLocationFor(record PersistedSessionRecord) RecordLocation {
	return RecordLocation{SessionID: record.Meta.SessionID, Dir: record.SessionDir, Revision: record.Meta.LastSequence}
}

func (s *Store) recordLocation() RecordLocation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recordLocationLocked()
}

func (c RecordAppendCandidate) publish() {
	if c.Publish != nil {
		c.Publish()
	}
}

func joinRecordMutationRelease(resultErr *error, release func() error) {
	if err := release(); err != nil {
		*resultErr = errors.Join(*resultErr, err)
	}
}
