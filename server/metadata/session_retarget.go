package metadata

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"core/server/metadata/sqlitegen"
	"core/server/sessionstore"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

type SessionWorkspaceRetargetRequest struct {
	SessionID        string
	WorkspaceRoot    string
	ProjectID        *string
	TargetWorktreeID *string
	WorktreeReminder *session.WorktreeReminderState
}

type SessionWorkspaceRetargetPlan struct {
	SessionID             string
	ShortID               *runtimeids.SessionShortID
	SourceProject         serverapi.ProjectReference
	TargetProject         serverapi.ProjectReference
	ExplicitProject       bool
	TargetWorkspaceRoot   string
	SourceArtifactRelpath string
	TargetArtifactRelpath string
	SourceSessionDir      string
	TargetSessionDir      string
	RebindReminder        *session.SessionRebindReminder
	TargetWorktreeID      *string
	TargetExecutionRoot   string
	WorktreeReminder      *session.WorktreeReminderState
}

func (p SessionWorkspaceRetargetPlan) CrossProject() bool {
	return strings.TrimSpace(p.SourceProject.ID) != strings.TrimSpace(p.TargetProject.ID)
}

type SessionWorkspaceRetargetResult struct {
	Binding                 Binding
	WorkspaceBindingCreated bool
	UpdatedAt               time.Time
}

func (s *Store) PlanSessionWorkspaceRetarget(ctx context.Context, req SessionWorkspaceRetargetRequest) (SessionWorkspaceRetargetPlan, error) {
	if s == nil || s.queries == nil {
		return SessionWorkspaceRetargetPlan{}, errors.New("metadata store is required")
	}
	sessionID := strings.TrimSpace(req.SessionID)
	targetRoot, err := canonicalFilesystemPath(req.WorkspaceRoot)
	if err != nil {
		return SessionWorkspaceRetargetPlan{}, err
	}
	if err := requireExistingDirectory(targetRoot); err != nil {
		return SessionWorkspaceRetargetPlan{}, err
	}
	state, err := s.queries.GetSessionWorkspaceRetargetStateByID(ctx, sessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SessionWorkspaceRetargetPlan{}, session.ErrSessionNotFound
		}
		return SessionWorkspaceRetargetPlan{}, fmt.Errorf("get session retarget state: %w", err)
	}
	sourceProject := serverapi.ProjectReference{ID: state.ProjectID, Name: state.ProjectDisplayName}
	shortID, err := sessionShortID(state.ShortID)
	if err != nil {
		return SessionWorkspaceRetargetPlan{}, err
	}
	targetProject := sourceProject
	explicitProject := req.ProjectID != nil
	if explicitProject {
		targetProject.ID = strings.TrimSpace(*req.ProjectID)
		if targetProject.ID == "" {
			return SessionWorkspaceRetargetPlan{}, errors.New("project id is required when provided")
		}
		targetState, err := s.queries.GetProjectKeyState(ctx, targetProject.ID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return SessionWorkspaceRetargetPlan{}, fmt.Errorf("%w: %q", serverapi.ErrProjectNotFound, targetProject.ID)
			}
			return SessionWorkspaceRetargetPlan{}, fmt.Errorf("get target project: %w", err)
		}
		targetProject.Name = targetState.DisplayName
	}
	targetBindings, err := s.queries.ListWorkspaceBindingsByCanonicalRoot(ctx, targetRoot)
	if err != nil {
		return SessionWorkspaceRetargetPlan{}, fmt.Errorf("list target workspace bindings: %w", err)
	}
	if !explicitProject {
		targetProject, err = selectSessionWorkspaceRetargetProject(
			sessionID,
			shortID,
			sourceProject,
			targetRoot,
			targetBindings,
		)
		if err != nil {
			return SessionWorkspaceRetargetPlan{}, err
		}
	}
	if err := validateSessionWorkspaceRetargetTargetBindings(
		sessionID,
		shortID,
		sourceProject,
		targetProject,
		targetRoot,
		explicitProject,
		targetBindings,
	); err != nil {
		return SessionWorkspaceRetargetPlan{}, err
	}
	targetExecutionRoot := targetRoot
	var targetWorktreeID *string
	if req.TargetWorktreeID != nil {
		worktreeID := strings.TrimSpace(*req.TargetWorktreeID)
		if worktreeID == "" {
			return SessionWorkspaceRetargetPlan{}, errors.New("target worktree id is required when provided")
		}
		worktree, err := s.GetWorktreeRecordByID(ctx, worktreeID)
		if err != nil {
			return SessionWorkspaceRetargetPlan{}, err
		}
		binding, err := s.LookupWorkspaceBindingByID(ctx, worktree.WorkspaceID)
		if err != nil {
			return SessionWorkspaceRetargetPlan{}, err
		}
		if binding.ProjectID != targetProject.ID || binding.CanonicalRoot != targetRoot {
			return SessionWorkspaceRetargetPlan{}, errors.New("target worktree does not belong to the target project workspace")
		}
		targetWorktreeID = &worktreeID
		targetExecutionRoot = worktree.CanonicalRoot
	}
	if err := validateSessionWorkspaceRetargetWorkflowOwnership(
		ctx,
		s.queries,
		sessionID,
		shortID,
		sourceProject,
		targetRoot,
		targetProject.ID != sourceProject.ID,
	); err != nil {
		return SessionWorkspaceRetargetPlan{}, err
	}
	sourceDir, err := s.sessionRetargetArtifactPath(state.ArtifactRelpath)
	if err != nil {
		return SessionWorkspaceRetargetPlan{}, err
	}
	targetArtifactRelpath := state.ArtifactRelpath
	targetDir := sourceDir
	if targetProject.ID != sourceProject.ID {
		targetArtifactRelpath = filepath.ToSlash(filepath.Join("projects", targetProject.ID, "sessions", sessionID))
		targetDir, err = s.sessionRetargetArtifactPath(targetArtifactRelpath)
		if err != nil {
			return SessionWorkspaceRetargetPlan{}, err
		}
	}
	return SessionWorkspaceRetargetPlan{
		SessionID:             sessionID,
		ShortID:               shortID,
		SourceProject:         sourceProject,
		TargetProject:         targetProject,
		ExplicitProject:       explicitProject,
		TargetWorkspaceRoot:   targetRoot,
		SourceArtifactRelpath: state.ArtifactRelpath,
		TargetArtifactRelpath: targetArtifactRelpath,
		SourceSessionDir:      sourceDir,
		TargetSessionDir:      targetDir,
		TargetWorktreeID:      targetWorktreeID,
		TargetExecutionRoot:   targetExecutionRoot,
		WorktreeReminder:      req.WorktreeReminder,
	}, nil
}

