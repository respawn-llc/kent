import { useTranslation } from "react-i18next";
import { cx } from "@/ui";
import { StaticMarkdown } from "@/ui/markdown";

import type { ChatTranscriptCommittedRow } from "@/api";
import { basename, usePathFormatter } from "@/app-facade";
import { firstPresent } from "@/shared/text";

import { projectNotice, type TranscriptNotice, type TranscriptNoticeProse } from "./transcriptNoticePolicy";
import { TranscriptFlatRow, type TranscriptFlatRowIconTone } from "./TranscriptFlatRow";
import { TranscriptDiagnosticRow } from "./TranscriptDiagnosticRow";
import { connectionsUnavailableText, providerRefusalText } from "./providerRefusalText";

export function TranscriptNoticeRow({ row }: Readonly<{ row: ChatTranscriptCommittedRow }>) {
  const { t } = useTranslation();
  const formatPath = usePathFormatter();
  if (row.Kind !== "notice") return null;

  const notice = row.Notice;
  if (notice === null) return null;
  const policy = projectNotice(row, noticeProse(notice, t, formatPath));
  if (policy === null) return null;
  const Icon = policy.icon;
  if (policy.kind === "compact") {
    return (
      <p
        className={cx(
          "chat-transcript-row-body flex min-w-0 items-start gap-[var(--space-2)] px-[var(--space-2)] py-[var(--space-1)] text-sm",
          policy.tone === "warning" ? "text-[var(--color-warning)]" : "text-[var(--color-muted)]",
        )}
        data-transcript-collapsed
      >
        <Icon className="size-4 shrink-0" />
        <span className="min-w-0 flex-1 whitespace-normal break-words">{policy.summary}</span>
      </p>
    );
  }

  if (isAlwaysVisibleDiagnostic(notice)) {
    return (
      <TranscriptDiagnosticRow
        text={policy.copyText}
        icon={<Icon className="size-4" />}
        tone={notice.Severity === "warning" || notice.Reason === "cache_warning" ? "warning" : "error"}
      />
    );
  }
  const summaryAccent = noticeSummaryAccent(notice, policy.iconTone);
  return (
    <TranscriptFlatRow
      textTone="secondary"
      body={
        policy.body.kind === "markdown" ? (
          <StaticMarkdown value={policy.body.text} />
        ) : (
          <p
            className={`chat-transcript-row-body${notice.MessageType === "user_shell_command" ? " font-mono" : ""}`}
          >
            {policy.body.text}
          </p>
        )
      }
      copyText={policy.copyText}
      defaultExpanded={policy.defaultExpanded}
      icon={<Icon className={cx("size-4", summaryAccent, worktreeIconAccent(notice))} />}
      iconTone={policy.iconTone}
      summary={
        <span className={cx(summaryAccent, notice.MessageType === "user_shell_command" && "font-mono")}>
          {policy.summary}
        </span>
      }
    />
  );
}

function isAlwaysVisibleDiagnostic(notice: TranscriptNotice): boolean {
  return (
    notice.Severity === "error" ||
    notice.MessageType === "error_feedback" ||
    notice.Reason === "cache_warning" ||
    notice.Reason === "provider_refusal"
  );
}

function noticeSummaryAccent(
  notice: TranscriptNotice,
  iconTone: TranscriptFlatRowIconTone,
): string | undefined {
  if (notice.Background != null) return undefined;
  if (iconTone === "error") return "text-[var(--color-error)]";
  return notice.Reason === "compaction" ? "text-[var(--color-secondary)]" : undefined;
}

function worktreeIconAccent(notice: TranscriptNotice): string | undefined {
  return notice.MessageType === "worktree_mode" || notice.MessageType === "worktree_mode_exit"
    ? "text-[var(--color-primary)]"
    : undefined;
}

type Translate = ReturnType<typeof useTranslation>["t"];

function noticeProse(
  notice: TranscriptNotice,
  t: Translate,
  formatPath: (path: string) => string,
): TranscriptNoticeProse {
  return {
    expanded: structuredNoticeText(notice, t, true, formatPath),
    copyText: structuredNoticeText(notice, t, true, (path) => path),
    sourcePath: notice.SourcePath == null ? null : formatPath(notice.SourcePath),
    compact: compactNoticeText(notice, t, formatPath),
  };
}

