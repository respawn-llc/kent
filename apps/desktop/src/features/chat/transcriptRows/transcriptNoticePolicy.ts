import {
  CircleX,
  RotateCcw,
  Database,
  GitBranch,
  Hourglass,
  Info,
  BroomSparkles,
  Server,
  Settings,
  Terminal,
  TriangleAlert,
  Workflow,
  Wrench,
  type LucideIcon,
} from "lucide-react";

import {
  EntryVisibility,
  NoticeMessageType,
  NoticeReason,
  NoticeSeverity,
  type ChatCommittedValue,
} from "@/api";
import { firstPresent } from "@/shared/text";

import type { TranscriptFlatRowIconTone } from "./TranscriptFlatRow";

export type TranscriptNotice = ChatCommittedValue<"notice">;

export const decisionNoticeKeys = {
  [NoticeReason.DECISION_AUTHENTICATION]: "chatTranscript.notice.decision_authentication",
  [NoticeReason.DECISION_FALLBACK]: "chatTranscript.notice.decision_fallback",
  [NoticeReason.DECISION_SELECTION_FAILURE]: "chatTranscript.notice.decision_selection_failure",
  [NoticeReason.DECISION_FIT_FAILURE]: "chatTranscript.notice.decision_fit_failure",
} as const;

export function decisionNoticeReason(reason: NoticeReason): reason is keyof typeof decisionNoticeKeys {
  return Object.hasOwn(decisionNoticeKeys, reason);
}

export type TranscriptNoticeBody =
  Readonly<{ kind: "markdown"; text: string }> | Readonly<{ kind: "plain_text"; text: string }>;

export type TranscriptNoticePolicy =
  | Readonly<{
      kind: "compact";
      summary: string;
      icon: LucideIcon;
      tone: "neutral" | "warning";
    }>
  | Readonly<{
      kind: "disclosure";
      summary: string;
      icon: LucideIcon;
      iconTone: TranscriptFlatRowIconTone;
      defaultExpanded: boolean;
      body: TranscriptNoticeBody;
      copyText: string;
    }>;

export type TranscriptNoticeProse = Readonly<{
  expanded: string;
  compact: string;
  copyText: string;
  sourcePath: string | null;
}>;

const markdownMessageTypes = new Set([
  NoticeMessageType.AGENTS_MD,
  NoticeMessageType.SKILLS,
  NoticeMessageType.SUBAGENTS,
  NoticeMessageType.WORKSPACES,
  NoticeMessageType.ENVIRONMENT,
  NoticeMessageType.COMPACTION_SUMMARY,
  NoticeMessageType.HEADLESS_MODE,
  NoticeMessageType.HEADLESS_MODE_EXIT,
  NoticeMessageType.WORKFLOW_MODE,
  NoticeMessageType.ACTIVE_GOAL_CONTINUATION,
  NoticeMessageType.AGENT_STEER,
]);

const contextMessageTypes = new Set([
  ...markdownMessageTypes,
  NoticeMessageType.COMPACTION_SOON_REMINDER,
  NoticeMessageType.IDLE_RESUME_REMINDER,
  NoticeMessageType.HANDOFF_FUTURE_MESSAGE,
  NoticeMessageType.COMPACTION_PRESERVED_USER_MESSAGE,
  NoticeMessageType.WORKFLOW_MODE_EXIT,
  NoticeMessageType.WORKTREE_MODE,
  NoticeMessageType.WORKTREE_MODE_EXIT,
  NoticeMessageType.SESSION_REBIND,
  NoticeMessageType.GOAL,
  NoticeMessageType.BACKGROUND_NOTICE,
]);

export function projectNotice(
  visibility: EntryVisibility,
  notice: TranscriptNotice,
  prose: TranscriptNoticeProse,
): TranscriptNoticePolicy | null {
  if (shouldOmitNotice(visibility, notice)) return null;
  if (notice.reason === NoticeReason.THINKING_UPDATE) {
    return { kind: "compact", summary: prose.compact, icon: Settings, tone: "neutral" };
  }
  if (
    notice.reason === NoticeReason.REASONING_OMISSION ||
    notice.reason === NoticeReason.CONNECTION_FALLBACK
  ) {
    return {
      kind: "compact",
      summary: prose.expanded,
      icon: noticeIcon(notice),
      tone: notice.reason === NoticeReason.CONNECTION_FALLBACK ? "warning" : "neutral",
    };
  }

  const body = isMarkdownNotice(notice)
    ? ({ kind: "markdown", text: noticeOriginalText(notice, prose.sourcePath) } as const)
    : ({ kind: "plain_text", text: prose.expanded } as const);
  const copyText =
    body.kind === "markdown" && notice.reason !== NoticeReason.COMPACTION
      ? noticeOriginalText(notice)
      : prose.copyText;
  return {
    kind: "disclosure",
    summary: noticeCompactText(notice, prose),
    icon: noticeIcon(notice),
    iconTone: noticeIconTone(notice),
    defaultExpanded: noticeDefaultExpanded(notice, visibility),
    body,
    copyText,
  };
}

