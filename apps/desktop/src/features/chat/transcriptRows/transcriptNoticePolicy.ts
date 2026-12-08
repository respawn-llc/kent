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

import type { ChatTranscriptCommittedRow } from "@/api";
import { firstPresent } from "@/shared/text";

import type { TranscriptFlatRowIconTone } from "./TranscriptFlatRow";

export type TranscriptNotice = NonNullable<ChatTranscriptCommittedRow["Notice"]>;

export const decisionNoticeKeys = {
  decision_authentication: "chatTranscript.notice.decision_authentication",
  decision_fallback: "chatTranscript.notice.decision_fallback",
  decision_selection_failure: "chatTranscript.notice.decision_selection_failure",
  decision_fit_failure: "chatTranscript.notice.decision_fit_failure",
} as const;

export function decisionNoticeReason(
  reason: TranscriptNotice["Reason"],
): reason is keyof typeof decisionNoticeKeys {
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
  "agents.md",
  "skills",
  "subagents",
  "workspaces",
  "environment",
  "compaction_summary",
  "headless_mode",
  "headless_mode_exit",
  "workflow_mode",
  "active_goal_continuation",
  "agent_steer",
]);

const contextMessageTypes = new Set([
  ...markdownMessageTypes,
  "compaction_soon_reminder",
  "idle_resume_reminder",
  "handoff_future_message",
  "manual_compaction_carryover",
  "workflow_mode_exit",
  "worktree_mode",
  "worktree_mode_exit",
  "session_rebind",
  "goal",
  "background_notice",
]);

export function projectNotice(
  row: ChatTranscriptCommittedRow,
  prose: TranscriptNoticeProse,
): TranscriptNoticePolicy | null {
  const notice = row.Notice;
  if (notice === null || shouldOmitNotice(row, notice)) return null;
  if (notice.Reason === "thinking_update") {
    return { kind: "compact", summary: prose.compact, icon: Settings, tone: "neutral" };
  }
  if (notice.Reason === "reasoning_omission" || notice.Reason === "connection_fallback") {
    return {
      kind: "compact",
      summary: prose.expanded,
      icon: noticeIcon(notice),
      tone: notice.Reason === "connection_fallback" ? "warning" : "neutral",
    };
  }

  const body = isMarkdownNotice(notice)
    ? ({ kind: "markdown", text: noticeOriginalText({ ...notice, SourcePath: prose.sourcePath }) } as const)
    : ({ kind: "plain_text", text: prose.expanded } as const);
  const copyText =
    body.kind === "markdown" && notice.Reason !== "compaction" ? noticeOriginalText(notice) : prose.copyText;
  return {
    kind: "disclosure",
    summary: noticeCompactText({ ...notice, SourcePath: prose.sourcePath }, prose.compact),
    icon: noticeIcon(notice),
    iconTone: noticeIconTone(notice),
    defaultExpanded: noticeDefaultExpanded(notice, row.Visibility),
    body,
    copyText,
  };
}

function shouldOmitNotice(row: ChatTranscriptCommittedRow, notice: TranscriptNotice): boolean {
  if (row.Visibility === "hidden") return true;
  const messageType = notice.MessageType ?? null;
  if (messageType === "interruption" || notice.Diagnostic?.Code === "reviewer_status") return true;
  return (
    isKnownDeveloperContext(notice) &&
    notice.Reason !== "compaction" &&
    !hasWorktreeFacts(notice) &&
    noticeRawText(notice) === undefined
  );
}

function hasWorktreeFacts(notice: TranscriptNotice): boolean {
  return (
    (notice.MessageType === "worktree_mode" || notice.MessageType === "worktree_mode_exit") &&
    notice.Worktree !== undefined &&
    notice.Worktree !== null
  );
}

function isMarkdownNotice(notice: TranscriptNotice): boolean {
  if (notice.MessageType === "compaction_summary") {
    return (
      notice.Compaction?.Detail !== undefined &&
      notice.Compaction.Detail !== null &&
      notice.Compaction.Detail.trim().length > 0
    );
  }
  return (
    notice.MessageType !== undefined &&
    notice.MessageType !== null &&
    markdownMessageTypes.has(notice.MessageType)
  );
}

function isKnownDeveloperContext(notice: TranscriptNotice): boolean {
  return (
    notice.MessageType !== undefined &&
    notice.MessageType !== null &&
    contextMessageTypes.has(notice.MessageType)
  );
}

function noticeOriginalText(notice: TranscriptNotice): string {
  return (
    firstPresent(
      notice.Compaction?.Detail,
      notice.Diagnostic?.Detail,
      notice.LegacyText,
      notice.CondensedText,
      notice.CompactLabel,
      notice.SourcePath,
    ) ?? notice.Reason
  );
}

