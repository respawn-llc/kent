package sessiontest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"

	"core/server/sessionstore"
)

func NewMemoryRecordStorage(version int) session.RecordStorage {
	first, err := session.EventLogHeaderSize(version)
	if err != nil {
		panic(err)
	}
	return &memoryRecords{version: version, first: first, sessions: make(map[string]*memoryHistory)}
}

type memoryRecords struct {
	version  int
	first    int64
	mu       sync.RWMutex
	sessions map[string]*memoryHistory
}

type memoryHistory struct {
	write sync.Mutex
	mu    sync.RWMutex
	head  memorySnapshot
}

func (m *memoryRecords) Initialize(location session.RecordLocation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.sessions[location.SessionID]; exists {
		return os.ErrExist
	}
	history := new(memoryHistory)
	history.head = memorySnapshot{owner: history, version: m.version, first: m.first}
	m.sessions[location.SessionID] = history
	return nil
}

func (m *memoryRecords) InstallCreation(_ context.Context, creation session.RecordCreation) error {
	if creation.IsClone() {
		return errors.New("clone creation requires the file record fixture")
	}
	location := creation.Location()
	if err := os.MkdirAll(location.Dir, 0o755); err != nil {
		return err
	}
	if location.Revision == 0 {
		if err := m.Initialize(location); !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	_, err := m.OpenSnapshot(location)
	return err
}

func (m *memoryRecords) history(id string) (*memoryHistory, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if records, ok := m.sessions[id]; ok {
		return records, nil
	}
	return nil, fmt.Errorf("open records for Session %s: %w", id, os.ErrNotExist)
}

func (m *memoryRecords) Materialize(store *session.Store) (session.MutableRecordSnapshot, error) {
	meta := store.Meta()
	return m.snapshot(meta.SessionID, meta.LastSequence)
}

func (m *memoryRecords) LockMutation(location session.RecordLocation) (func() error, error) {
	history, err := m.history(location.SessionID)
	if err != nil {
		return nil, err
	}
	history.write.Lock()
	return func() error {
		history.write.Unlock()
		return nil
	}, nil
}

func (m *memoryRecords) OpenSnapshot(location session.RecordLocation) (session.RecordSnapshot, error) {
	return m.snapshot(location.SessionID, location.Revision)
}

func (m *memoryRecords) snapshot(id string, revision int64) (memorySnapshot, error) {
	history, err := m.history(id)
	if err != nil {
		return memorySnapshot{}, err
	}
	history.mu.RLock()
	head := history.head
	history.mu.RUnlock()
	return head.atRevision(revision)
}

type memorySnapshot struct {
	owner   *memoryHistory
	version int
	first   int64
	records []session.EventRecord
	ends    []int64
}

func (s memorySnapshot) Version() int    { return s.version }
func (s memorySnapshot) Revision() int64 { return int64(len(s.records)) }

func (s memorySnapshot) atRevision(revision int64) (memorySnapshot, error) {
	if revision < 0 || revision > s.Revision() {
		return memorySnapshot{}, fmt.Errorf("committed event sequence %d is unavailable", revision)
	}
	s.records = s.records[:revision]
	s.ends = s.ends[:revision]
	return s, nil
}

func (s memorySnapshot) offset(index int) int64 {
	if index == 0 {
		return s.first
	}
	return s.ends[index-1]
}

func (s memorySnapshot) PrepareAppend(records []session.EventRecord) (session.RecordAppendCandidate, error) {
	prepared := make([]session.EventRecord, len(records))
	end := s.offset(len(s.records))
	ends := make([]int64, len(records))
	for i, record := range records {
		stored, size, err := session.PrepareStoredEventRecord(s.version, record)
		if err != nil {
			return session.RecordAppendCandidate{}, err
		}
		prepared[i] = stored
		end += size
		ends[i] = end
	}
	s.records = append(s.records, prepared...)
	s.ends = append(s.ends, ends...)
	return session.RecordAppendCandidate{Snapshot: s, EndOffset: end, Publish: func() {
		s.owner.mu.Lock()
		defer s.owner.mu.Unlock()
		s.owner.head = s
	}}, nil
}

func (s memorySnapshot) Relocated(string) session.MutableRecordSnapshot { return s }

func (s memorySnapshot) OpenReplaySnapshot(revision int64) (session.RecordSnapshot, int64, error) {
	view, err := s.atRevision(revision)
	return view, s.first, err
}

func (s memorySnapshot) index(offset int64) (int, error) {
	index := sort.Search(len(s.records), func(i int) bool { return s.offset(i) >= offset })
	if s.offset(index) != offset {
		return 0, fmt.Errorf("byte cursor %d is not an event boundary", offset)
	}
	return index, nil
}

func (s memorySnapshot) OpenRecordCursor() (session.RecordCursor, error) {
	return &memoryRecordCursor{snapshot: s}, nil
}

type memoryRecordCursor struct {
	snapshot  memorySnapshot
	position  int
	direction session.RecordDirection
}

func (c *memoryRecordCursor) Bounds() (int64, int64) {
	return c.snapshot.first, c.snapshot.offset(len(c.snapshot.records))
}

func (*memoryRecordCursor) Close() error { return nil }

func (c *memoryRecordCursor) SeekRecord(offset int64, direction session.RecordDirection) error {
	position, err := c.snapshot.index(offset)
	if err == nil {
		c.position, c.direction = position, direction
	}
	return err
}

func (c *memoryRecordCursor) Next() (*session.PositionedRecord, error) {
	index := c.position
	if c.direction == session.RecordsBackward {
		index--
	}
	if index < 0 || index >= len(c.snapshot.records) {
		return nil, nil
	}
	record, _, err := session.PrepareStoredEventRecord(c.snapshot.version, c.snapshot.records[index])
	if err != nil {
		return nil, err
	}
	c.position = index
	if c.direction == session.RecordsForward {
		c.position++
	}
	return &session.PositionedRecord{Record: record, Start: c.snapshot.offset(index), End: c.snapshot.offset(index + 1)}, nil
}