func (s *Store) CommitSessionWorkspaceRetarget(ctx context.Context, plan SessionWorkspaceRetargetPlan, updatedAt time.Time) (SessionWorkspaceRetargetResult, error) {
	if s == nil || s.queries == nil {
		return SessionWorkspaceRetargetResult{}, errors.New("metadata store is required")
	}
	if updatedAt.IsZero() {
		return SessionWorkspaceRetargetResult{}, errors.New("session retarget updated time is required")
	}
	updatedAt = updatedAt.UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SessionWorkspaceRetargetResult{}, fmt.Errorf("begin session retarget tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	if _, err := q.AcquireWorkspaceRegistrationLock(ctx); err != nil {
		return SessionWorkspaceRetargetResult{}, fmt.Errorf("lock session retarget: %w", err)
	}
	state, err := q.GetSessionWorkspaceRetargetStateByID(ctx, plan.SessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SessionWorkspaceRetargetResult{}, session.ErrSessionNotFound
		}
		return SessionWorkspaceRetargetResult{}, fmt.Errorf("get current session retarget state: %w", err)
	}
	if state.ProjectID != plan.SourceProject.ID || state.ArtifactRelpath != plan.SourceArtifactRelpath {
		return SessionWorkspaceRetargetResult{}, errors.New("session project or artifact changed while rebinding")
	}
	if err := validateSessionWorkspaceRetargetWorkflowOwnership(
		ctx,
		q,
		plan.SessionID,
		plan.ShortID,
		plan.SourceProject,
		plan.TargetWorkspaceRoot,
		plan.CrossProject(),
	); err != nil {
		return SessionWorkspaceRetargetResult{}, err
	}
	targetBindings, err := q.ListWorkspaceBindingsByCanonicalRoot(ctx, plan.TargetWorkspaceRoot)
	if err != nil {
		return SessionWorkspaceRetargetResult{}, fmt.Errorf("list target workspace bindings: %w", err)
	}
	if !plan.ExplicitProject {
		selectedProject, err := selectSessionWorkspaceRetargetProject(
			plan.SessionID,
			plan.ShortID,
			plan.SourceProject,
			plan.TargetWorkspaceRoot,
			targetBindings,
		)
		if err != nil {
			return SessionWorkspaceRetargetResult{}, err
		}
		if strings.TrimSpace(selectedProject.ID) != strings.TrimSpace(plan.TargetProject.ID) {
			return SessionWorkspaceRetargetResult{}, errors.New("target Project selection changed while rebinding; retry")
		}
	}
	if err := validateSessionWorkspaceRetargetTargetBindings(
		plan.SessionID,
		plan.ShortID,
		plan.SourceProject,
		plan.TargetProject,
		plan.TargetWorkspaceRoot,
		plan.ExplicitProject,
		targetBindings,
	); err != nil {
		return SessionWorkspaceRetargetResult{}, err
	}
	binding, created, err := attachWorkspaceToProjectWithQueries(ctx, q, plan.TargetProject.ID, plan.TargetWorkspaceRoot, updatedAt)
	if err != nil {
		return SessionWorkspaceRetargetResult{}, err
	}
	var targetWorktreeID sql.NullString
	if plan.TargetWorktreeID != nil {
		worktreeID := strings.TrimSpace(*plan.TargetWorktreeID)
		worktree, err := q.GetWorktreeByID(ctx, worktreeID)
		if err != nil {
			return SessionWorkspaceRetargetResult{}, err
		}
		if worktree.WorkspaceID != binding.WorkspaceID ||
			worktree.CanonicalRootPath != plan.TargetExecutionRoot {
			return SessionWorkspaceRetargetResult{}, errors.New("target worktree changed while rebinding")
		}
		targetWorktreeID = sql.NullString{String: worktreeID, Valid: true}
	}
	var reminderJSON sql.NullString
	if plan.RebindReminder != nil {
		normalized, err := session.NormalizeSessionRebindReminder(*plan.RebindReminder)
		if err != nil {
			return SessionWorkspaceRetargetResult{}, fmt.Errorf("validate session rebind reminder: %w", err)
		}
		encoded, err := json.Marshal(normalized)
		if err != nil {
			return SessionWorkspaceRetargetResult{}, fmt.Errorf("marshal session rebind reminder: %w", err)
		}
		reminderJSON = sql.NullString{String: string(encoded), Valid: true}
	}
	worktreeReminderJSON, err := encodeWorktreeReminder(plan.WorktreeReminder)
	if err != nil {
		return SessionWorkspaceRetargetResult{}, err
	}
	rows, err := q.RetargetSessionWorkspaceProject(ctx, sqlitegen.RetargetSessionWorkspaceProjectParams{
		TargetProjectID:          plan.TargetProject.ID,
		TargetWorkspaceID:        sql.NullString{String: binding.WorkspaceID, Valid: true},
		TargetWorktreeID:         targetWorktreeID,
		TargetArtifactRelpath:    plan.TargetArtifactRelpath,
		UpdatedAtUnixMs:          updatedAt.UnixMilli(),
		TargetWorkspaceRoot:      binding.CanonicalRoot,
		TargetWorkspaceContainer: binding.WorkspaceName,
		RebindReminderJson:       reminderJSON,
		WorktreeReminderJson:     worktreeReminderJSON,
		SessionID:                plan.SessionID,
		SourceProjectID:          plan.SourceProject.ID,
		SourceArtifactRelpath:    plan.SourceArtifactRelpath,
	})
	if err != nil {
		return SessionWorkspaceRetargetResult{}, fmt.Errorf("retarget session workspace: %w", err)
	}
	if rows == 0 {
		return SessionWorkspaceRetargetResult{}, errors.New("session project or artifact changed while rebinding")
	}
	var visibility *SessionCatalogVisibility
	if plan.CrossProject() && s.sessionCatalogVisibilityObserver != nil {
		id, err := runtimeids.ParseSessionID(state.SessionID)
		if err != nil {
			return SessionWorkspaceRetargetResult{}, err
		}
		// Read the new scope from this transaction, never from a later write.
		route, err := sessionCatalogRouting(ctx, q, id)
		if err != nil {
			return SessionWorkspaceRetargetResult{}, err
		}
		visibility = &SessionCatalogVisibility{
			SessionID: id, PreviousProjectID: &state.ProjectID, SessionCatalogRouting: route,
		}
	}
	if err := tx.Commit(); err != nil {
		return SessionWorkspaceRetargetResult{}, fmt.Errorf("commit session retarget tx: %w", err)
	}
	s.notifySessionCatalogVisibility(ctx, visibility)
	return SessionWorkspaceRetargetResult{Binding: binding, WorkspaceBindingCreated: created, UpdatedAt: updatedAt}, nil
}

