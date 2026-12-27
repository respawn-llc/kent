package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

const currentEventLogHeaderMaxBytes = 4096

type currentEventLogMode uint8

const (
	currentEventLogAuthoritative currentEventLogMode = iota + 1
	currentEventLogReadOnly
	currentEventLogPersistedSnapshot
)

type currentEventLog struct {
	path               string
	version            int
	firstEventOffset   int64
	lastSequence       int64
	lastCompleteOffset int64
	boundaryIncomplete bool
	committedBoundary  bool
	mode               currentEventLogMode
}

type EventRecordWindow struct {
	Records      []EventRecord
	StartOffset  int64
	EndOffset    int64
	ReachedStart bool
	ReachedEnd   bool
}

func createCurrentEventLog(path string) (_ *currentEventLog, resultErr error) {
	return createCurrentEventLogVersion(path, EventLogVersionV2)
}

func createCurrentEventLogVersion(path string, version int) (_ *currentEventLog, resultErr error) {
	header, err := encodeEventLogHeader(version)
	if err != nil {
		return nil, err
	}
	encoded := make([]byte, 0, len(header)+1)
	encoded = append(encoded, header...)
	encoded = append(encoded, '\n')

	fp, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, fmt.Errorf("create current event log: %w", err)
	}
	defer func() {
		if fp != nil {
			if closeErr := fp.Close(); closeErr != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("close current event log header: %w", closeErr))
			}
		}
	}()
	if _, err := writeAll(fp, encoded); err != nil {
		return nil, err
	}
	if err := fp.Sync(); err != nil {
		return nil, fmt.Errorf("sync current event log header: %w", err)
	}
	if err := fp.Close(); err != nil {
		return nil, fmt.Errorf("close current event log header: %w", err)
	}
	fp = nil

	return &currentEventLog{
		path:             path,
		version:          version,
		firstEventOffset: int64(len(encoded)),
		mode:             currentEventLogAuthoritative,
	}, nil
}

func openCurrentEventLog(
	path string,
	mode currentEventLogMode,
) (_ *currentEventLog, resultErr error) {
	return openCurrentEventLogAtSequence(path, mode, nil)
}

func openCurrentEventLogAtSequence(
	path string,
	mode currentEventLogMode,
	committedSequence *int64,
) (_ *currentEventLog, resultErr error) {
	switch mode {
	case currentEventLogAuthoritative, currentEventLogReadOnly, currentEventLogPersistedSnapshot:
	default:
		return nil, fmt.Errorf("unsupported current event log mode %d", mode)
	}
	var fp *os.File
	var err error
	if mode == currentEventLogPersistedSnapshot {
		fp, err = openRegularSessionFile(path, "current event log")
	} else {
		flags := os.O_RDONLY
		if mode == currentEventLogAuthoritative {
			flags = os.O_RDWR
		}
		fp, err = os.OpenFile(path, flags, 0)
	}
	if err != nil {
		return nil, fmt.Errorf("open current event log: %w", err)
	}
	defer func() {
		if closeErr := fp.Close(); closeErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close current event log: %w", closeErr))
		}
	}()
	info, err := fp.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat current event log: %w", err)
	}
	size := info.Size()
	if size == 0 && mode == currentEventLogPersistedSnapshot && (committedSequence == nil || *committedSequence == 0) {
		return &currentEventLog{
			path:    path,
			version: EventLogVersionV2,
			mode:    mode,
		}, nil
	}
	header, firstEventOffset, err := readCurrentEventLogHeader(fp)
	if err != nil {
		return nil, currentEventLogReadError(mode, err)
	}
	log := &currentEventLog{
		path:              path,
		version:           header.Version,
		firstEventOffset:  firstEventOffset,
		committedBoundary: committedSequence != nil,
		mode:              mode,
	}
	if committedSequence != nil {
		log.lastCompleteOffset, err = committedEventLogEnd(fp, size, firstEventOffset, *committedSequence, header.Version)
		if err != nil {
			return nil, currentEventLogReadError(mode, err)
		}
		log.lastSequence = *committedSequence
		return log, nil
	}
	if mode == currentEventLogAuthoritative {
		size, _, err = repairCurrentEventLogTail(fp, size, firstEventOffset)
		if err != nil {
			return nil, err
		}
	}
	var lastRecord *EventRecord
	lastRecord, log.lastCompleteOffset, log.boundaryIncomplete, err = readLastCurrentEventRecord(fp, size, firstEventOffset)
	if err != nil {
		return nil, currentEventLogReadError(mode, err)
	}
	if lastRecord != nil {
		log.lastSequence = lastRecord.Seq()
	}
	return log, nil
}

func currentEventLogReadError(mode currentEventLogMode, err error) error {
	if mode != currentEventLogPersistedSnapshot {
		return err
	}
	return wrapEventLogMaterializationError(EventLogMaterializationStageReconciliation, false, false, err)
}