function compactNoticeText(
  notice: TranscriptNotice,
  t: Translate,
  formatPath: (path: string) => string,
): string {
  switch (notice.MessageType) {
    case "agent_steer":
      return t("chatTranscript.notice.agentSteer");
    case "workspaces":
      return t("chatTranscript.notice.projectWorkspaces");
    case "idle_resume_reminder":
      return t("chatTranscript.notice.idleResumeReminder");
    case undefined:
    case null:
    default:
      return structuredNoticeText(notice, t, false, formatPath);
  }
}

function structuredNoticeText(
  notice: TranscriptNotice,
  t: Translate,
  expanded: boolean,
  formatPath: (path: string) => string,
): string {
  const sourcePath = notice.SourcePath == null ? null : formatPath(notice.SourcePath);
  const reasonText = reasonNoticeText(notice, t, expanded);
  if (reasonText !== undefined) return reasonText;
  const worktreeText = worktreeNoticeText(notice, t, expanded, formatPath);
  if (worktreeText !== undefined) return worktreeText;
  if (notice.MessageType === "session_rebind" && notice.Diagnostic?.Detail === undefined) {
    return t("chatTranscript.notice.sessionRebind");
  }
  return expanded
    ? (firstPresent(
        notice.Diagnostic?.Detail,
        notice.LegacyText,
        notice.CondensedText,
        notice.CompactLabel,
        sourcePath,
        notice.Reason,
      ) ?? notice.Reason)
    : (firstPresent(
        notice.CondensedText,
        notice.LegacyText,
        notice.CompactLabel,
        sourcePath,
        notice.Diagnostic?.Detail,
        notice.Reason,
      ) ?? notice.Reason);
}

function reasonNoticeText(notice: TranscriptNotice, t: Translate, expanded: boolean): string | undefined {
  switch (notice.Reason) {
    case "thinking_update":
      return t("chatTranscript.notice.thinkingSet", { effort: notice.ThinkingEffort });
    case "cache_warning":
      return cacheWarningText(notice, t);
    case "compaction":
      return compactionText(notice, t, expanded);
    case "tool_output_repair":
      return toolOutputRepairText(notice, t);
    case "provider_model_mismatch":
      return providerModelMismatchText(notice, t);
    case "reasoning_omission":
      return t("chatTranscript.notice.reasoningOmission");
    case "connection_fallback":
    case "connections_unavailable":
    case "provider_refusal":
      return connectionNoticeText(notice, notice.Reason, t);
    case "legacy_untyped_notice":
    case "runtime_diagnostic":
      return undefined;
  }
}

function connectionNoticeText(
  notice: TranscriptNotice,
  reason: "connection_fallback" | "connections_unavailable" | "provider_refusal",
  t: Translate,
): string | undefined {
  switch (reason) {
    case "connection_fallback": {
      const replacement = notice.ConnectionFallback;
      if (replacement == null) return undefined;
      const refusal = replacement.providerRefusal;
      const summary = t(
        refusal !== undefined && refusal.connectionID !== replacement.previous_id
          ? "chatTranscript.notice.connectionReplacement"
          : "chatTranscript.notice.connectionFallback",
        { previous: replacement.previous_id, current: replacement.current_id },
      );
      return refusal === undefined ? summary : `${summary} · ${providerRefusalText(refusal, t)}`;
    }
    case "connections_unavailable":
      return notice.ConnectionsUnavailable == null
        ? undefined
        : connectionsUnavailableText(notice.ConnectionsUnavailable, t);
    case "provider_refusal": {
      if (notice.ProviderRefusal === undefined) return undefined;
      return providerRefusalText(notice.ProviderRefusal, t, notice.Diagnostic?.Detail);
    }
  }
}

function cacheWarningText(notice: TranscriptNotice, t: Translate): string | undefined {
  const warning = notice.CacheWarning;
  if (warning === undefined || warning === null) return undefined;
  const reasonKey =
    warning.Reason === "compaction"
      ? "chatTranscript.notice.cacheReasonCompaction"
      : warning.Reason === "non_postfix"
        ? warning.Scope === "reviewer"
          ? "chatTranscript.notice.cacheReasonReviewerNonPostfix"
          : "chatTranscript.notice.cacheReasonNonPostfix"
        : warning.Reason === "reuse_dropped"
          ? warning.Scope === "reviewer"
            ? "chatTranscript.notice.cacheReasonReviewerReuseDropped"
            : "chatTranscript.notice.cacheReasonReuseDropped"
          : "chatTranscript.notice.cacheReasonUnknown";
  const reasonText = t(reasonKey, { reason: warning.Reason });
  if (warning.LostInputTokens === undefined || warning.LostInputTokens === null) {
    return t("chatTranscript.notice.cacheMiss", { reason: reasonText });
  }
  return t("chatTranscript.notice.cacheMissWithTokens", {
    reason: reasonText,
    tokens: formatTokenDeltaThousands(warning.LostInputTokens),
  });
}

