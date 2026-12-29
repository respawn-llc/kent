package metadata

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"core/server/metadata/sqlitegen"
	"core/shared/clientui"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"
	"core/shared/textutil"
)

const MaxSessionPageSize = 100

type SessionPage struct {
	ProjectID  string
	Category   sessioncontract.SessionCategory
	Sessions   []clientui.SessionSummary
	NextOffset *int
}

// SessionGroupPage is one window of a Session status group together with
// whether the group holds any visible Session anywhere in the category. The
// latter distinguishes an empty group from a window beyond the last row.
type SessionGroupPage struct {
	SessionPage
	HasSessions bool
}

type sessionGroupFilterKind uint8

const (
	sessionGroupFilterUnset sessionGroupFilterKind = iota
	sessionGroupFilterKeep
	sessionGroupFilterDrop
)

// SessionGroupFilter is the typed set of Session IDs a group page keeps or
// drops. Construct it with KeepSessionIDs or DropSessionIDs; the zero value is
// rejected because it expresses no membership rule.
type SessionGroupFilter struct {
	kind       sessionGroupFilterKind
	sessionIDs []runtimeids.SessionID
}

// KeepSessionIDs restricts a group page to the listed Session IDs.
func KeepSessionIDs(sessionIDs []runtimeids.SessionID) SessionGroupFilter {
	return SessionGroupFilter{kind: sessionGroupFilterKeep, sessionIDs: append([]runtimeids.SessionID(nil), sessionIDs...)}
}

// DropSessionIDs removes the listed Session IDs from a group page.
func DropSessionIDs(sessionIDs []runtimeids.SessionID) SessionGroupFilter {
	return SessionGroupFilter{kind: sessionGroupFilterDrop, sessionIDs: append([]runtimeids.SessionID(nil), sessionIDs...)}
}

// SessionCatalogRouting is the catalog scope of a persisted Session. A hidden
// Session keeps its scope but is absent from the operator-facing catalog.
type SessionCatalogRouting struct {
	ProjectID     string
	Category      sessioncontract.SessionCategory
	LaunchVisible bool
}

// SessionCatalogVisibility reports the committed routing of a Session
// becoming visible, changing category or moving between Projects.
type SessionCatalogVisibility struct {
	SessionID runtimeids.SessionID
	// PreviousProjectID is present only for a cross-Project rebind.
	PreviousProjectID *string
	SessionCatalogRouting
}

// SessionCatalogVisibilityObserver updates routing and invalidates affected
// catalogs after the corresponding metadata transaction commits.
type SessionCatalogVisibilityObserver func(context.Context, SessionCatalogVisibility) error

func sessionPageFromRows(
	projectID string,
	category sessioncontract.SessionCategory,
	offset int,
	limit int,
	rows []sqlitegen.ListSessionPageRow,
) (SessionPage, error) {
	var nextOffset *int
	if len(rows) > limit {
		value := offset + limit
		nextOffset = &value
		rows = rows[:limit]
	}
	page := SessionPage{
		ProjectID:  projectID,
		Category:   category,
		Sessions:   make([]clientui.SessionSummary, 0, len(rows)),
		NextOffset: nextOffset,
	}
	for _, row := range rows {
		sessionID, err := runtimeids.ParseSessionID(row.ID)
		if err != nil {
			return SessionPage{}, fmt.Errorf("validate listed session id %q: %w", row.ID, err)
		}
		summary := clientui.SessionSummary{
			SessionID: sessionID,
			UpdatedAt: timeFromStoredTimestamp(row.UpdatedAtUnixMs),
		}
		summary.ShortID, err = sessionShortID(row.ShortID)
		if err != nil {
			return SessionPage{}, err
		}
		summary.Name = OptionalString(row.Name)
		if row.FirstPromptPreview != "" {
			summary.FirstPromptPreview = textutil.Value(row.FirstPromptPreview)
		}
		page.Sessions = append(page.Sessions, summary)
	}
	return page, nil
}

// ListSessionGroupPage returns one window of the requested group selection for
// a Project category. The selection is applied before LIMIT so live Sessions
// outside the window cannot displace rows of the group.
func (s *Store) ListSessionGroupPage(
	ctx context.Context,
	projectID string,
	category sessioncontract.SessionCategory,
	filter SessionGroupFilter,
	offset int,
	limit int,
) (SessionGroupPage, error) {
	if s == nil || s.queries == nil {
		return SessionGroupPage{}, errors.New("metadata store is required")
	}
	if offset < 0 {
		return SessionGroupPage{}, errors.New("session page offset must be non-negative")
	}
	if limit < 1 || limit > MaxSessionPageSize {
		return SessionGroupPage{}, fmt.Errorf("session page limit %d must be between 1 and %d", limit, MaxSessionPageSize)
	}
	trimmedProjectID := strings.TrimSpace(projectID)
	fetch, err := s.sessionGroupPageFetcher(ctx, trimmedProjectID, category, filter)
	if err != nil {
		return SessionGroupPage{}, err
	}
	rows, err := fetch(limit+1, offset)
	if err != nil {
		return SessionGroupPage{}, err
	}
	page, err := sessionPageFromRows(trimmedProjectID, category, offset, limit, rows)
	if err != nil {
		return SessionGroupPage{}, err
	}
	hasSessions := len(rows) > 0
	if !hasSessions && offset > 0 {
		first, err := fetch(1, 0)
		if err != nil {
			return SessionGroupPage{}, err
		}
		hasSessions = len(first) > 0
	}
	return SessionGroupPage{SessionPage: page, HasSessions: hasSessions}, nil
}