func (l *currentEventLog) appendRecords(records []EventRecord) (endOffset int64, resultErr error) {
	if l == nil {
		return 0, fmt.Errorf("current event log is required")
	}
	if l.mode != currentEventLogAuthoritative {
		return 0, fmt.Errorf("read-only current event log cannot append records")
	}
	if len(records) == 0 {
		info, err := os.Stat(l.path)
		if err != nil {
			return 0, fmt.Errorf("stat current event log: %w", err)
		}
		return info.Size(), nil
	}
	expectedSequence := l.lastSequence + 1
	for index, record := range records {
		if record.Seq() != expectedSequence {
			return 0, fmt.Errorf(
				"append current event record %d sequence %d, want %d after persisted sequence %d",
				index,
				record.Seq(),
				expectedSequence,
				l.lastSequence,
			)
		}
		expectedSequence++
	}

	fp, err := os.OpenFile(l.path, os.O_APPEND|os.O_RDWR, 0)
	if err != nil {
		return 0, fmt.Errorf("open current event log for append: %w", err)
	}
	defer func() {
		if closeErr := fp.Close(); closeErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close current event log append: %w", closeErr))
		}
	}()
	header, firstEventOffset, err := readCurrentEventLogHeader(fp)
	if err != nil {
		return 0, err
	}
	if firstEventOffset != l.firstEventOffset {
		return 0, fmt.Errorf(
			"current event log header offset changed from %d to %d",
			l.firstEventOffset,
			firstEventOffset,
		)
	}
	if header.Version != l.version {
		return 0, fmt.Errorf("current event log version changed from %d to %d", l.version, header.Version)
	}
	info, err := fp.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat current event log before append: %w", err)
	}
	currentSize, needsSeparator, err := l.prepareAppendTail(fp, info.Size())
	if err != nil {
		return 0, err
	}

	payload, err := encodeCurrentEventRecordLines(records, needsSeparator, l.version)
	if err != nil {
		return 0, err
	}
	if l.committedBoundary && len(payload) > 16<<20 {
		return 0, errors.New("event-log append exceeds the bounded uncommitted suffix size")
	}
	written, err := writeAll(fp, payload)
	endOffset = currentSize + int64(written)
	if err != nil {
		return endOffset, err
	}
	if err := fp.Sync(); err != nil {
		return endOffset, fmt.Errorf("fsync current event log: %w", err)
	}
	l.lastSequence = records[len(records)-1].Seq()
	l.lastCompleteOffset = endOffset
	return endOffset, nil
}

func (l *currentEventLog) prepareAppendTail(fp *os.File, size int64) (int64, bool, error) {
	if l.committedBoundary {
		end, err := committedEventLogEnd(fp, size, l.firstEventOffset, l.lastSequence, l.version)
		if err != nil {
			return 0, false, err
		}
		if size > end {
			if err := fp.Truncate(end); err != nil {
				return 0, false, fmt.Errorf("discard uncommitted event-log suffix: %w", err)
			}
		}
		info, err := fp.Stat()
		if err != nil {
			return 0, false, err
		}
		if info.Size() != end {
			return 0, false, fmt.Errorf("current event log size changed before append: got %d, want %d", info.Size(), end)
		}
		// The committed boundary already verified both the sequence and the
		// terminating newline. Repair is only for logs without that boundary.
		return end, false, nil
	}
	currentSize, needsSeparator, err := repairCurrentEventLogTail(fp, size, l.firstEventOffset)
	if err != nil {
		return 0, false, err
	}
	lastRecord, _, _, err := readLastCurrentEventRecord(fp, currentSize, l.firstEventOffset)
	if err != nil {
		return 0, false, err
	}
	persistedSequence := int64(0)
	if lastRecord != nil {
		persistedSequence = lastRecord.Seq()
	}
	if persistedSequence != l.lastSequence {
		return 0, false, fmt.Errorf(
			"current event log append sequence authority changed from %d to %d",
			l.lastSequence,
			persistedSequence,
		)
	}
	return currentSize, needsSeparator, nil
}

func (l *currentEventLog) readActiveSegment() (EventRecordWindow, error) {
	var matchErr error
	window, err := l.windows(activeTailReverseChunkBytes).newest(
		func(record EventRecord) bool {
			kind, err := record.Kind()
			if err != nil {
				matchErr = err
				return true
			}
			return IsContextBoundary(kind)
		},
	)
	if err != nil {
		return EventRecordWindow{}, err
	}
	if matchErr != nil {
		return EventRecordWindow{}, matchErr
	}
	return window, nil
}

