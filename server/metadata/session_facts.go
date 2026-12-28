package metadata

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"core/server/metadata/sqlitegen"
	"core/server/sessionstore"
	"core/shared/config"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/textutil"
	"core/shared/toolspec"

	"github.com/google/uuid"
)

type sessionFacts struct {
	Identity      sqlitegen.UpdateSessionIdentityParams
	LaunchVisible bool
	Progress      sessionProgressFacts
	Usage         *session.UsageState
	Settings      sqlitegen.UpdateSessionSettingsParams
	Switch        sqlitegen.UpdateSessionWorktreeReminderParams
	Contract      *sqlitegen.UpsertSessionContractParams
	LockedTools   []string
	RetainedTools []string
	Draft         *sqlitegen.UpsertSessionDraftParams
	Goal          *sqlitegen.UpsertSessionGoalParams
	Rebind        *sqlitegen.UpsertSessionRebindReminderParams
}

type sessionProgressFacts struct {
	LastSequence            int64
	UpdatedAtUnixMs         int64
	ModelRequestCount       int64
	FirstPromptPreview      string
	ConversationEstablished int64
}

func (s *Store) sessionInsertParams(
	snapshot session.PersistedStoreSnapshot,
	facts sessionFacts,
	projectID string,
	workspaceID, worktreeID sql.NullString,
	cwdRelpath string,
) (sqlitegen.InsertSessionParams, error) {
	artifactRelpath, err := relativePathWithinRoot(s.persistenceRoot, snapshot.SessionDir)
	if err != nil {
		return sqlitegen.InsertSessionParams{}, err
	}
	progress := facts.Progress
	usage, err := encodeSessionUsage(facts.Usage)
	if err != nil {
		return sqlitegen.InsertSessionParams{}, err
	}
	identity, settings, reminder := facts.Identity, facts.Settings, facts.Switch
	params := sqlitegen.InsertSessionParams{
		ID:                              identity.SessionID,
		ProjectID:                       projectID,
		WorkspaceID:                     workspaceID,
		WorktreeID:                      worktreeID,
		ArtifactRelpath:                 artifactRelpath,
		Name:                            identity.Name,
		FirstPromptPreview:              progress.FirstPromptPreview,
		PreviousSessionID:               identity.PreviousSessionID,
		ParentAgentSessionID:            identity.ParentAgentSessionID,
		Category:                        identity.Category,
		CreatedAtUnixMs:                 snapshot.Meta.CreatedAt.UnixMilli(),
		UpdatedAtUnixMs:                 progress.UpdatedAtUnixMs,
		LastSequence:                    progress.LastSequence,
		ModelRequestCount:               progress.ModelRequestCount,
		LaunchVisible:                   boolToInt64(facts.LaunchVisible),
		CwdRelpath:                      cwdRelpath,
		UsageStateJson:                  usage,
		ContinuationAgentRole:           settings.ContinuationAgentRole,
		ConnectionID:                    settings.ConnectionID,
		ChatSupervisor:                  settings.ChatSupervisor,
		ChatThinking:                    settings.ChatThinking,
		ChatFast:                        settings.ChatFast,
		ChatQuestions:                   settings.ChatQuestions,
		ChatAutoCompaction:              settings.ChatAutoCompaction,
		OriginalThinkingEffort:          settings.OriginalThinkingEffort,
		ConversationEstablished:         progress.ConversationEstablished,
		HeadlessActive:                  settings.HeadlessActive,
		GeneratedRecoveredWarningIssued: settings.GeneratedRecoveredWarningIssued,
		WorkflowCompletionMode:          settings.WorkflowCompletionMode,
		RetainedToolsPresent:            settings.RetainedToolsPresent,
		AssignmentInitialized:           settings.AssignmentInitialized,
		AssignmentIdentity:              settings.AssignmentIdentity,
		WorktreeReminderMode:            reminder.WorktreeReminderMode,
		WorktreeReminderContextID:       reminder.WorktreeReminderContextID,
		WorktreeReminderBranch:          reminder.WorktreeReminderBranch,
		WorktreeReminderWorktreePath:    reminder.WorktreeReminderWorktreePath,
		WorktreeReminderWorkspaceRoot:   reminder.WorktreeReminderWorkspaceRoot,
		WorktreeReminderEffectiveCwd:    reminder.WorktreeReminderEffectiveCwd,
		CompletedCompactionCount:        nullableContextFactInt(snapshot.ContextFacts.CompletedCompactionCount),
		ManualCompactEligible:           nullableContextFactBool(snapshot.ContextFacts.ManualCompactEligible),
	}
	if !workspaceID.Valid {
		params.DetachedWorkspaceRoot = optionalNonemptySessionFact(strings.TrimSpace(snapshot.Meta.WorkspaceRoot))
		params.DetachedWorkspaceContainer = optionalNonemptySessionFact(strings.TrimSpace(snapshot.Meta.WorkspaceContainer))
	}
	return params, nil
}