func encodeWorktreeReminder(reminder *session.WorktreeReminderState) (sql.NullString, error) {
	if reminder == nil {
		return sql.NullString{}, nil
	}
	normalized, err := session.NormalizeWorktreeReminderState(*reminder)
	if err != nil {
		return sql.NullString{}, fmt.Errorf("validate worktree reminder: %w", err)
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return sql.NullString{}, fmt.Errorf("marshal worktree reminder: %w", err)
	}
	return sql.NullString{String: string(encoded), Valid: true}, nil
}

func validateSessionWorkspaceRetargetWorkflowOwnership(
	ctx context.Context,
	q *sqlitegen.Queries,
	sessionID string,
	shortID *runtimeids.SessionShortID,
	sourceProject serverapi.ProjectReference,
	targetRoot string,
	crossProject bool,
) error {
	if !crossProject {
		return nil
	}
	taskIDRows, err := q.ListSessionWorkflowTaskIDs(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("list workflow task sessions: %w", err)
	}
	taskIDs := make([]string, 0, len(taskIDRows))
	for _, taskID := range taskIDRows {
		if !taskID.Valid {
			return errors.New("workflow task session has no owning task")
		}
		taskIDs = append(taskIDs, taskID.String)
	}
	if len(taskIDs) == 0 {
		return nil
	}
	return &serverapi.SessionRetargetError{
		Reason:          serverapi.SessionRetargetWorkflowOwned,
		SessionID:       sessionID,
		ShortID:         shortID,
		SourceProject:   sourceProject,
		TargetRoot:      targetRoot,
		WorkflowTaskIDs: taskIDs,
	}
}

