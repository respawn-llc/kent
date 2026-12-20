package session

import (
	"errors"
	"fmt"
	"slices"
)

type recordWindows struct {
	open func() (RecordCursor, error)
}

func windowsFor(snapshot RecordSnapshot) recordWindows {
	return recordWindows{open: snapshot.OpenRecordCursor}
}

func (w recordWindows) newest(match func(EventRecord) bool) (EventRecordWindow, error) {
	return w.read(nil, RecordsBackward, nil, match)
}

func (w recordWindows) backward(end int64, match func(EventRecord) bool) (EventRecordWindow, error) {
	return w.read(&end, RecordsBackward, nil, match)
}

func (w recordWindows) forward(start int64, match func(EventRecord) bool) (EventRecordWindow, error) {
	return w.read(&start, RecordsForward, nil, match)
}

func (w recordWindows) recent(count int) (EventRecordWindow, error) {
	return w.read(nil, RecordsBackward, &count, nil)
}

func (w recordWindows) read(offset *int64, direction RecordDirection, count *int, match func(EventRecord) bool) (_ EventRecordWindow, resultErr error) {
	cursor, err := w.open()
	if err != nil {
		return EventRecordWindow{}, err
	}
	defer func() {
		resultErr = errors.Join(resultErr, cursor.Close())
	}()
	first, end := cursor.Bounds()
	window := EventRecordWindow{StartOffset: first, EndOffset: end, ReachedStart: true, ReachedEnd: true}
	if count != nil && (*count <= 0 || first == end) {
		return window, nil
	}
	position := end
	if offset != nil {
		position = *offset
	}
	if direction == RecordsForward {
		if position <= 0 {
			position = first
		}
		if position >= first && position >= end {
			return EventRecordWindow{StartOffset: end, EndOffset: end, ReachedStart: end == first, ReachedEnd: true}, nil
		}
	} else {
		position = min(position, end)
	}
	if position < first {
		return EventRecordWindow{}, fmt.Errorf("current event log cursor %d precedes first event offset %d", position, first)
	}
	if direction == RecordsForward {
		window.StartOffset = position
		window.ReachedStart = position == first
	} else {
		window.EndOffset = position
		window.ReachedEnd = position == end
		if position == first {
			return window, nil
		}
	}
	if err := cursor.SeekRecord(position, direction); err != nil {
		return EventRecordWindow{}, err
	}
	for {
		item, err := cursor.Next()
		if err != nil {
			return EventRecordWindow{}, err
		}
		if item == nil {
			break
		}
		if direction == RecordsForward && len(window.Records) > 0 && match != nil && match(item.Record) {
			window.EndOffset = item.Start
			window.ReachedEnd = false
			break
		}
		window.Records = append(window.Records, item.Record)
		if direction == RecordsBackward {
			window.StartOffset = item.Start
			window.ReachedStart = item.Start == first
			if count != nil && len(window.Records) == *count {
				if !window.ReachedStart {
					older, err := cursor.Next()
					if err != nil {
						return EventRecordWindow{}, err
					}
					if older == nil {
						return EventRecordWindow{}, fmt.Errorf("recent current event window at byte %d has no preceding boundary record", item.Start)
					}
				}
				break
			}
			if match != nil && match(item.Record) {
				break
			}
		}
	}
	if direction == RecordsBackward {
		slices.Reverse(window.Records)
	}
	return window, nil
}