func normalizeSessionFacts(meta session.Meta, location sessionLocation) (sessionFacts, error) {
	category, err := nullableSessionCategory(meta.SessionID, meta.Category)
	if err != nil {
		return sessionFacts{}, err
	}
	var continuation session.ContinuationContext
	if meta.Continuation != nil {
		continuation = *meta.Continuation
	}
	var connection sql.NullString
	if meta.ConnectionID != nil {
		connection = sql.NullString{String: string(*meta.ConnectionID), Valid: true}
	}
	normalized, err := normalizeSessionSettings(
		continuation, connection, meta.ChatSettings, meta.WorkflowSnapshot,
		meta.OriginalThinkingEffort, meta.RetainedToolSelection,
	)
	if err != nil {
		return sessionFacts{}, err
	}
	meta.ChatSettings = normalized.chat
	settings := sqlitegen.UpdateSessionSettingsParams{
		SessionID:                       meta.SessionID,
		ConnectionID:                    connection,
		OriginalThinkingEffort:          NullableString(meta.OriginalThinkingEffort),
		HeadlessActive:                  boolToInt64(meta.HeadlessActive),
		GeneratedRecoveredWarningIssued: boolToInt64(meta.GeneratedRecoveredWarningIssued),
		RetainedToolsPresent:            boolToInt64(meta.RetainedToolSelection != nil),
		AssignmentInitialized:           boolToInt64(meta.ActiveWorkflowAssignmentState != nil),
	}
	if normalized.continuation != nil {
		settings.ContinuationAgentRole = NullableString(normalized.continuation.AgentRole)
	}
	if chat := normalized.chat; chat != nil {
		settings.ChatSupervisor = NullableString(chat.Supervisor)
		settings.ChatThinking = NullableString(chat.Thinking)
		settings.ChatFast = nullableContextFactBool(chat.Fast)
		settings.ChatQuestions = nullableContextFactBool(chat.Questions)
		settings.ChatAutoCompaction = nullableContextFactBool(chat.AutoCompaction)
	}
	if meta.WorkflowSnapshot != nil {
		settings.WorkflowCompletionMode = sql.NullString{String: string(meta.WorkflowSnapshot.CompletionMode), Valid: true}
	}
	if state := meta.ActiveWorkflowAssignmentState; state != nil {
		settings.AssignmentIdentity = NullableString(state.Identity)
	}
	worktreeSwitch, err := sessionWorktreeSwitch(meta.SessionID, meta.WorktreeReminder, location)
	if err != nil {
		return sessionFacts{}, err
	}
	rebind, err := sessionRebindFacts(meta.SessionID, meta.RebindReminder)
	if err != nil {
		return sessionFacts{}, err
	}
	facts := sessionFacts{
		Identity: sqlitegen.UpdateSessionIdentityParams{
			SessionID:            meta.SessionID,
			Name:                 NullableString(meta.Name),
			PreviousSessionID:    nullableSessionID(meta.PreviousSessionID),
			ParentAgentSessionID: nullableSessionID(meta.ParentAgentSessionID),
			Category:             category,
		},
		LaunchVisible: sessionLaunchVisible(meta),
		Progress: sessionProgressFacts{
			LastSequence:            meta.LastSequence,
			UpdatedAtUnixMs:         meta.UpdatedAt.UnixMilli(),
			ModelRequestCount:       meta.ModelRequestCount,
			FirstPromptPreview:      meta.FirstPromptPreview,
			ConversationEstablished: boolToInt64(meta.ConversationEstablished),
		},
		Usage:    normalizeSessionUsage(meta.UsageState),
		Settings: settings,
		Switch:   worktreeSwitch,
		Contract: sessionContractFacts(meta.SessionID, meta.Locked),
		Rebind:   rebind,
	}
	if meta.Locked != nil {
		facts.LockedTools = slices.Clone(meta.Locked.EnabledTools)
	}
	if retained := meta.RetainedToolSelection; retained != nil {
		facts.RetainedTools = make([]string, len(retained.Tools))
		for i, id := range retained.Tools {
			facts.RetainedTools[i] = string(id)
		}
	}
	if meta.InputDraft != "" || meta.ProtectedInputDraft != nil {
		facts.Draft = &sqlitegen.UpsertSessionDraftParams{
			SessionID: meta.SessionID, InputDraft: meta.InputDraft,
			ProtectedInputDraft: NullableString(meta.ProtectedInputDraft),
		}
	}
	if goal := meta.Goal; goal != nil {
		facts.Goal = &sqlitegen.UpsertSessionGoalParams{
			SessionID: meta.SessionID, GoalID: goal.ID, Objective: goal.Objective, Status: string(goal.Status),
			CreatedAt: sessionFactTimestamp(goal.CreatedAt), UpdatedAt: sessionFactTimestamp(goal.UpdatedAt),
		}
	}
	return facts, nil
}