function shouldOmitNotice(visibility: EntryVisibility, notice: TranscriptNotice): boolean {
  if (visibility === EntryVisibility.HIDDEN) return true;
  if (notice.reason === NoticeReason.PRESERVED_INSTRUCTIONS) return notice.preservedInstructions.length === 0;
  const messageType = notice.messageType ?? null;
  if (messageType === NoticeMessageType.INTERRUPTION || notice.diagnostic?.code === "reviewer_status")
    return true;
  return (
    isKnownDeveloperContext(notice) &&
    notice.reason !== NoticeReason.COMPACTION &&
    !hasWorktreeFacts(notice) &&
    noticeRawText(notice) === undefined
  );
}

function hasWorktreeFacts(notice: TranscriptNotice): boolean {
  return (
    (notice.messageType === NoticeMessageType.WORKTREE_MODE ||
      notice.messageType === NoticeMessageType.WORKTREE_MODE_EXIT) &&
    notice.worktree !== undefined
  );
}

function isMarkdownNotice(notice: TranscriptNotice): boolean {
  if (notice.messageType === NoticeMessageType.COMPACTION_SUMMARY) {
    return notice.compaction?.detail !== undefined && notice.compaction.detail.trim().length > 0;
  }
  return notice.messageType !== undefined && markdownMessageTypes.has(notice.messageType);
}

function isKnownDeveloperContext(notice: TranscriptNotice): boolean {
  return notice.messageType !== undefined && contextMessageTypes.has(notice.messageType);
}

function noticeOriginalText(notice: TranscriptNotice, sourcePath = notice.sourcePath ?? null): string {
  return (
    firstPresent(
      notice.compaction?.detail,
      notice.diagnostic?.detail,
      notice.legacyText,
      notice.condensedText,
      notice.compactLabel,
      sourcePath,
    ) ?? noticeReasonLabel(notice)
  );
}

function noticeRawText(notice: TranscriptNotice): string | undefined {
  return firstPresent(
    notice.compaction?.detail,
    notice.diagnostic?.detail,
    notice.legacyText,
    notice.condensedText,
    notice.compactLabel,
    notice.sourcePath,
  );
}

export function noticeReasonLabel(notice: TranscriptNotice): string {
  return NoticeReason[notice.reason].toLowerCase();
}

function noticeCompactText(notice: TranscriptNotice, { compact, sourcePath }: TranscriptNoticeProse): string {
  if (
    notice.reason === NoticeReason.PRESERVED_INSTRUCTIONS ||
    notice.messageType === NoticeMessageType.AGENT_STEER ||
    notice.messageType === NoticeMessageType.WORKSPACES ||
    notice.messageType === NoticeMessageType.IDLE_RESUME_REMINDER
  )
    return compact;
  const typedText = firstPresent(notice.compactLabel, notice.condensedText, notice.legacyText, sourcePath);
  if (typedText !== undefined) return typedText;
  return firstPresent(compact) ?? noticeReasonLabel(notice);
}

function noticeDefaultExpanded(notice: TranscriptNotice, visibility: EntryVisibility): boolean {
  if (notice.messageType === NoticeMessageType.USER_SHELL_COMMAND) return false;
  if (
    isKnownDeveloperContext(notice) ||
    notice.reason === NoticeReason.COMPACTION ||
    notice.reason === NoticeReason.PRESERVED_INSTRUCTIONS
  )
    return false;
  if (notice.diagnostic?.code === "reviewer_suggestions") return false;
  if (notice.messageType === NoticeMessageType.ERROR_FEEDBACK) return true;
  if (isEmptyUnknownContext(notice, visibility)) return true;
  if (notice.reason === NoticeReason.RUNTIME_DIAGNOSTIC && notice.severity !== NoticeSeverity.ERROR) {
    return false;
  }
  return true;
}

