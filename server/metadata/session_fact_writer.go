package metadata

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"core/server/metadata/sqlitegen"
	"core/server/sessionstore"
	"core/shared/textutil"
)

type sessionFactChanges uint16

const (
	sessionIdentity sessionFactChanges = 1 << iota
	sessionLaunchVisibility
	sessionSequence
	sessionModelRequestCount
	sessionFirstPromptPreview
	sessionConversationEstablished
	sessionUsage
	sessionRecency
	sessionSettings
	sessionWorktreeSwitchReminder
	sessionContract
	sessionLockedTools
	sessionRetainedTools
	sessionDraft
	sessionGoal
	sessionRebindReminder
	allSessionFacts = (1 << iota) - 1
)

func changedSessionFacts(prior, next sessionFacts) sessionFactChanges {
	var changes sessionFactChanges
	mark := func(fact sessionFactChanges, changed bool) {
		if changed {
			changes |= fact
		}
	}
	mark(sessionIdentity, prior.Identity != next.Identity)
	mark(sessionLaunchVisibility, prior.LaunchVisible != next.LaunchVisible)
	mark(sessionSequence, prior.Progress.LastSequence != next.Progress.LastSequence)
	mark(sessionModelRequestCount, prior.Progress.ModelRequestCount != next.Progress.ModelRequestCount)
	mark(sessionFirstPromptPreview, prior.Progress.FirstPromptPreview != next.Progress.FirstPromptPreview)
	mark(sessionConversationEstablished, prior.Progress.ConversationEstablished != next.Progress.ConversationEstablished)
	mark(sessionUsage, !sessionUsageEqual(prior.Usage, next.Usage))
	mark(sessionRecency, prior.Progress.UpdatedAtUnixMs != next.Progress.UpdatedAtUnixMs)
	mark(sessionSettings, prior.Settings != next.Settings)
	mark(sessionWorktreeSwitchReminder, prior.Switch != next.Switch)
	mark(sessionContract, !textutil.EqualOptional(prior.Contract, next.Contract))
	mark(sessionLockedTools, !slices.Equal(prior.LockedTools, next.LockedTools))
	mark(sessionRetainedTools, !slices.Equal(prior.RetainedTools, next.RetainedTools))
	mark(sessionDraft, !textutil.EqualOptional(prior.Draft, next.Draft))
	mark(sessionGoal, !textutil.EqualOptional(prior.Goal, next.Goal))
	mark(sessionRebindReminder, !textutil.EqualOptional(prior.Rebind, next.Rebind))
	return changes
}

// Session edits can only advance recency and make a Session visible on launch.
// The same rules apply when deciding whether the persisted facts satisfy an edit.
func sessionEditChanges(prior, next sessionFacts) sessionFactChanges {
	changes := changedSessionFacts(prior, next)
	if !next.LaunchVisible {
		changes &^= sessionLaunchVisibility
	}
	if prior.Progress.UpdatedAtUnixMs >= next.Progress.UpdatedAtUnixMs {
		changes &^= sessionRecency
	}
	return changes
}

type sessionInsert struct {
	params sqlitegen.InsertSessionParams
	facts  sessionFacts
}

func (s *Store) prepareSessionInsert(
	snapshot session.PersistedStoreSnapshot,
	location sessionLocation,
	projectID string,
	workspaceID, worktreeID sql.NullString,
) (sessionInsert, error) {
	facts, err := normalizeSessionFacts(snapshot.Meta, location)
	if err != nil {
		return sessionInsert{}, err
	}
	params, err := s.sessionInsertParams(snapshot, facts, projectID, workspaceID, worktreeID, location.cwdRelpath)
	if err != nil {
		return sessionInsert{}, err
	}
	return sessionInsert{params: params, facts: facts}, nil
}

func (i sessionInsert) write(ctx context.Context, q *sqlitegen.Queries) error {
	if err := insertSessionWithShortID(ctx, q, i.params); err != nil {
		return fmt.Errorf("insert Session: %w", err)
	}
	return changedSessionFacts(sessionFacts{}, i.facts).writeRelated(ctx, q, i.facts, true)
}

