import type { StreamFailureCode } from "@app/server-api-contract/gen/kent/api/shared/foundation_pb";
import type { SessionCategory } from "./models";
import type * as Stream from "effect/Stream";
import type { PendingPrompt } from "./promptModels";
import type { PromptAnswerBatchInput, PromptAnswerBatchResponse } from "./clientInputs";
import type {
  ChatGoalFact,
  ChatGoalMutationResult,
  ChatGoalObservation,
  ChatGoalSetResult,
  ChatGoalSetTarget,
} from "./chatGoal";
import type {
  ChatSettings,
  ChatSettingsSessionFacts,
  ChatSettingsRead,
  ChatSettingsMutation,
  ChatSettingsMutationResponse,
} from "./chatSettingsTypes";
export type { ChatSettings } from "./chatSettingsTypes";
import type {
  ChatActiveStepReason,
  ChatTranscriptMessage,
  ChatTranscriptPayloadByKind,
} from "./chatTranscriptTypes";
import type {
  PendingWork,
  PendingWorkIdentity,
  PendingWorkItemID,
  PendingWorkRestoration,
} from "./pendingWork";
export type {
  ChatTranscriptKind,
  ChatTranscriptMessage,
  ChatTranscriptMessageByKind,
  ChatTranscriptPayload,
  ChatTranscriptPayloadByKind,
} from "./chatTranscriptTypes";

export type ChatWorkspaceSelector = Readonly<{ workspaceID: string } | { workspaceRoot: string }>;
export type ChatProjectTarget = Readonly<{ projectID: string; workspace: ChatWorkspaceSelector }>;
export type ChatSessionTarget = Readonly<{ projectID: string; sessionID: string }>;
export type ChatContextTarget = ChatSessionTarget;
export type ChatSettingsTarget =
  (ChatProjectTarget & Readonly<{ kind: "new_chat" }>) | (ChatSessionTarget & Readonly<{ kind: "session" }>);
export type InitialChatSettings = Readonly<{
  agentRole: string;
  supervisor: "off" | "edits" | "all";
  thinking: string | null;
  fast: boolean | null;
  questionsEnabled: boolean;
  autoCompactionEnabled: boolean;
}>;
export type ChatMutationTarget =
  | (ChatSessionTarget & Readonly<{ kind: "session" }>)
  | (ChatProjectTarget &
      Readonly<{
        kind: "new_chat";
        initialSettings: InitialChatSettings;
        name: string | null;
        worktreeSelector: string | null;
      }>);
export type ChatActivation =
  | Readonly<{ kind: "text"; text: string }>
  | Readonly<{
      kind: "command";
      catalogIdentity: string;
      token: string;
      separatorWhitespace: string;
      arguments: string;
    }>;
export type ChatInputMutationResult = Readonly<{
  sessionID: string;
  outcome:
    | Readonly<{
        kind: "accepted";
        queueItemID: PendingWorkItemID;
        disposition: "started_turn" | "started_shell" | "pending_steer" | "pending_queue";
        diagnostic: ChatAcceptedDiagnostic | null;
      }>
    | Readonly<{
        kind: "not_accepted";
        reason: ChatNotAcceptedReason;
      }>;
}>;
export type ChatNotAcceptedReason =
  | Readonly<{ kind: "canceled" }>
  | Readonly<{ kind: "runtime_unavailable" }>
  | Readonly<{ kind: "pending_work_capacity" }>
  | Readonly<{ kind: "prompt_catalog_read"; command: string | null }>
  | Readonly<{ kind: "prompt_command_not_found"; command: string }>
  | Readonly<{ kind: "prompt_command_read"; command: string }>
  | Readonly<{ kind: "too_soon" }>
  | Readonly<{ kind: "disabled" }>
  | Readonly<{ kind: "active" }>
  | Readonly<{ kind: "internal_failure"; operation: string | null; cause: string | null }>;
