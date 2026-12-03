import * as R from "@app/server-api-contract/gen/kent/api/runtime/runtime_pb";
import { sessionCategoryFromGenerated } from "./clientCatalog";
import type { SessionExecutionTarget } from "@app/server-api-contract/gen/kent/api/worktree/worktree_pb";
import type {
  ChatActivityFacts,
  ChatActiveKind,
  ChatActiveStepReason,
  ChatExecutionFacts,
  ChatTranscriptPayloadByKind,
} from "./chatTranscriptTypes";
import type { ChatMainViewRead, ChatRuntimeStatus } from "./chatTypes";
import { chatExecutionTarget, chatRuntimeActivity } from "./chatProjection";
import { goalFactFromWire } from "./chatGoal";
import { ContractError } from "./errors";
import { enumValue, safeNumber } from "./chatWire";
import { projectAvailability } from "./clientProject";

export function activeKind(value: R.ActivityActiveKind): ChatActiveKind {
  return enumValue(value, {
    [R.ActivityActiveKind.RUNTIME_ACTIVITY_ACTIVE_KIND_USER_TURN]: "user_turn",
    [R.ActivityActiveKind.RUNTIME_ACTIVITY_ACTIVE_KIND_WORKFLOW_TURN]: "workflow_turn",
    [R.ActivityActiveKind.RUNTIME_ACTIVITY_ACTIVE_KIND_GOAL_LOOP]: "goal_loop",
    [R.ActivityActiveKind.RUNTIME_ACTIVITY_ACTIVE_KIND_COMPACTION]: "compaction",
    [R.ActivityActiveKind.RUNTIME_ACTIVITY_ACTIVE_KIND_USER_SHELL]: "user_shell",
    [R.ActivityActiveKind.RUNTIME_ACTIVITY_ACTIVE_KIND_BACKGROUND]: "background",
    [R.ActivityActiveKind.RUNTIME_ACTIVITY_ACTIVE_KIND_RUNTIME_MAINTENANCE]: "runtime_maintenance",
  });
}

function activeStepReason(value: R.ActiveStepReason): ChatActiveStepReason {
  return enumValue(value, {
    [R.ActiveStepReason.RUNTIME_ACTIVE_STEP_REASON_MODEL_PROVIDER_OVERLOAD_POLLING]:
      "provider_overload_polling",
  });
}

export function executionFacts(value: SessionExecutionTarget): ChatExecutionFacts {
  return {
    WorkspaceID: value.workspaceId ?? null,
    WorkspaceName: value.workspaceName,
    WorkspaceRoot: value.workspaceRoot,
    WorkspaceAvailability: projectAvailability(value.workspaceAvailability),
    Worktree:
      value.worktree === undefined
        ? null
        : {
            ID: value.worktree.id,
            Name: value.worktree.name,
            Root: value.worktree.root,
            Availability: projectAvailability(value.worktree.availability),
          },
    CwdRelpath: value.cwdRelpath,
    EffectiveWorkdir: value.effectiveWorkdir,
  };
}

export function activityFacts(value: R.Activity): ChatActivityFacts {
  return {
    State: enumValue(value.state, {
      [R.ActivityState.RUNTIME_ACTIVITY_UNAVAILABLE]: "unavailable",
      [R.ActivityState.RUNTIME_ACTIVITY_REGISTERED_IDLE]: "registered_idle",
      [R.ActivityState.RUNTIME_ACTIVITY_STARTING]: "starting",
      [R.ActivityState.RUNTIME_ACTIVITY_RUNNING]: "running",
      [R.ActivityState.RUNTIME_ACTIVITY_AWAITING_PROMPT]: "awaiting_prompt",
      [R.ActivityState.RUNTIME_ACTIVITY_DRAINING]: "draining",
      [R.ActivityState.RUNTIME_ACTIVITY_CLOSING]: "closing",
    }),
    ActiveStep:
      value.activeStep === undefined
        ? null
        : {
            StepID: value.activeStep.stepId,
            ActiveKind: activeKind(value.activeStep.activeKind),
            ...(value.activeStep.reason === undefined
              ? {}
              : { Reason: activeStepReason(value.activeStep.reason) }),
          },
    Reviewer: enumValue(value.reviewer, {
      [R.ReviewerActivity.INACTIVE]: "inactive",
      [R.ReviewerActivity.INVOKING]: "invoking",
      [R.ReviewerActivity.ADDRESSING_FEEDBACK]: "addressing_feedback",
    }),
    QueueAccepting: value.queueAccepting,
    DiagnosticRecovery: value.diagnosticRecovery,
  };
}

export function readModelUpdate(
  value: R.ReadModelUpdateValid,
): ChatTranscriptPayloadByKind["runtime_read_model_update"] {
  const version = value.version;
  return {
    Version: {
      Epoch: version.epoch,
      Generation: safeNumber(version.generation),
      Sequence: safeNumber(version.sequence),
    },
    Activity: activityFacts(value.activity),
  };
}

export function contextUsage(value: R.ContextUsage): ChatTranscriptPayloadByKind["context_usage"] {
  return {
    UsedTokens: value.usedTokens,
    WindowTokens: value.windowTokens,
    CacheHitPercent: value.cacheHitPercent ?? null,
  };
}

function runtimeStatus(value: R.StatusValid): ChatRuntimeStatus {
  const usage = value.contextUsage;
  return {
    reviewerFrequency: value.reviewerFrequency,
    reviewerEnabled: value.reviewerEnabled,
    autoCompactionEnabled: value.autoCompactionEnabled,
    questionsEnabled: value.questionsEnabled,
    fastModeAvailable: value.fastModeAvailable,
    fastModeEnabled: value.fastModeEnabled,
    previousSessionID: value.previousSessionId ?? null,
    parentAgentSessionID: value.parentAgentSessionId ?? null,
    navigationTargetSessionID: value.navigationTargetSessionId ?? null,
    thinkingLevel: value.thinkingLevel,
    compactionMode: value.compactionMode,
    contextUsage: {
      usedTokens: usage.usedTokens,
      windowTokens: usage.windowTokens,
      cacheHitPercent: usage.cacheHitPercent ?? 0,
      hasCacheHitPercentage: usage.cacheHitPercent !== undefined,
    },
    compactionCount: value.compactionCount,
    workflowSession:
      value.workflowSession === undefined
        ? null
        : {
            taskID: value.workflowSession.taskId,
            workflowID: value.workflowSession.workflowId,
          },
  };
}

export function mainView(value: R.MainViewValid, sessionID: string): ChatMainViewRead {
  const session = value.session;
  if (session.sessionId !== sessionID)
    throw new ContractError("Session Main View does not match the requested Session.");
  const version = value.version;
  const status = value.status;
  return {
    mainView: {
      version: {
        epoch: version.epoch,
        generation: safeNumber(version.generation),
        sequence: safeNumber(version.sequence),
      },
      status: runtimeStatus(status),
      sessionID: session.sessionId,
      sessionName: session.sessionName ?? null,
      category: sessionCategoryFromGenerated(session.category),
      shortID: session.shortId ?? null,
      executionTarget: chatExecutionTarget(executionFacts(session.executionTarget)),
      activity: chatRuntimeActivity(activityFacts(value.activity)),
    },
    goal: goalFactFromWire(status.goal),
  };
}