func (c sessionFactChanges) write(ctx context.Context, q *sqlitegen.Queries, next sessionFacts) error {
	id := next.Identity.SessionID
	if c&sessionIdentity != 0 {
		if _, err := q.UpdateSessionIdentity(ctx, next.Identity); err != nil {
			return fmt.Errorf("update Session identity: %w", err)
		}
	}
	if c&sessionLaunchVisibility != 0 {
		if err := q.MarkSessionLaunchVisible(ctx, id); err != nil {
			return fmt.Errorf("mark Session visible on launch: %w", err)
		}
	}
	if c&sessionSequence != 0 {
		if err := q.UpdateSessionSequence(ctx, sqlitegen.UpdateSessionSequenceParams{
			SessionID: id, LastSequence: next.Progress.LastSequence,
		}); err != nil {
			return fmt.Errorf("update Session sequence: %w", err)
		}
	}
	if c&sessionModelRequestCount != 0 {
		if err := q.UpdateSessionModelRequestCount(ctx, sqlitegen.UpdateSessionModelRequestCountParams{
			SessionID: id, ModelRequestCount: next.Progress.ModelRequestCount,
		}); err != nil {
			return fmt.Errorf("update Session model request count: %w", err)
		}
	}
	if c&sessionFirstPromptPreview != 0 {
		if err := q.UpdateSessionFirstPromptPreview(ctx, sqlitegen.UpdateSessionFirstPromptPreviewParams{
			SessionID: id, FirstPromptPreview: next.Progress.FirstPromptPreview,
		}); err != nil {
			return fmt.Errorf("update Session first prompt preview: %w", err)
		}
	}
	if c&sessionConversationEstablished != 0 {
		if err := q.UpdateSessionConversationEstablished(ctx, sqlitegen.UpdateSessionConversationEstablishedParams{
			SessionID: id, ConversationEstablished: next.Progress.ConversationEstablished,
		}); err != nil {
			return fmt.Errorf("update Session conversation established: %w", err)
		}
	}
	if c&sessionUsage != 0 {
		usage, err := encodeSessionUsage(next.Usage)
		if err != nil {
			return err
		}
		if err := q.UpdateSessionUsage(ctx, sqlitegen.UpdateSessionUsageParams{
			SessionID: id, UsageStateJson: usage,
		}); err != nil {
			return fmt.Errorf("update Session usage: %w", err)
		}
	}
	if c&sessionRecency != 0 {
		if err := q.UpdateSessionRecency(ctx, sqlitegen.UpdateSessionRecencyParams{
			SessionID: id, UpdatedAtUnixMs: next.Progress.UpdatedAtUnixMs,
		}); err != nil {
			return fmt.Errorf("update Session recency: %w", err)
		}
	}
	if c&sessionSettings != 0 {
		if _, err := q.UpdateSessionSettings(ctx, next.Settings); err != nil {
			return fmt.Errorf("update Session settings: %w", err)
		}
	}
	if c&sessionWorktreeSwitchReminder != 0 {
		if _, err := q.UpdateSessionWorktreeReminder(ctx, next.Switch); err != nil {
			return fmt.Errorf("update Session Worktree reminder: %w", err)
		}
	}
	return c.writeRelated(ctx, q, next, false)
}

func (c sessionFactChanges) writeRelated(ctx context.Context, q *sqlitegen.Queries, next sessionFacts, inserting bool) error {
	id := next.Identity.SessionID
	if c&sessionContract != 0 {
		if err := writeSessionOptionalRow(ctx, id, next.Contract, q.UpsertSessionContract, q.DeleteSessionContract); err != nil {
			return fmt.Errorf("write Session Contract: %w", err)
		}
	}
	if c&sessionLockedTools != 0 {
		if err := writeSessionTools(ctx, q, id, sessionToolLocked, next.LockedTools, inserting); err != nil {
			return fmt.Errorf("write Session locked tools: %w", err)
		}
	}
	if c&sessionRetainedTools != 0 {
		if err := writeSessionTools(ctx, q, id, sessionToolRetained, next.RetainedTools, inserting); err != nil {
			return fmt.Errorf("write Session retained tools: %w", err)
		}
	}
	if c&sessionDraft != 0 {
		if err := writeSessionOptionalRow(ctx, id, next.Draft, q.UpsertSessionDraft, q.DeleteSessionDraft); err != nil {
			return fmt.Errorf("write Session draft: %w", err)
		}
	}
	if c&sessionGoal != 0 {
		if err := writeSessionOptionalRow(ctx, id, next.Goal, q.UpsertSessionGoal, q.DeleteSessionGoal); err != nil {
			return fmt.Errorf("write Session Goal: %w", err)
		}
	}
	if c&sessionRebindReminder != 0 {
		if err := writeSessionOptionalRow(ctx, id, next.Rebind, q.UpsertSessionRebindReminder, q.DeleteSessionRebindReminder); err != nil {
			return fmt.Errorf("write Session rebind reminder: %w", err)
		}
	}
	return nil
}

func writeSessionOptionalRow[T any](
	ctx context.Context, id string, facts *T, upsert func(context.Context, T) error, clear func(context.Context, string) error,
) error {
	if facts == nil {
		return clear(ctx, id)
	}
	return upsert(ctx, *facts)
}

func writeSessionTools(ctx context.Context, q *sqlitegen.Queries, id, kind string, tools []string, inserting bool) error {
	if !inserting {
		if err := q.DeleteSessionTools(ctx, sqlitegen.DeleteSessionToolsParams{SessionID: id, Kind: kind}); err != nil {
			return err
		}
	}
	for ordinal, tool := range tools {
		if err := q.InsertSessionTool(ctx, sqlitegen.InsertSessionToolParams{
			SessionID: id, Kind: kind, Ordinal: int64(ordinal), ToolID: tool,
		}); err != nil {
			return err
		}
	}
	return nil
}