func (s *Store) sessionGroupPageFetcher(
	ctx context.Context,
	projectID string,
	category sessioncontract.SessionCategory,
	filter SessionGroupFilter,
) (func(limit int, offset int) ([]sqlitegen.ListSessionPageRow, error), error) {
	sessionIDsJSON, err := filter.sessionIDsJSON()
	if err != nil {
		return nil, err
	}
	categoryParam := sql.NullString{String: string(category), Valid: true}
	switch filter.kind {
	case sessionGroupFilterKeep:
		return func(limit int, offset int) ([]sqlitegen.ListSessionPageRow, error) {
			rows, err := s.queries.ListSessionGroupPageIncluded(ctx, sqlitegen.ListSessionGroupPageIncludedParams{
				ProjectID:      projectID,
				Category:       categoryParam,
				SessionIdsJson: sessionIDsJSON,
				PageLimit:      int64(limit),
				PageOffset:     int64(offset),
			})
			if err != nil {
				return nil, fmt.Errorf("list included session group page: %w", err)
			}
			return sessionGroupPageRows(rows), nil
		}, nil
	case sessionGroupFilterDrop:
		return func(limit int, offset int) ([]sqlitegen.ListSessionPageRow, error) {
			rows, err := s.queries.ListSessionGroupPageExcluded(ctx, sqlitegen.ListSessionGroupPageExcludedParams{
				ProjectID:      projectID,
				Category:       categoryParam,
				SessionIdsJson: sessionIDsJSON,
				PageLimit:      int64(limit),
				PageOffset:     int64(offset),
			})
			if err != nil {
				return nil, fmt.Errorf("list excluded session group page: %w", err)
			}
			return sessionGroupPageRows(rows), nil
		}, nil
	default:
		return nil, errors.New("session group filter is required")
	}
}

func sessionGroupPageRows[Row sqlitegen.ListSessionGroupPageIncludedRow | sqlitegen.ListSessionGroupPageExcludedRow](rows []Row) []sqlitegen.ListSessionPageRow {
	out := make([]sqlitegen.ListSessionPageRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, sqlitegen.ListSessionPageRow(row))
	}
	return out
}

func (f SessionGroupFilter) sessionIDsJSON() (string, error) {
	switch f.kind {
	case sessionGroupFilterKeep, sessionGroupFilterDrop:
	default:
		return "", errors.New("session group filter is required")
	}
	if len(f.sessionIDs) == 0 {
		// An empty set is a real filter: keep nothing, or drop nothing.
		return "[]", nil
	}
	body, err := json.Marshal(f.sessionIDs)
	if err != nil {
		return "", fmt.Errorf("encode session group ids: %w", err)
	}
	return string(body), nil
}

// SessionCatalogRouting returns the catalog scope of a persisted Session.
// Callers match a missing row with errors.Is(err, sessioncontract.ErrSessionNotFound).
func (s *Store) SessionCatalogRouting(ctx context.Context, sessionID runtimeids.SessionID) (SessionCatalogRouting, error) {
	if s == nil || s.queries == nil {
		return SessionCatalogRouting{}, errors.New("metadata store is required")
	}
	return sessionCatalogRouting(ctx, s.queries, sessionID)
}

func sessionCatalogRouting(ctx context.Context, q *sqlitegen.Queries, sessionID runtimeids.SessionID) (SessionCatalogRouting, error) {
	if sessionID.IsZero() {
		return SessionCatalogRouting{}, errors.New("session id is required")
	}
	row, err := q.GetSessionCatalogRouting(ctx, sessionID.String())
	if errors.Is(err, sql.ErrNoRows) {
		return SessionCatalogRouting{}, fmt.Errorf("%w: %q", sessioncontract.ErrSessionNotFound, sessionID)
	}
	if err != nil {
		return SessionCatalogRouting{}, fmt.Errorf("get session catalog routing: %w", err)
	}
	category, err := sessioncontract.ParseSessionCategory(row.Category)
	if err != nil {
		return SessionCatalogRouting{}, fmt.Errorf("validate session catalog routing category for %q: %w", sessionID, err)
	}
	projectID := strings.TrimSpace(row.ProjectID)
	if projectID == "" {
		return SessionCatalogRouting{}, fmt.Errorf("session catalog routing for %q has no Project", sessionID)
	}
	return SessionCatalogRouting{
		ProjectID:     projectID,
		Category:      category,
		LaunchVisible: row.LaunchVisible != 0,
	}, nil
}