type normalizedSessionSettings struct {
	continuation *session.ContinuationContext
	connection   *config.ConnectionID
	chat         *session.ChatSettingsOverrides
}

func normalizeSessionSettings(
	continuation session.ContinuationContext,
	connection sql.NullString,
	chat *session.ChatSettingsOverrides,
	workflow *session.WorkflowSnapshot,
	originalThinking *string,
	retained *session.RetainedToolSelection,
) (normalizedSessionSettings, error) {
	var settings normalizedSessionSettings
	if connection.Valid {
		id, err := config.ParseConnectionID(connection.String)
		if err != nil {
			return settings, err
		}
		settings.connection = &id
	}
	var err error
	settings.continuation, err = session.NormalizeContinuationContext(continuation)
	if err != nil {
		return settings, fmt.Errorf("validate session continuation: %w", err)
	}
	settings.chat, err = session.NormalizeChatSettingsOverrides(chat)
	if err != nil {
		return settings, fmt.Errorf("validate session Chat settings: %w", err)
	}
	if err := session.ValidateWorkflowSnapshot(workflow); err != nil {
		return settings, err
	}
	if err := session.ValidateOriginalThinkingEffort(originalThinking); err != nil {
		return settings, err
	}
	if err := session.ValidateRetainedToolSelection(retained); err != nil {
		return settings, err
	}
	return settings, nil
}

const (
	sessionToolLocked   = "locked"
	sessionToolRetained = "retained"
)