func (l *currentEventLog) boundedReadSize(actual int64) int64 {
	if (l.committedBoundary || l.mode == currentEventLogPersistedSnapshot) && l.lastCompleteOffset < actual {
		return l.lastCompleteOffset
	}
	return actual
}

func readCurrentEventRecordAtOffset(
	fp *os.File,
	offset int64,
	size int64,
	buffer []byte,
	version int,
) (*EventRecord, int64, error) {
	if offset >= size {
		return nil, size, nil
	}
	var line []byte
	position := offset
	for position < size {
		piece := buffer[:min(int64(len(buffer)), size-position)]
		n, err := fp.ReadAt(piece, position)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, offset, fmt.Errorf("read current event record at byte %d: %w", offset, err)
		}
		piece = piece[:n]
		if newline := bytes.IndexByte(piece, '\n'); newline >= 0 {
			if line == nil {
				line = piece[:newline]
			} else {
				line = append(line, piece[:newline]...)
			}
			record, err := decodeCompleteCurrentEventLine(line, offset, version)
			if err != nil {
				return nil, offset, err
			}
			return &record, position + int64(newline) + 1, nil
		}
		line = append(line, piece...)
		position += int64(n)
		if errors.Is(err, io.EOF) {
			// A record without a newline is readable only at the observed
			// snapshot boundary, not when that boundary disappeared mid-read.
			return nil, size, nil
		}
	}
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return nil, size, nil
	}
	record, err := decodeEventRecordForVersion(version, trimmed)
	if err != nil {
		if json.Valid(trimmed) {
			return nil, size, fmt.Errorf(
				"decode current event record at byte %d: %w",
				offset,
				err,
			)
		}
		return nil, size, nil
	}
	return &record, size, nil
}

func readCurrentEventRecordBeforeOffset(
	fp *os.File,
	endOffset int64,
	firstEventOffset int64,
	version int,
) (*EventRecord, error) {
	line, startOffset, _, err := readPreviousCurrentEventLine(
		fp,
		endOffset,
		firstEventOffset,
	)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(line)) == 0 {
		return nil, nil
	}
	record, err := decodeCompleteCurrentEventLine(line, startOffset, version)
	if err != nil {
		return nil, err
	}
	return &record, nil
}

func decodeCompleteCurrentEventLine(line []byte, offset int64, version int) (EventRecord, error) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return EventRecord{}, fmt.Errorf(
			"current event log contains an empty event line at byte %d",
			offset,
		)
	}
	record, err := decodeEventRecordForVersion(version, trimmed)
	if err != nil {
		return EventRecord{}, fmt.Errorf(
			"decode current event record at byte %d: %w",
			offset,
			err,
		)
	}
	return record, nil
}

func encodeCurrentEventRecordLines(records []EventRecord, needsSeparator bool, version int) ([]byte, error) {
	buffer := bytes.NewBuffer(nil)
	if needsSeparator {
		buffer.WriteByte('\n')
	}
	for _, record := range records {
		line, err := encodeEventRecordForVersion(version, record)
		if err != nil {
			return nil, err
		}
		buffer.Write(line)
		buffer.WriteByte('\n')
	}
	return buffer.Bytes(), nil
}

func repairCurrentEventLogTail(
	fp *os.File,
	size int64,
	firstEventOffset int64,
) (repairedSize int64, needsSeparator bool, resultErr error) {
	if size < firstEventOffset {
		return 0, false, fmt.Errorf(
			"current event log size %d precedes first event offset %d",
			size,
			firstEventOffset,
		)
	}
	if size == firstEventOffset {
		return size, false, nil
	}
	lastByte := [1]byte{}
	if _, err := fp.ReadAt(lastByte[:], size-1); err != nil {
		return 0, false, fmt.Errorf("read current event log tail: %w", err)
	}
	if lastByte[0] == '\n' {
		return size, false, nil
	}
	lastNewline, err := lastNewlineOffset(fp, size)
	if err != nil {
		return 0, false, err
	}
	tailStart := lastNewline + 1
	if tailStart < firstEventOffset {
		return 0, false, fmt.Errorf(
			"current event log tail starts before first event offset: tail=%d first=%d",
			tailStart,
			firstEventOffset,
		)
	}
	tail := make([]byte, size-tailStart)
	if _, err := fp.ReadAt(tail, tailStart); err != nil {
		return 0, false, fmt.Errorf("read current event log tail record: %w", err)
	}
	trimmedTail := bytes.TrimSpace(tail)
	header, _, headerErr := readCurrentEventLogHeader(fp)
	if headerErr != nil {
		return 0, false, headerErr
	}
	if _, err := decodeEventRecordForVersion(header.Version, trimmedTail); err == nil {
		return size, true, nil
	} else if json.Valid(trimmedTail) {
		return 0, false, fmt.Errorf(
			"decode complete current event log tail at byte %d: %w",
			tailStart,
			err,
		)
	}
	if err := fp.Truncate(tailStart); err != nil {
		return 0, false, fmt.Errorf("truncate torn current event log tail: %w", err)
	}
	if err := fp.Sync(); err != nil {
		return tailStart, false, fmt.Errorf("sync repaired current event log: %w", err)
	}
	return tailStart, false, nil
}