function isEmptyUnknownContext(notice: TranscriptNotice, visibility: EntryVisibility): boolean {
  const messageType = notice.messageType;
  return (
    visibility === EntryVisibility.DETAIL &&
    notice.reason === NoticeReason.RUNTIME_DIAGNOSTIC &&
    ((messageType === NoticeMessageType.REVIEWER_FEEDBACK &&
      notice.diagnostic?.code === "reviewer_feedback") ||
      (messageType === NoticeMessageType.CUSTOM_TOOL_CALL_OUTPUT &&
        notice.diagnostic?.code === "custom_tool_call_output"))
  );
}

function noticeIcon(notice: TranscriptNotice): LucideIcon {
  if (notice.background !== undefined) return Hourglass;
  if (notice.severity === NoticeSeverity.ERROR) return CircleX;
  const typedIcon = noticeMessageTypeIcon(notice);
  if (typedIcon !== undefined) return typedIcon;
  const reasonIcon = noticeReasonIcon(notice);
  if (reasonIcon !== undefined) return reasonIcon;
  const diagnosticIcon = noticeDiagnosticIcon(notice);
  if (diagnosticIcon !== undefined) return diagnosticIcon;
  return notice.severity === NoticeSeverity.WARNING ? TriangleAlert : Info;
}

const noticeMessageTypeIcons: Partial<Record<NoticeMessageType, LucideIcon>> = {
  [NoticeMessageType.ERROR_FEEDBACK]: CircleX,
  [NoticeMessageType.USER_SHELL_COMMAND]: Terminal,
  [NoticeMessageType.COMPACTION_SOON_REMINDER]: TriangleAlert,
  [NoticeMessageType.IDLE_RESUME_REMINDER]: RotateCcw,
  [NoticeMessageType.WORKTREE_MODE]: GitBranch,
  [NoticeMessageType.WORKTREE_MODE_EXIT]: GitBranch,
  [NoticeMessageType.WORKFLOW_MODE]: Workflow,
  [NoticeMessageType.WORKFLOW_MODE_EXIT]: Workflow,
};

function noticeMessageTypeIcon(notice: TranscriptNotice): LucideIcon | undefined {
  return notice.messageType === undefined ? undefined : noticeMessageTypeIcons[notice.messageType];
}

const noticeReasonIcons: Record<
  Exclude<NoticeReason, keyof typeof decisionNoticeKeys>,
  LucideIcon | undefined
> = {
  [NoticeReason.COMPACTION]: BroomSparkles,
  [NoticeReason.PRESERVED_INSTRUCTIONS]: BroomSparkles,
  [NoticeReason.CACHE_WARNING]: Database,
  [NoticeReason.TOOL_OUTPUT_REPAIR]: Wrench,
  [NoticeReason.PROVIDER_MODEL_MISMATCH]: Server,
  [NoticeReason.CONNECTIONS_UNAVAILABLE]: Server,
  [NoticeReason.CONNECTION_FALLBACK]: TriangleAlert,
  [NoticeReason.LEGACY_UNTYPED_NOTICE]: undefined,
  [NoticeReason.RUNTIME_DIAGNOSTIC]: undefined,
  [NoticeReason.THINKING_UPDATE]: undefined,
  [NoticeReason.REASONING_OMISSION]: undefined,
  [NoticeReason.UNSPECIFIED]: undefined,
};

function noticeReasonIcon(notice: TranscriptNotice): LucideIcon | undefined {
  return decisionNoticeReason(notice.reason) ? TriangleAlert : noticeReasonIcons[notice.reason];
}

function noticeDiagnosticIcon(notice: TranscriptNotice): LucideIcon | undefined {
  switch (notice.diagnostic?.code) {
    case undefined:
      return undefined;
    case "reviewer_error":
      return CircleX;
    case "reviewer_suggestions":
      return Info;
    default:
      return undefined;
  }
}

function noticeIconTone(notice: TranscriptNotice): TranscriptFlatRowIconTone {
  if (notice.background != null) {
    return notice.background.exitCode === 0n ? "success" : "error";
  }
  if (
    notice.severity === NoticeSeverity.ERROR ||
    notice.messageType === NoticeMessageType.ERROR_FEEDBACK ||
    notice.diagnostic?.code === "reviewer_error"
  ) {
    return "error";
  }
  if (
    notice.severity === NoticeSeverity.WARNING ||
    notice.messageType === NoticeMessageType.COMPACTION_SOON_REMINDER ||
    notice.reason === NoticeReason.CACHE_WARNING ||
    notice.reason === NoticeReason.TOOL_OUTPUT_REPAIR ||
    notice.reason === NoticeReason.PROVIDER_MODEL_MISMATCH
  ) {
    return "warning";
  }
  return "neutral";
}