func validateSessionWorkspaceRetargetTargetBindings(
	sessionID string,
	shortID *runtimeids.SessionShortID,
	sourceProject serverapi.ProjectReference,
	targetProject serverapi.ProjectReference,
	targetRoot string,
	explicitProject bool,
	rows []sqlitegen.ListWorkspaceBindingsByCanonicalRootRow,
) error {
	candidates := sessionRetargetProjectReferences(rows)
	for _, row := range rows {
		if row.ProjectID == targetProject.ID {
			return nil
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	reason := serverapi.SessionRetargetTargetProjectRequired
	if explicitProject {
		reason = serverapi.SessionRetargetTargetProjectConflict
	}
	return &serverapi.SessionRetargetError{
		Reason:            reason,
		SessionID:         sessionID,
		ShortID:           shortID,
		SourceProject:     sourceProject,
		TargetRoot:        targetRoot,
		CandidateProjects: candidates,
	}
}

func selectSessionWorkspaceRetargetProject(
	sessionID string,
	shortID *runtimeids.SessionShortID,
	sourceProject serverapi.ProjectReference,
	targetRoot string,
	rows []sqlitegen.ListWorkspaceBindingsByCanonicalRootRow,
) (serverapi.ProjectReference, error) {
	candidates := sessionRetargetProjectReferences(rows)
	for _, row := range rows {
		if row.ProjectID == sourceProject.ID {
			return sourceProject, nil
		}
	}
	switch len(candidates) {
	case 0:
		return sourceProject, nil
	case 1:
		return candidates[0], nil
	default:
		return sourceProject, &serverapi.SessionRetargetError{
			Reason:            serverapi.SessionRetargetTargetProjectRequired,
			SessionID:         sessionID,
			ShortID:           shortID,
			SourceProject:     sourceProject,
			TargetRoot:        targetRoot,
			CandidateProjects: candidates,
		}
	}
}

func sessionRetargetProjectReferences(rows []sqlitegen.ListWorkspaceBindingsByCanonicalRootRow) []serverapi.ProjectReference {
	candidates := make([]serverapi.ProjectReference, 0, len(rows))
	for _, row := range rows {
		candidates = append(candidates, serverapi.ProjectReference{ID: row.ProjectID, Name: row.ProjectDisplayName})
	}
	return candidates
}

func (s *Store) sessionRetargetArtifactPath(artifactRelpath string) (string, error) {
	path, err := sessionArtifactPathWithinRoot(s.persistenceRoot, artifactRelpath)
	if err != nil {
		return "", err
	}
	canonicalPath, err := canonicalFilesystemPath(path)
	if err != nil {
		return "", err
	}
	if _, err := relativePathWithinRoot(s.persistenceRoot, canonicalPath); err != nil {
		return "", err
	}
	return canonicalPath, nil
}

func attachWorkspaceToProjectWithQueries(ctx context.Context, q *sqlitegen.Queries, projectID string, canonicalRoot string, now time.Time) (Binding, bool, error) {
	binding, err := lookupProjectWorkspaceBindingWithQueries(ctx, q, projectID, canonicalRoot)
	if err == nil {
		return binding, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Binding{}, false, err
	}
	project, err := q.GetProjectKeyState(ctx, projectID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Binding{}, false, fmt.Errorf("%w: %q", serverapi.ErrProjectNotFound, projectID)
		}
		return Binding{}, false, fmt.Errorf("get project: %w", err)
	}
	workspaceCount, err := q.CountProjectWorkspaces(ctx, projectID)
	if err != nil {
		return Binding{}, false, fmt.Errorf("count project workspaces: %w", err)
	}
	binding, err = insertWorkspaceBinding(ctx, q, workspaceBindingInsert{
		ProjectName:   project.DisplayName,
		ProjectKey:    project.ProjectKey,
		ProjectID:     projectID,
		CanonicalRoot: canonicalRoot,
		UpdatedAt:     now,
		Primary:       workspaceCount == 0,
	})
	if err != nil {
		return Binding{}, false, err
	}
	return binding, true, nil
}

func lookupProjectWorkspaceBindingWithQueries(ctx context.Context, q *sqlitegen.Queries, projectID string, canonicalRoot string) (Binding, error) {
	row, err := lookupProjectWorkspaceBindingRow(ctx, q, projectID, canonicalRoot)
	if err != nil {
		return Binding{}, err
	}
	return bindingFromWorkspaceFields(row.ProjectID, row.ProjectKey, row.ProjectDisplayName, row.WorkspaceID, row.WorkspaceRoot), nil
}

func lookupProjectWorkspaceBindingRow(ctx context.Context, q *sqlitegen.Queries, projectID, canonicalRoot string) (sqlitegen.GetWorkspaceBindingByProjectAndCanonicalRootRow, error) {
	return q.GetWorkspaceBindingByProjectAndCanonicalRoot(ctx, sqlitegen.GetWorkspaceBindingByProjectAndCanonicalRootParams{
		ProjectID:         strings.TrimSpace(projectID),
		CanonicalRootPath: canonicalRoot,
	})
}