function noticeRawText(notice: TranscriptNotice): string | undefined {
  return firstPresent(
    notice.Compaction?.Detail,
    notice.Diagnostic?.Detail,
    notice.LegacyText,
    notice.CondensedText,
    notice.CompactLabel,
    notice.SourcePath,
  );
}

function noticeCompactText(notice: TranscriptNotice, compactText: string): string {
  if (
    notice.MessageType === "agent_steer" ||
    notice.MessageType === "workspaces" ||
    notice.MessageType === "idle_resume_reminder"
  )
    return compactText;
  const typedText = firstPresent(
    notice.CompactLabel,
    notice.CondensedText,
    notice.LegacyText,
    notice.SourcePath,
  );
  if (typedText !== undefined) return typedText;
  return firstPresent(compactText, notice.Reason) ?? notice.Reason;
}

function noticeDefaultExpanded(
  notice: TranscriptNotice,
  visibility: ChatTranscriptCommittedRow["Visibility"],
): boolean {
  if (notice.MessageType === "user_shell_command") return false;
  if (isKnownDeveloperContext(notice) || notice.Reason === "compaction") return false;
  if (notice.Diagnostic?.Code === "reviewer_suggestions") return false;
  if (notice.MessageType === "error_feedback") return true;
  if (isEmptyUnknownContext(notice, visibility)) return true;
  if (
    notice.MessageType === "runtime_diagnostic" ||
    (notice.Reason === "runtime_diagnostic" && notice.Severity !== "error")
  ) {
    return false;
  }
  return true;
}

function isEmptyUnknownContext(
  notice: TranscriptNotice,
  visibility: ChatTranscriptCommittedRow["Visibility"],
): boolean {
  const messageType = notice.MessageType;
  return (
    visibility === "detail" &&
    notice.Reason === "runtime_diagnostic" &&
    messageType !== undefined &&
    messageType !== null &&
    notice.Diagnostic?.Code === messageType &&
    !contextMessageTypes.has(messageType)
  );
}

function noticeIcon(notice: TranscriptNotice): LucideIcon {
  if (notice.Background !== undefined && notice.Background !== null) return Hourglass;
  if (notice.Severity === "error") return CircleX;
  const typedIcon = noticeMessageTypeIcon(notice);
  if (typedIcon !== undefined) return typedIcon;
  const reasonIcon = noticeReasonIcon(notice);
  if (reasonIcon !== undefined) return reasonIcon;
  const diagnosticIcon = noticeDiagnosticIcon(notice);
  if (diagnosticIcon !== undefined) return diagnosticIcon;
  return notice.Severity === "warning" ? TriangleAlert : Info;
}

function noticeMessageTypeIcon(notice: TranscriptNotice): LucideIcon | undefined {
  switch (notice.MessageType) {
    case undefined:
    case null:
      return undefined;
    case "error_feedback":
      return CircleX;
    case "user_shell_command":
      return Terminal;
    case "compaction_soon_reminder":
      return TriangleAlert;
    case "idle_resume_reminder":
      return RotateCcw;
    case "worktree_mode":
    case "worktree_mode_exit":
      return GitBranch;
    case "workflow_mode":
    case "workflow_mode_exit":
      return Workflow;
    default:
      return undefined;
  }
}

function noticeReasonIcon(notice: TranscriptNotice): LucideIcon | undefined {
  if (decisionNoticeReason(notice.Reason)) return TriangleAlert;
  switch (notice.Reason) {
    case "compaction":
      return BroomSparkles;
    case "cache_warning":
      return Database;
    case "tool_output_repair":
      return Wrench;
    case "provider_model_mismatch":
    case "connections_unavailable":
      return Server;
    case "connection_fallback":
      return TriangleAlert;
    case "legacy_untyped_notice":
    case "runtime_diagnostic":
    case "thinking_update":
    case "reasoning_omission":
      return undefined;
  }
}

function noticeDiagnosticIcon(notice: TranscriptNotice): LucideIcon | undefined {
  switch (notice.Diagnostic?.Code) {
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
  if (notice.Background != null) {
    return notice.Background.ExitCode === 0 ? "success" : "error";
  }
  if (
    notice.Severity === "error" ||
    notice.MessageType === "error_feedback" ||
    notice.Diagnostic?.Code === "reviewer_error"
  ) {
    return "error";
  }
  if (
    notice.Severity === "warning" ||
    notice.MessageType === "compaction_soon_reminder" ||
    notice.Reason === "cache_warning" ||
    notice.Reason === "tool_output_repair" ||
    notice.Reason === "provider_model_mismatch"
  ) {
    return "warning";
  }
  return "neutral";
}