func sessionMetaFromRecordRow(row sqlitegen.GetSessionRecordByIDRow, tools []sqlitegen.ListSessionToolsRow) (session.Meta, error) {
	category, err := sessionCategoryFromStored(row.ID, row.Category)
	if err != nil {
		return session.Meta{}, err
	}
	locked, err := lockedSessionContract(row)
	if err != nil {
		return session.Meta{}, err
	}
	var retained *session.RetainedToolSelection
	if row.RetainedToolsPresent != 0 {
		retained = &session.RetainedToolSelection{Tools: []toolspec.ID{}}
	}
	for _, tool := range tools {
		switch tool.Kind {
		case sessionToolLocked:
			if locked == nil {
				return session.Meta{}, fmt.Errorf("session %q has locked tools without a contract", row.ID)
			}
			locked.EnabledTools = append(locked.EnabledTools, tool.ToolID)
		case sessionToolRetained:
			if retained == nil {
				return session.Meta{}, fmt.Errorf("session %q has retained tools without a selection", row.ID)
			}
			retained.Tools = append(retained.Tools, toolspec.ID(tool.ToolID))
		default:
			return session.Meta{}, fmt.Errorf("session %q has invalid tool selection kind %q", row.ID, tool.Kind)
		}
	}
	var workflow *session.WorkflowSnapshot
	if row.WorkflowCompletionMode.Valid {
		workflow = &session.WorkflowSnapshot{CompletionMode: sessioncontract.WorkflowCompletionMode(row.WorkflowCompletionMode.String)}
	}
	originalThinking := OptionalString(row.OriginalThinkingEffort)
	settings, err := normalizeSessionSettings(
		session.ContinuationContext{AgentRole: OptionalString(row.ContinuationAgentRole)},
		row.ConnectionID,
		&session.ChatSettingsOverrides{
			Supervisor: OptionalString(row.ChatSupervisor), Thinking: OptionalString(row.ChatThinking),
			Fast: optionalContextFactBool(row.ChatFast), Questions: optionalContextFactBool(row.ChatQuestions),
			AutoCompaction: optionalContextFactBool(row.ChatAutoCompaction),
		},
		workflow, originalThinking, retained,
	)
	if err != nil {
		return session.Meta{}, err
	}
	var usage *session.UsageState
	if row.UsageStateJson.Valid {
		if err := json.Unmarshal([]byte(row.UsageStateJson.String), &usage); err != nil {
			return session.Meta{}, fmt.Errorf("decode session usage state: %w", err)
		}
	}
	previousSessionID, err := optionalSessionID(row.ID, "previous_session_id", row.PreviousSessionID)
	if err != nil {
		return session.Meta{}, err
	}
	parentAgentSessionID, err := optionalSessionID(row.ID, "parent_agent_session_id", row.ParentAgentSessionID)
	if err != nil {
		return session.Meta{}, err
	}
	var assignment *session.ActiveWorkflowAssignmentState
	if row.AssignmentInitialized != 0 {
		assignment = &session.ActiveWorkflowAssignmentState{Identity: OptionalString(row.AssignmentIdentity)}
	}
	location := sessionLocation{
		workspaceRoot: row.WorkspaceRoot.String, worktreeRoot: row.WorktreeRoot.String, cwdRelpath: row.CwdRelpath,
	}
	var workspaceName sql.NullString
	if !row.WorkspaceID.Valid {
		location.workspaceRoot = row.DetachedWorkspaceRoot.String
		workspaceName = row.DetachedWorkspaceContainer
	}
	switchReminder, err := worktreeReminderFromRow(row, location)
	if err != nil {
		return session.Meta{}, err
	}
	rebind, err := rebindReminderFromRow(row)
	if err != nil {
		return session.Meta{}, err
	}
	goal, err := goalFromSessionRow(row)
	if err != nil {
		return session.Meta{}, err
	}
	return session.Meta{
		SessionID:                       row.ID,
		Category:                        category,
		Name:                            OptionalString(row.Name),
		FirstPromptPreview:              row.FirstPromptPreview,
		InputDraft:                      row.InputDraft.String,
		ProtectedInputDraft:             OptionalString(row.ProtectedInputDraft),
		PreviousSessionID:               previousSessionID,
		ParentAgentSessionID:            parentAgentSessionID,
		WorkspaceRoot:                   location.workspaceRoot,
		WorkspaceContainer:              sessionWorkspaceContainer(location.workspaceRoot, workspaceName),
		Continuation:                    settings.continuation,
		ConnectionID:                    settings.connection,
		ChatSettings:                    settings.chat,
		WorkflowSnapshot:                workflow,
		OriginalThinkingEffort:          originalThinking,
		RetainedToolSelection:           retained,
		CreatedAt:                       timeFromStoredTimestamp(row.CreatedAtUnixMs),
		UpdatedAt:                       timeFromStoredTimestamp(row.UpdatedAtUnixMs),
		LastSequence:                    row.LastSequence,
		ConversationEstablished:         row.ConversationEstablished != 0,
		ModelRequestCount:               row.ModelRequestCount,
		HeadlessActive:                  row.HeadlessActive != 0,
		GeneratedRecoveredWarningIssued: row.GeneratedRecoveredWarningIssued != 0,
		WorktreeReminder:                switchReminder,
		RebindReminder:                  rebind,
		Goal:                            goal,
		ActiveWorkflowAssignmentState:   assignment,
		UsageState:                      normalizeSessionUsage(usage),
		Locked:                          locked,
	}, nil
}

func normalizeSessionUsage(usage *session.UsageState) *session.UsageState {
	if usage == nil || *usage == (session.UsageState{}) {
		return nil
	}
	return usage
}

