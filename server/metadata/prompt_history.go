package metadata

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"core/server/metadata/sqlitegen"
	"core/shared/serverapi"
)

type PromptHistoryEntry struct {
	SessionID string
	Text      string
	CreatedAt time.Time
}

func (s *Store) ReadPromptHistory(ctx context.Context, sessionID string) ([]string, error) {
	if s == nil || s.queries == nil {
		return nil, errors.New("metadata store is required")
	}
	history, err := s.queries.ListSessionPromptHistoryText(ctx, sqlitegen.ListSessionPromptHistoryTextParams{
		SessionID:  sessionID,
		MaxEntries: serverapi.SessionPromptHistoryMaxEntries,
	})
	if err != nil {
		return nil, fmt.Errorf("list prompt history: %w", err)
	}
	return history, nil
}

func (s *Store) RecordPromptHistoryEntry(ctx context.Context, entry PromptHistoryEntry) error {
	if s == nil || s.queries == nil {
		return errors.New("metadata store is required")
	}
	normalized := normalizePromptHistoryEntry(entry)
	err := s.queries.InsertSessionPromptHistoryEntry(ctx, sqlitegen.InsertSessionPromptHistoryEntryParams{
		SessionID:       normalized.SessionID,
		Text:            normalized.Text,
		CreatedAtUnixMs: normalized.CreatedAt.UTC().UnixMilli(),
	})
	if err != nil {
		return fmt.Errorf("insert prompt history: %w", err)
	}
	return nil
}

func normalizePromptHistoryEntry(entry PromptHistoryEntry) PromptHistoryEntry {
	normalized := PromptHistoryEntry{
		SessionID: strings.TrimSpace(entry.SessionID),
		Text:      entry.Text,
		CreatedAt: entry.CreatedAt,
	}
	if normalized.CreatedAt.IsZero() {
		normalized.CreatedAt = time.Now().UTC()
	}
	return normalized
}
