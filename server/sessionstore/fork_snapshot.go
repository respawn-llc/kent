package session

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/google/uuid"
)

type sessionReplay struct {
	cursor     RecordCursor
	release    func() error
	first      int64
	cut        int64
	cutOrdinal int
	missing    map[uuid.UUID]WebPArtifact
}

func prepareSessionReplay(
	log MaterializedEventLog,
	targetSeq *int64,
	destinationDir string,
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
		if resultErr == nil && targetSeq == nil {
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
	record, err := ResolvePersistedSessionRecord(context.Background(), parent.options.resolver, location.SessionID)
	if err != nil {
		return nil, err
	}
	if err := validatePersistedSessionDir(location.Dir, record.SessionDir); err != nil {
		return nil, err
	}
	view, _, err := snapshot.OpenReplaySnapshot(record.Meta.LastSequence)
	if err != nil {
		return nil, err
	}
	cursor, err = view.OpenRecordCursor()
	if err != nil {
		return nil, err
	}
	first, end := cursor.Bounds()
	replay := &sessionReplay{cursor: cursor, first: first, cut: end}
	var files map[uuid.UUID]WebPArtifact
	if record.Meta.ImageStorageLayout != nil {
		files = make(map[uuid.UUID]WebPArtifact)
	}
	if targetSeq != nil {
		err = replay.findCut(*targetSeq, files)
	} else if files != nil {
		err = replay.collectCloneWebPs(files)
	}
	if err != nil {
		return nil, err
	}
	if len(files) > 0 {
		if err := os.MkdirAll(destinationDir, 0o755); err != nil {
			return nil, err
		}
	}
	for id, file := range files {
		err := copyWebPArtifact(location.Dir, destinationDir, file)
		if err == nil {
			continue
		}
		var missing *missingSourceWebPError
		if !errors.As(err, &missing) {
			return nil, err
		}
		if targetSeq == nil {
			// An interrupted clone can already have this attachment.
			if _, err := readWebP(destinationDir, file); err == nil {
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("read clone WebP %s: %w", id, err)
			}
		}
		if replay.missing == nil {
			replay.missing = make(map[uuid.UUID]WebPArtifact)
		}
		replay.missing[id] = file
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

func (r *sessionReplay) recoverWebPs(destinationDir string, recoverOriginal WebPRecovery) error {
	for id, file := range r.missing {
		data, err := recoverWebP(destinationDir, file, recoverOriginal)
		if err != nil {
			return err
		}
		if data != nil {
			delete(r.missing, id)
		}
	}
	return nil
}
func (r *sessionReplay) findCut(target int64, files map[uuid.UUID]WebPArtifact) error {
	if err := r.cursor.SeekRecord(r.first, RecordsForward); err != nil {
		return err
	}
	ordinal := 0
	for {
		item, err := r.cursor.Next()
		if err != nil {
			return err
		}
		if item == nil || item.Record.Seq() > target {
			break
		}
		visible, err := isForkVisibleUserMessage(item.Record)
		if err != nil {
			return err
		}
		if visible {
			ordinal++
		}
		if item.Record.Seq() == target {
			if visible {
				r.cut, r.cutOrdinal = item.Start, ordinal
				return nil
			}
			break
		}
		if files != nil {
			kind, err := item.Record.Kind()
			if err != nil {
				return err
			}
			if IsContextBoundary(kind) {
				clear(files)
			} else if err := collectReplayWebP(files, item.Record); err != nil {
				return err
			}
		}
	}
	return fmt.Errorf("user message seq %d is out of range", target)
}

func (r *sessionReplay) collectCloneWebPs(files map[uuid.UUID]WebPArtifact) error {
	if err := r.cursor.SeekRecord(r.cut, RecordsBackward); err != nil {
		return err
	}
	for {
		item, err := r.cursor.Next()
		if err != nil || item == nil {
			return err
		}
		kind, err := item.Record.Kind()
		if err != nil {
			return err
		}
		if IsContextBoundary(kind) {
			return nil
		}
		if err := collectReplayWebP(files, item.Record); err != nil {
			return err
		}
	}
}

func collectReplayWebP(files map[uuid.UUID]WebPArtifact, record EventRecord) error {
	file, err := eventWebPArtifact(record)
	if file != nil {
		files[file.ID] = *file
	}
	return err
}

func (r *sessionReplay) walk(visit func(EventRecord) error) error {
	if r.first == r.cut {
		return nil
	}
	if err := r.cursor.SeekRecord(r.first, RecordsForward); err != nil {
		return err
	}
	for next := r.first; next < r.cut; {
		item, err := r.cursor.Next()
		if err != nil {
			return err
		}
		if item == nil || item.End > r.cut {
			return fmt.Errorf("Session replay did not reach its recorded cut at byte %d", r.cut)
		}
		if err := visit(item.Record); err != nil {
			return err
		}
		next = item.End
	}
	return nil
}