func sessionUsageEqual(left, right *session.UsageState) bool {
	if left == nil || right == nil {
		return left == right
	}
	return textutil.EqualOptional(left.InputTokens, right.InputTokens) &&
		textutil.EqualOptional(left.OutputTokens, right.OutputTokens) &&
		textutil.EqualOptional(left.CachedInputTokens, right.CachedInputTokens) &&
		textutil.EqualOptional(left.ReportedContextTokens, right.ReportedContextTokens) &&
		left.WindowTokens == right.WindowTokens &&
		left.EstimatedProviderTokens == right.EstimatedProviderTokens &&
		left.TotalInputTokens == right.TotalInputTokens &&
		left.TotalCachedInputTokens == right.TotalCachedInputTokens
}

func encodeSessionUsage(usage *session.UsageState) (sql.NullString, error) {
	if usage == nil {
		return sql.NullString{}, nil
	}
	body, err := json.Marshal(usage)
	if err != nil {
		return sql.NullString{}, fmt.Errorf("encode session usage state: %w", err)
	}
	return sql.NullString{String: string(body), Valid: true}, nil
}

func sessionWorkspaceContainer(root string, explicit sql.NullString) string {
	if explicit.Valid {
		return explicit.String
	}
	if strings.TrimSpace(root) != "" {
		return filepath.Base(root)
	}
	return ""
}

func sessionFactTimestamp(value time.Time) string {
	return value.UTC().Format(time.RFC3339Nano)
}

func optionalNonemptySessionFact(value string) sql.NullString {
	return sql.NullString{String: value, Valid: value != ""}
}

func sessionContractFacts(id string, locked *session.LockedContract) *sqlitegen.UpsertSessionContractParams {
	if locked == nil {
		return nil
	}
	var lockedAt sql.NullString
	if !locked.LockedAt.IsZero() {
		lockedAt = sql.NullString{String: sessionFactTimestamp(locked.LockedAt), Valid: true}
	}
	provider := locked.ProviderContract
	return &sqlitegen.UpsertSessionContractParams{
		SessionID: id, Model: optionalNonemptySessionFact(locked.Model),
		Temperature: locked.Temperature, MaxOutputToken: int64(locked.MaxOutputToken),
		SystemPrompt: locked.SystemPrompt, HasSystemPrompt: boolToInt64(locked.HasSystemPrompt),
		ReviewerPrompt: locked.ReviewerPrompt, HasReviewerPrompt: boolToInt64(locked.HasReviewerPrompt),
		HasEnabledTools: boolToInt64(locked.HasEnabledTools), WebSearchMode: optionalNonemptySessionFact(locked.WebSearchMode),
		ToolPreambles:                 nullableContextFactBool(locked.ToolPreambles),
		SupportsReasoningEffort:       boolToInt64(locked.ModelCapabilities.SupportsReasoningEffort),
		SupportsVisionInputs:          boolToInt64(locked.ModelCapabilities.SupportsVisionInputs),
		ProviderID:                    optionalNonemptySessionFact(provider.ProviderID),
		SupportsResponsesApi:          boolToInt64(provider.SupportsResponsesAPI),
		SupportsResponsesCompact:      boolToInt64(provider.SupportsResponsesCompact),
		SupportsPromptCacheKey:        boolToInt64(provider.SupportsPromptCacheKey),
		HasSupportsPromptCacheKey:     boolToInt64(provider.HasSupportsPromptCacheKey),
		SupportsNativeWebSearch:       boolToInt64(provider.SupportsNativeWebSearch),
		SupportsReasoningEncrypted:    boolToInt64(provider.SupportsReasoningEncrypted),
		SupportsServerSideContextEdit: boolToInt64(provider.SupportsServerSideContextEdit),
		SupportsProviderVerbosity:     nullableContextFactBool(provider.SupportsProviderVerbosity),
		IsOpenaiFirstParty:            boolToInt64(provider.IsOpenAIFirstParty), LockedAt: lockedAt,
	}
}