function compactionText(notice: TranscriptNotice, t: Translate, expanded: boolean): string | undefined {
  const compaction = notice.Compaction;
  if (compaction === undefined || compaction === null) return undefined;
  if (
    expanded &&
    compaction.Detail !== undefined &&
    compaction.Detail !== null &&
    compaction.Detail.trim() !== ""
  ) {
    return compaction.Detail;
  }
  return compaction.Count === undefined || compaction.Count === null
    ? t("chatTranscript.notice.compaction")
    : t("chatTranscript.notice.compactionCount", { ordinal: formatOrdinal(compaction.Count) });
}

function toolOutputRepairText(notice: TranscriptNotice, t: Translate): string | undefined {
  const repair = notice.ToolOutputRepair;
  if (repair === undefined || repair === null) return undefined;
  const noun = t(repair.count === 1 ? "chatTranscript.notice.toolCall" : "chatTranscript.notice.toolCalls");
  switch (repair.kind) {
    case "fresh_resource":
      return t("chatTranscript.notice.repairFreshResource", { count: repair.count, noun });
    case "live_provider_rejection":
      return t("chatTranscript.notice.repairLiveProviderRejection", { count: repair.count, noun });
    default:
      return assertUnreachable(repair.kind);
  }
}

function providerModelMismatchText(notice: TranscriptNotice, t: Translate): string | undefined {
  const mismatch = notice.ProviderModelMismatch;
  return mismatch === undefined || mismatch === null
    ? undefined
    : t("chatTranscript.notice.providerModelMismatch", {
        requested: mismatch.requested_model,
        served: mismatch.served_model,
      });
}

function worktreeNoticeText(
  notice: TranscriptNotice,
  t: Translate,
  expanded: boolean,
  formatPath: (path: string) => string,
): string | undefined {
  const worktree = notice.Worktree;
  if (worktree === undefined || worktree === null) return undefined;
  if (expanded && notice.Diagnostic?.Detail !== undefined && notice.Diagnostic.Detail.trim() !== "") {
    return notice.Diagnostic.Detail;
  }
  if (notice.MessageType === "worktree_mode") {
    const name =
      firstPresent(worktree.Branch, basename(worktree.WorktreePath)) ?? t("chatTranscript.notice.worktree");
    return worktree.EffectiveCwd.trim().length === 0
      ? t("chatTranscript.notice.worktreeEnter", { name })
      : t("chatTranscript.notice.worktreeEnterCwd", { cwd: formatPath(worktree.EffectiveCwd), name });
  }
  if (notice.MessageType === "worktree_mode_exit") {
    return worktree.EffectiveCwd.trim().length === 0
      ? t("chatTranscript.notice.worktreeExit")
      : t("chatTranscript.notice.worktreeExitCwd", { cwd: formatPath(worktree.EffectiveCwd) });
  }
  return undefined;
}

function assertUnreachable(value: never): never {
  void value;
  throw new Error("Unsupported tool output repair kind.");
}

function formatOrdinal(value: number): string {
  const remainder100 = value % 100;
  if (remainder100 >= 11 && remainder100 <= 13) return `${String(value)}th`;
  switch (value % 10) {
    case 1:
      return `${String(value)}st`;
    case 2:
      return `${String(value)}nd`;
    case 3:
      return `${String(value)}rd`;
    default:
      return `${String(value)}th`;
  }
}

function formatTokenDeltaThousands(tokens: number): string {
  if (tokens < 10_000) {
    const formatted = (tokens / 1_000).toFixed(1);
    return formatted.endsWith(".0") ? `${formatted.slice(0, -2)}k` : `${formatted}k`;
  }
  return `${String(Math.floor((tokens + 500) / 1_000))}k`;
}
