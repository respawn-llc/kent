package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

func (l *currentEventLog) windows(chunkBytes int64) recordWindows {
	return recordWindows{open: func() (RecordCursor, error) { return l.openRecordCursor(chunkBytes) }}
}

func (l *currentEventLog) openRecordCursor(chunkBytes int64) (RecordCursor, error) {
	if l == nil {
		return nil, errors.New("current event log is required")
	}
	if chunkBytes <= 0 {
		chunkBytes = activeTailReverseChunkBytes
	}
	fp, err := openRegularSessionFile(l.path, "current event log")
	if err != nil {
		return nil, fmt.Errorf("open current event log: %w", err)
	}
	c := &fileRecordCursor{file: fp, first: l.firstEventOffset, version: l.version, chunkBytes: chunkBytes}
	info, err := fp.Stat()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("stat current event log: %w", err), c.Close())
	}
	c.end = l.boundedReadSize(info.Size())
	return c, nil
}

type fileRecordCursor struct {
	file                             *os.File
	first, end, position, chunkBytes int64
	version                          int
	direction                        RecordDirection
	adjacent                         *int64
	readBuffer                       []byte
	reverseBuffer                    [eventLogScanChunkSize]byte
}

func (c *fileRecordCursor) Bounds() (int64, int64) { return c.first, c.end }

func (c *fileRecordCursor) Close() error {
	if err := c.file.Close(); err != nil {
		return fmt.Errorf("close current event log read: %w", err)
	}
	return nil
}

func (c *fileRecordCursor) SeekRecord(offset int64, direction RecordDirection) error {
	c.position, c.direction, c.adjacent = offset, direction, nil
	var adjacent *EventRecord
	var err error
	switch {
	case direction == RecordsForward && offset > c.first:
		adjacent, err = readCurrentEventRecordBeforeOffset(c.file, offset, c.first, c.version)
		if err == nil && adjacent == nil {
			return fmt.Errorf("current event log cursor %d has no preceding boundary record", offset)
		}
	case direction == RecordsBackward && offset < c.end:
		adjacent, _, err = c.readAt(offset)
		if err == nil && adjacent == nil {
			return fmt.Errorf("current event log cursor %d does not identify a complete newer record", offset)
		}
	}
	if err == nil && adjacent != nil {
		c.adjacent = new(adjacent.Seq())
	}
	return err
}

func (c *fileRecordCursor) readAt(offset int64) (*EventRecord, int64, error) {
	if c.readBuffer == nil {
		c.readBuffer = make([]byte, min(c.chunkBytes, c.end-c.first))
	}
	return readCurrentEventRecordAtOffset(c.file, offset, c.end, c.readBuffer, c.version)
}

func (c *fileRecordCursor) Next() (*PositionedRecord, error) {
	if c.direction == RecordsBackward {
		return c.previous()
	}
	if c.position >= c.end {
		return nil, nil
	}
	record, next, err := c.readAt(c.position)
	if err != nil || record == nil {
		return nil, err
	}
	sequence := record.Seq()
	if c.adjacent != nil && sequence <= *c.adjacent {
		return nil, fmt.Errorf("current event record sequence regressed at byte %d: previous=%d current=%d", c.position, *c.adjacent, sequence)
	}
	item := &PositionedRecord{Record: *record, Start: c.position, End: next}
	c.adjacent, c.position = &sequence, next
	return item, nil
}

func (c *fileRecordCursor) previous() (*PositionedRecord, error) {
	for c.position > c.first {
		line, start, terminated, err := readPreviousCurrentEventLineBuffered(c.file, c.position, c.first, c.reverseBuffer[:])
		if err != nil {
			return nil, err
		}
		record, err := decodeCompleteCurrentEventLine(line, start, c.version)
		if err != nil {
			trimmed := bytes.TrimSpace(line)
			if !terminated && c.position == c.end && (len(trimmed) == 0 || !json.Valid(trimmed)) {
				c.position = start
				continue
			}
			return nil, err
		}
		sequence := record.Seq()
		if c.adjacent != nil && sequence >= *c.adjacent {
			return nil, fmt.Errorf("current event record sequence regressed across byte %d: older=%d newer=%d", c.position, sequence, *c.adjacent)
		}
		item := &PositionedRecord{Record: record, Start: start, End: c.position}
		c.adjacent, c.position = &sequence, start
		return item, nil
	}
	return nil, nil
}