func lockedSessionContract(row sqlitegen.GetSessionRecordByIDRow) (*session.LockedContract, error) {
	if !row.ContractSessionID.Valid {
		return nil, nil
	}
	var lockedAt time.Time
	if row.LockedAt.Valid {
		var err error
		lockedAt, err = time.Parse(time.RFC3339Nano, row.LockedAt.String)
		if err != nil {
			return nil, fmt.Errorf("decode session contract lock time: %w", err)
		}
	}
	return &session.LockedContract{
		Model: row.Model.String, Temperature: row.Temperature.Float64, MaxOutputToken: int(row.MaxOutputToken.Int64),
		SystemPrompt: row.SystemPrompt.String, HasSystemPrompt: row.HasSystemPrompt.Int64 != 0,
		ReviewerPrompt: row.ReviewerPrompt.String, HasReviewerPrompt: row.HasReviewerPrompt.Int64 != 0,
		HasEnabledTools: row.HasEnabledTools.Int64 != 0, WebSearchMode: row.WebSearchMode.String,
		ToolPreambles: optionalContextFactBool(row.ToolPreambles),
		ModelCapabilities: session.LockedModelCapabilities{
			SupportsReasoningEffort: row.SupportsReasoningEffort.Int64 != 0,
			SupportsVisionInputs:    row.SupportsVisionInputs.Int64 != 0,
		},
		ProviderContract: session.LockedProviderCapabilities{
			ProviderID:                    row.ProviderID.String,
			SupportsResponsesAPI:          row.SupportsResponsesApi.Int64 != 0,
			SupportsResponsesCompact:      row.SupportsResponsesCompact.Int64 != 0,
			SupportsPromptCacheKey:        row.SupportsPromptCacheKey.Int64 != 0,
			HasSupportsPromptCacheKey:     row.HasSupportsPromptCacheKey.Int64 != 0,
			SupportsNativeWebSearch:       row.SupportsNativeWebSearch.Int64 != 0,
			SupportsReasoningEncrypted:    row.SupportsReasoningEncrypted.Int64 != 0,
			SupportsServerSideContextEdit: row.SupportsServerSideContextEdit.Int64 != 0,
			SupportsProviderVerbosity:     optionalContextFactBool(row.SupportsProviderVerbosity),
			IsOpenAIFirstParty:            row.IsOpenaiFirstParty.Int64 != 0,
		},
		LockedAt: lockedAt,
	}, nil
}

func goalFromSessionRow(row sqlitegen.GetSessionRecordByIDRow) (*session.GoalState, error) {
	if !row.GoalID.Valid {
		return nil, nil
	}
	createdAt, err := time.Parse(time.RFC3339Nano, row.GoalCreatedAt.String)
	if err != nil {
		return nil, fmt.Errorf("decode Session Goal creation time: %w", err)
	}
	updatedAt, err := time.Parse(time.RFC3339Nano, row.GoalUpdatedAt.String)
	if err != nil {
		return nil, fmt.Errorf("decode Session Goal update time: %w", err)
	}
	return &session.GoalState{
		ID: row.GoalID.String, Objective: row.GoalObjective.String, Status: session.GoalStatus(row.GoalStatus.String),
		CreatedAt: createdAt, UpdatedAt: updatedAt,
	}, nil
}

type sessionLocation struct {
	workspaceRoot string
	worktreeRoot  string
	cwdRelpath    string
}

func (l sessionLocation) effectiveCwd() string {
	base := l.workspaceRoot
	if l.worktreeRoot != "" {
		base = l.worktreeRoot
	}
	return effectiveWorkdirWithinRoot(base, l.cwdRelpath)
}

func sessionWorktreeSwitch(
	id string, reminder *session.WorktreeReminderState, location sessionLocation,
) (sqlitegen.UpdateSessionWorktreeReminderParams, error) {
	params := sqlitegen.UpdateSessionWorktreeReminderParams{SessionID: id}
	if reminder == nil {
		return params, nil
	}
	normalized, err := session.NormalizeWorktreeReminderState(*reminder)
	if err != nil {
		return params, fmt.Errorf("validate session worktree reminder: %w", err)
	}
	params.WorktreeReminderMode = sql.NullString{String: string(normalized.Mode), Valid: true}
	if normalized.ContextID != nil {
		params.WorktreeReminderContextID = sql.NullString{String: normalized.ContextID.String(), Valid: true}
	}
	params.WorktreeReminderBranch = NullableString(normalized.Branch)
	if normalized.Mode == session.WorktreeReminderModeExit || normalized.WorktreePath != location.worktreeRoot {
		params.WorktreeReminderWorktreePath = sql.NullString{String: normalized.WorktreePath, Valid: true}
	}
	if normalized.WorkspaceRoot != location.workspaceRoot {
		params.WorktreeReminderWorkspaceRoot = sql.NullString{String: normalized.WorkspaceRoot, Valid: true}
	}
	if normalized.EffectiveCwd != location.effectiveCwd() {
		params.WorktreeReminderEffectiveCwd = sql.NullString{String: normalized.EffectiveCwd, Valid: true}
	}
	return params, nil
}

