package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/google/uuid"
)

type ForkWebPRecovery func(file WebPArtifact) ([]byte, error)

type sessionReplay struct {
	cursor     RecordCursor
	release    func() error
	first      int64
	cut        int64
	cutOrdinal int
	expired    map[uuid.UUID]WebPArtifact
}

func prepareSessionReplay(
	log MaterializedEventLog,
	targetSeq *int64,
	destinationDir *string,
) (prepared *sessionReplay, resultErr error) {
	parent, err := materializedForkParent(log)
	if err != nil {
		return nil, err
	}
	parent.mutationMu.Lock()
	location := parent.recordLocation()
	release, err := parent.options.records.LockMutation(location)
	if err != nil {
		parent.mutationMu.Unlock()
		return nil, err
	}
	releaseSource := func() error {
		defer parent.mutationMu.Unlock()
		return release()
	}
	var cursor RecordCursor
	defer func() {
		if resultErr == nil && targetSeq == nil && destinationDir != nil {
			// Clone output replay runs in the existing source mutation scope.
			prepared.release = releaseSource
			return
		}
		joinRecordMutationRelease(&resultErr, releaseSource)
		if resultErr != nil && cursor != nil {
			resultErr = errors.Join(resultErr, cursor.Close())
			prepared = nil
		}
	}()
	snapshot, err := log.currentLogForUse()
	if err != nil {
		return nil, err
	}
	meta, err := resolvePersistedSessionMetaForDir(location.Dir, parent.options)
	if err != nil {
		return nil, err
	}
	view, _, err := snapshot.OpenReplaySnapshot(meta.LastSequence)
	if err != nil {
		return nil, err
	}
	cursor, err = view.OpenRecordCursor()
	if err != nil {
		return nil, err
	}
	first, end := cursor.Bounds()
	replay := &sessionReplay{cursor: cursor, first: first, cut: end}
	activeStart := first
	if targetSeq != nil {
		activeStart, err = replay.findCut(*targetSeq)
	} else if destinationDir != nil && meta.ImageStorageLayout != nil {
		activeStart, err = replay.scanActiveBackward(nil)
	}
	if err != nil {
		return nil, err
	}
	if destinationDir == nil || meta.ImageStorageLayout == nil {
		return replay, nil
	}

	var seen map[uuid.UUID]struct{}
	err = replay.walkRange(activeStart, replay.cut, func(record EventRecord) error {
		file, err := eventWebPArtifact(record)
		if err != nil || file == nil {
			return err
		}
		if _, ok := seen[file.ID]; ok {
			return nil
		}
		if seen == nil {
			seen = make(map[uuid.UUID]struct{})
			if err := os.MkdirAll(*destinationDir, 0o755); err != nil {
				return err
			}
		}
		seen[file.ID] = struct{}{}
		err = copyWebPArtifact(location.Dir, *destinationDir, *file)
		var missing *missingSourceWebPError
		if targetSeq == nil || !errors.As(err, &missing) {
			return err
		}
		if replay.expired == nil {
			replay.expired = make(map[uuid.UUID]WebPArtifact)
		}
		replay.expired[file.ID] = *file
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(replay.expired) > 0 {
		if err := replay.requireExpiredWebPs(); err != nil {
			return nil, err
		}
	}
	return replay, nil
}

func (r *sessionReplay) close() (err error) {
	err = r.cursor.Close()
	if r.release != nil {
		joinRecordMutationRelease(&err, r.release)
	}
	return err
}

func (r *sessionReplay) recoverWebPs(destinationDir string, recoverWebP ForkWebPRecovery) error {
	if len(r.expired) == 0 {
		return nil
	}
	if recoverWebP == nil {
		return errors.New("fork missing image recovery scope")
	}
	for id, file := range r.expired {
		data, err := recoverWebP(file)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if err != nil {
			slog.Debug("fork could not recover WebP", "artifact_id", id, "error", err)
			continue
		}
		if !file.Matches(data) {
			slog.Debug("fork WebP differs from saved attachment", "artifact_id", id)
			continue
		}
		if err := installWebP(destinationDir, id, data); err != nil {
			return fmt.Errorf("save recovered fork WebP %s: %w", id, err)
		}
		delete(r.expired, id)
	}
	return nil
}
func (r *sessionReplay) findCut(target int64) (int64, error) {
	if err := r.cursor.SeekRecord(r.first, RecordsForward); err != nil {
		return 0, err
	}
	activeStart, ordinal := r.first, 0
	for {
		item, err := r.cursor.Next()
		if err != nil {
			return 0, err
		}
		if item == nil || item.Record.Seq() > target {
			break
		}
		visible, err := isForkVisibleUserMessage(item.Record)
		if err != nil {
			return 0, err
		}
		if visible {
			ordinal++
		}
		if item.Record.Seq() == target {
			if visible {
				r.cut, r.cutOrdinal = item.Start, ordinal
				return activeStart, nil
			}
			break
		}
		kind, err := item.Record.Kind()
		if err != nil {
			return 0, err
		}
		if IsContextBoundary(kind) {
			activeStart = item.End
		}
	}
	return 0, fmt.Errorf("user message seq %d is out of range", target)
}

func (r *sessionReplay) requireExpiredWebPs() error {
	_, err := r.scanActiveBackward(func(record EventRecord) error {
		file, err := eventWebPArtifact(record)
		if err != nil || file == nil {
			return err
		}
		if _, missing := r.expired[file.ID]; missing {
			return fmt.Errorf("active Session is missing WebP artifact %s: %w", file.ID, os.ErrNotExist)
		}
		return nil
	})
	return err
}

func (r *sessionReplay) scanActiveBackward(visit func(EventRecord) error) (int64, error) {
	_, end := r.cursor.Bounds()
	if err := r.cursor.SeekRecord(end, RecordsBackward); err != nil {
		return 0, err
	}
	for {
		item, err := r.cursor.Next()
		if err != nil || item == nil {
			return r.first, err
		}
		kind, err := item.Record.Kind()
		if err != nil {
			return 0, err
		}
		if IsContextBoundary(kind) {
			return item.End, nil
		}
		if visit != nil {
			if err := visit(item.Record); err != nil {
				return 0, err
			}
		}
	}
}

func (r *sessionReplay) walk(visit func(EventRecord) error) error {
	return r.walkRange(r.first, r.cut, visit)
}

func (r *sessionReplay) walkRange(start, end int64, visit func(EventRecord) error) error {
	if start == end {
		return nil
	}
	if err := r.cursor.SeekRecord(start, RecordsForward); err != nil {
		return err
	}
	for next := start; next < end; {
		item, err := r.cursor.Next()
		if err != nil {
			return err
		}
		if item == nil || item.End > end {
			return fmt.Errorf("Session replay did not reach its recorded cut at byte %d", end)
		}
		if err := visit(item.Record); err != nil {
			return err
		}
		next = item.End
	}
	return nil
}