export type ChatAcceptedDiagnostic = Readonly<{
  kind: "prompt_history_failure" | "internal_failure";
  operation: string | null;
  cause: string | null;
}>;
export type ChatCompactionInvocation = Readonly<{
  token: "/compact";
  separatorWhitespace: string;
  rawGuidance: string;
}>;
export type ChatCompactionResult = Readonly<{
  sessionID: string;
  outcome:
    | Readonly<{
        kind: "accepted";
        diagnostic: ChatAcceptedDiagnostic | null;
      }>
    | Readonly<{ kind: "not_accepted"; reason: ChatNotAcceptedReason }>;
}>;
export type ChatForkEditInput = Readonly<{ rollbackTargetID: string; initialInput: string }>;

export type ChatMainView = Readonly<{
  version: Readonly<{ epoch: string; generation: number; sequence: number }>;
  status: ChatRuntimeStatus;
  sessionID: string;
  sessionName: string | null;
  category: SessionCategory;
  shortID: bigint | null;
  executionTarget: ChatExecutionTarget;
  activity: ChatRuntimeActivity;
}>;
export type ChatMainViewRead = Readonly<{ mainView: ChatMainView; goal: ChatGoalFact }>;
export type ChatExecutionTarget = Readonly<{
  workspaceID: string | null;
  workspaceName: string;
  workspaceRoot: string;
  workspaceAvailability: "available" | "missing" | "inaccessible" | "unlinked";
  worktree: Readonly<{ ID: string; Name: string; Root: string; Availability: string }> | null;
  cwdRelpath: string;
  effectiveWorkdir: string;
}>;
export type ChatRuntimeStatus = Readonly<{
  reviewerFrequency: string;
  reviewerEnabled: boolean;
  autoCompactionEnabled: boolean;
  questionsEnabled: boolean;
  fastModeAvailable: boolean;
  fastModeEnabled: boolean;
  previousSessionID: string | null;
  parentAgentSessionID: string | null;
  navigationTargetSessionID: string | null;
  thinkingLevel: string;
  compactionMode: string;
  contextUsage: Readonly<{
    usedTokens: number;
    windowTokens: number;
    cacheHitPercent: number;
    hasCacheHitPercentage: boolean;
  }>;
  compactionCount: number;
  workflowSession: Readonly<{ taskID: string; workflowID: string }> | null;
}>;
export type ChatRuntimeActivity = Readonly<{
  state:
    "unavailable" | "registered_idle" | "starting" | "running" | "awaiting_prompt" | "draining" | "closing";
  activeStep: Readonly<{
    stepID: string;
    activeKind: NonNullable<
      ChatTranscriptPayloadByKind["runtime_read_model_update"]["Activity"]["ActiveStep"]
    >["ActiveKind"];
    reason?: ChatActiveStepReason;
  }> | null;
  reviewer: "inactive" | "invoking" | "addressing_feedback";
  queueAccepting: boolean;
  diagnosticRecovery: boolean;
}>;
export type ChatContext = Readonly<{
  contextWindowTokens: number;
  usedTokens: number;
  remainingTokens: number;
  automaticThresholdTokens: number;
  autoCompactionEnabled: boolean;
  compactionMode: string;
  completedCompactionCount: number;
  compactionRunning: boolean;
  manualCompactAvailable: boolean;
}>;
export type ChatTranscriptPage = Readonly<{
  sessionID: string;
  olderCursor: number | null;
  hasMoreAbove: boolean;
  newerCursor: number | null;
  hasMoreBelow: boolean;
  latestRollbackCandidate: Readonly<{ user_message_seq: number; candidate_page_end_byte: number }> | null;
  entries: readonly ChatTranscriptCommittedRow[];
}>;
export type ChatTranscriptCommittedRow = ChatTranscriptPayloadByKind["committed_row"];
export type ChatTranscriptCompletion = Readonly<{
  code: StreamFailureCode | null;
  message: string | null;
  reason: "subscriber_overflow" | "contract_violation" | null;
}>;
export type ChatTranscriptObservation =
  | Readonly<{ kind: "open" }>
  | Readonly<{ kind: "event"; event: ChatTranscriptMessage }>
  | Readonly<{ kind: "complete"; completion: ChatTranscriptCompletion }>
  | Readonly<{ kind: "error"; error: Error }>;
export type ChatGoalStreamObservation =
  | Readonly<{ kind: "open" }>
  | Readonly<{ kind: "event"; event: ChatGoalObservation }>
  | Readonly<{ kind: "complete"; code: StreamFailureCode | null; message: string | null }>
  | Readonly<{ kind: "error"; error: Error }>;