func worktreeReminderFromRow(row sqlitegen.GetSessionRecordByIDRow, location sessionLocation) (*session.WorktreeReminderState, error) {
	if !row.WorktreeReminderMode.Valid {
		return nil, nil
	}
	reminder := session.WorktreeReminderState{
		Mode: session.WorktreeReminderMode(row.WorktreeReminderMode.String),
		WorktreeContext: session.WorktreeContext{
			Branch:       OptionalString(row.WorktreeReminderBranch),
			WorktreePath: location.worktreeRoot, WorkspaceRoot: location.workspaceRoot, EffectiveCwd: location.effectiveCwd(),
		},
	}
	if row.WorktreeReminderContextID.Valid {
		contextID, err := uuid.Parse(row.WorktreeReminderContextID.String)
		if err != nil {
			return nil, fmt.Errorf("decode session worktree reminder context id: %w", err)
		}
		reminder.ContextID = &contextID
	}
	if row.WorktreeReminderWorktreePath.Valid || reminder.Mode == session.WorktreeReminderModeExit {
		reminder.WorktreePath = row.WorktreeReminderWorktreePath.String
	}
	if row.WorktreeReminderWorkspaceRoot.Valid {
		reminder.WorkspaceRoot = row.WorktreeReminderWorkspaceRoot.String
	}
	if row.WorktreeReminderEffectiveCwd.Valid {
		reminder.EffectiveCwd = row.WorktreeReminderEffectiveCwd.String
	}
	normalized, err := session.NormalizeWorktreeReminderState(reminder)
	if err != nil {
		return nil, fmt.Errorf("validate session worktree reminder: %w", err)
	}
	return &normalized, nil
}

func sessionRebindFacts(id string, reminder *session.SessionRebindReminder) (*sqlitegen.UpsertSessionRebindReminderParams, error) {
	if reminder == nil {
		return nil, nil
	}
	normalized, err := session.NormalizeSessionRebindReminder(*reminder)
	if err != nil {
		return nil, fmt.Errorf("validate session rebind reminder: %w", err)
	}
	return &sqlitegen.UpsertSessionRebindReminderParams{
		SessionID: id, Kind: string(normalized.Kind),
		SourceProjectID: normalized.SourceProject.ID, SourceProjectName: normalized.SourceProject.Name,
		TargetProjectID: normalized.TargetProject.ID, TargetProjectName: normalized.TargetProject.Name,
		WorkingDirectory:  NullableString(normalized.WorkingDirectory),
		FailureDiagnostic: NullableString(normalized.FailureDiagnostic),
	}, nil
}

func rebindReminderFromRow(row sqlitegen.GetSessionRecordByIDRow) (*session.SessionRebindReminder, error) {
	if !row.RebindKind.Valid {
		return nil, nil
	}
	reminder, err := session.NormalizeSessionRebindReminder(session.SessionRebindReminder{
		Kind:              session.SessionRebindReminderKind(row.RebindKind.String),
		SourceProject:     serverapi.ProjectReference{ID: row.RebindSourceProjectID.String, Name: row.RebindSourceProjectName.String},
		TargetProject:     serverapi.ProjectReference{ID: row.RebindTargetProjectID.String, Name: row.RebindTargetProjectName.String},
		WorkingDirectory:  OptionalString(row.RebindWorkingDirectory),
		FailureDiagnostic: OptionalString(row.RebindFailureDiagnostic),
	})
	if err != nil {
		return nil, fmt.Errorf("validate session rebind reminder: %w", err)
	}
	return &reminder, nil
}