func readLastCurrentEventRecord(
	fp *os.File,
	size int64,
	firstEventOffset int64,
) (*EventRecord, int64, bool, error) {
	endOffset := size
	tornTail := false
	for endOffset > firstEventOffset {
		line, startOffset, terminated, err := readPreviousCurrentEventLine(
			fp,
			endOffset,
			firstEventOffset,
		)
		if err != nil {
			return nil, 0, false, err
		}
		if len(bytes.TrimSpace(line)) == 0 {
			if terminated {
				return nil, 0, false, fmt.Errorf(
					"current event log contains an empty event line at byte %d",
					startOffset,
				)
			}
			tornTail = true
			endOffset = startOffset
			continue
		}
		trimmedLine := bytes.TrimSpace(line)
		header, _, headerErr := readCurrentEventLogHeader(fp)
		if headerErr != nil {
			return nil, 0, false, headerErr
		}
		record, err := decodeEventRecordForVersion(header.Version, trimmedLine)
		if err == nil {
			return &record, endOffset, tornTail, nil
		}
		if terminated || json.Valid(trimmedLine) {
			return nil, 0, false, fmt.Errorf(
				"decode current event record at byte %d: %w",
				startOffset,
				err,
			)
		}
		tornTail = true
		endOffset = startOffset
	}
	return nil, firstEventOffset, tornTail, nil
}

func encodeEventRecordForVersion(version int, record EventRecord) ([]byte, error) {
	switch version {
	case EventLogVersionV1:
		return encodeEventRecordV1(record)
	case EventLogVersionV2:
		return encodeEventRecordV2(record)
	default:
		return nil, fmt.Errorf("unsupported event log version %d", version)
	}
}

func decodeEventRecordForVersion(version int, line []byte) (EventRecord, error) {
	switch version {
	case EventLogVersionV1:
		return decodeEventRecordV1(line)
	case EventLogVersionV2:
		return decodeEventRecordV2(line)
	default:
		return EventRecord{}, fmt.Errorf("unsupported event log version %d", version)
	}
}

func readPreviousCurrentEventLine(
	fp io.ReaderAt,
	endOffset int64,
	firstEventOffset int64,
) (line []byte, startOffset int64, terminated bool, err error) {
	return readPreviousCurrentEventLineBuffered(fp, endOffset, firstEventOffset, make([]byte, eventLogScanChunkSize))
}

func readPreviousCurrentEventLineBuffered(fp io.ReaderAt, endOffset, firstEventOffset int64, buffer []byte) (line []byte, startOffset int64, terminated bool, err error) {
	startOffset, lineEnd, terminated, err := previousCurrentEventLineRangeBuffered(
		fp,
		endOffset,
		firstEventOffset,
		buffer,
	)
	if err != nil {
		return nil, 0, false, err
	}
	if lineEnd <= startOffset {
		return nil, startOffset, terminated, nil
	}
	line = make([]byte, lineEnd-startOffset)
	if _, err := fp.ReadAt(line, startOffset); err != nil {
		return nil, 0, false, fmt.Errorf("read current event line: %w", err)
	}
	return line, startOffset, terminated, nil
}

func readCurrentEventLogHeader(fp *os.File) (EventLogHeader, int64, error) {
	info, err := fp.Stat()
	if err != nil {
		return EventLogHeader{}, 0, fmt.Errorf("stat current event log: %w", err)
	}
	readBytes := info.Size()
	if readBytes > currentEventLogHeaderMaxBytes+1 {
		readBytes = currentEventLogHeaderMaxBytes + 1
	}
	if readBytes <= 0 {
		return EventLogHeader{}, 0, fmt.Errorf("current event log header is required")
	}
	buffer := make([]byte, readBytes)
	if _, err := fp.ReadAt(buffer, 0); err != nil {
		return EventLogHeader{}, 0, fmt.Errorf("read current event log header: %w", err)
	}
	newline := bytes.IndexByte(buffer, '\n')
	if newline < 0 {
		if info.Size() > currentEventLogHeaderMaxBytes {
			return EventLogHeader{}, 0, fmt.Errorf(
				"current event log header exceeds %d bytes",
				currentEventLogHeaderMaxBytes,
			)
		}
		return EventLogHeader{}, 0, fmt.Errorf("current event log header is incomplete")
	}
	header, err := decodeEventLogHeader(buffer[:newline])
	if err != nil {
		return EventLogHeader{}, 0, err
	}
	return header, int64(newline + 1), nil
}