export type ChatSessionNameMutation = Readonly<{ kind: "set"; name: string }> | Readonly<{ kind: "clear" }>;
export type ChatSettingsSnapshot = Readonly<{
  sessionName: string | null;
  settings: ChatSettings;
  session: ChatSettingsSessionFacts;
}>;
export type ChatSettingsObservation =
  Readonly<{ kind: "snapshot"; snapshot: ChatSettingsSnapshot }> | Readonly<{ kind: "error"; error: Error }>;
export type ChatApi = Readonly<{
  planNewChat(target: Extract<ChatMutationTarget, { kind: "new_chat" }>, draft: string): Promise<string>;
  subscribeSettings(
    target: ChatSessionTarget,
    reportOverflow: () => Promise<void>,
  ): Stream.Stream<ChatSettingsObservation>;
  setSessionName(target: ChatSessionTarget, mutation: ChatSessionNameMutation): Promise<void>;
  getCommandCatalog(
    target: ChatSettingsTarget,
  ): Promise<readonly Readonly<{ name: string; preview: string }>[]>;
  getDraft(target: ChatSessionTarget): Promise<Readonly<{ input: string; protectedInput: string | null }>>;
  getPromptHistory(target: ChatSessionTarget): Promise<readonly string[]>;
  resolveViewedImageOriginalSource(
    target: ChatSessionTarget,
    path: string,
    signal?: AbortSignal,
  ): Promise<string>;
  persistDraft(target: ChatSessionTarget, input: string, protectedInput?: string | null): Promise<void>;
  listPendingPrompts(target: ChatSessionTarget): Promise<readonly PendingPrompt[]>;
  answerPromptBatch(input: PromptAnswerBatchInput): Promise<PromptAnswerBatchResponse>;
  steer(
    target: ChatMutationTarget,
    activation: ChatActivation,
    queueItemID: PendingWorkItemID,
  ): Promise<ChatInputMutationResult>;
  queue(
    target: ChatMutationTarget,
    activation: ChatActivation,
    queueItemID: PendingWorkItemID,
  ): Promise<ChatInputMutationResult>;
  compact(target: ChatMutationTarget, invocation: ChatCompactionInvocation): Promise<ChatCompactionResult>;
  stop(target: ChatSessionTarget): Promise<"stopped" | "idle">;
  forkEdit(target: ChatSessionTarget, input: ChatForkEditInput): Promise<string>;
  listPendingWork(target: ChatSessionTarget): Promise<PendingWork>;
  removePendingWork(target: ChatSessionTarget, itemID: PendingWorkIdentity): Promise<PendingWorkRestoration>;
  getMainView(target: ChatSessionTarget): Promise<ChatMainViewRead>;
  getGoal(target: ChatSessionTarget): Promise<ChatGoalFact>;
  setGoal(target: ChatGoalSetTarget, objective: string): Promise<ChatGoalSetResult>;
  pauseGoal(target: ChatSessionTarget): Promise<ChatGoalMutationResult>;
  resumeGoal(target: ChatSessionTarget): Promise<ChatGoalMutationResult>;
  completeGoal(target: ChatSessionTarget): Promise<ChatGoalMutationResult>;
  clearGoal(target: ChatSessionTarget): Promise<ChatGoalMutationResult>;
  getContext(target: ChatContextTarget): Promise<ChatContext>;
  getSettings(target: ChatSettingsTarget): Promise<ChatSettingsRead>;
  mutateSettings(
    target: ChatSessionTarget,
    operation: ChatSettingsMutation,
  ): Promise<ChatSettingsMutationResponse>;
  getTranscriptPage(
    target: ChatSessionTarget,
    cursor?: Readonly<{ direction: "older" | "newer"; value: number }>,
  ): Promise<ChatTranscriptPage>;
  subscribeTranscript(
    target: ChatSessionTarget,
    reportOverflow: () => Promise<void>,
  ): Stream.Stream<ChatTranscriptObservation>;
  subscribeGoal(
    target: ChatSessionTarget,
    reportOverflow: (value: ChatGoalStreamObservation) => Promise<void>,
  ): Stream.Stream<ChatGoalStreamObservation>;
}>;
