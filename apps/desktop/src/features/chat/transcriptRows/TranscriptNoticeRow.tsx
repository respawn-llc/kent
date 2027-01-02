import { useTranslation } from "react-i18next";
import { cx } from "@/ui";
import { StaticMarkdown } from "@/ui/markdown";

import { NoticeMessageType, NoticeReason, NoticeSeverity, type ChatTranscriptCommittedRow } from "@/api";
import { basename, usePathFormatter } from "@/app-facade";
import { firstPresent } from "@/shared/text";

import {
  decisionNoticeKeys,
  decisionNoticeReason,
  noticeReasonLabel,
  projectNotice,
  type TranscriptNotice,
  type TranscriptNoticeProse,
} from "./transcriptNoticePolicy";
import { TranscriptFlatRow, type TranscriptFlatRowIconTone } from "./TranscriptFlatRow";
import { TranscriptDiagnosticRow } from "./TranscriptDiagnosticRow";
import { connectionsUnavailableText, providerRefusalText } from "./providerRefusalText";

export function TranscriptNoticeRow({ row }: Readonly<{ row: ChatTranscriptCommittedRow }>) {
  const { t } = useTranslation();
  const formatPath = usePathFormatter();
  if (row.row.case !== "notice") return null;
  const notice = row.row.value;
  const policy = projectNotice(row.visibility, notice, noticeProse(notice, t, formatPath));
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
        tone={
          notice.severity === NoticeSeverity.WARNING || notice.reason === NoticeReason.CACHE_WARNING
            ? "warning"
            : "error"
        }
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
            className={`chat-transcript-row-body${notice.messageType === NoticeMessageType.USER_SHELL_COMMAND ? " font-mono" : ""}`}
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
        <span
          className={cx(
            summaryAccent,
            notice.messageType === NoticeMessageType.USER_SHELL_COMMAND && "font-mono",
          )}
        >
          {policy.summary}
        </span>
      }
    />
  );
}

function isAlwaysVisibleDiagnostic(notice: TranscriptNotice): boolean {
  return (
    notice.severity === NoticeSeverity.ERROR ||
    notice.messageType === NoticeMessageType.ERROR_FEEDBACK ||
    notice.reason === NoticeReason.CACHE_WARNING ||
    notice.reason === NoticeReason.PROVIDER_REFUSAL
  );
}

function noticeSummaryAccent(
  notice: TranscriptNotice,
  iconTone: TranscriptFlatRowIconTone,
): string | undefined {
  if (notice.background != null) return undefined;
  if (iconTone === "error") return "text-[var(--color-error)]";
  return notice.reason === NoticeReason.COMPACTION ? "text-[var(--color-secondary)]" : undefined;
}

function worktreeIconAccent(notice: TranscriptNotice): string | undefined {
  return notice.messageType === NoticeMessageType.WORKTREE_MODE ||
    notice.messageType === NoticeMessageType.WORKTREE_MODE_EXIT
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
    sourcePath: notice.sourcePath == null ? null : formatPath(notice.sourcePath),
    compact: compactNoticeText(notice, t, formatPath),
  };
}

function compactNoticeText(
  notice: TranscriptNotice,
  t: Translate,
  formatPath: (path: string) => string,
): string {
  if (notice.messageType === NoticeMessageType.AGENT_STEER) return t("chatTranscript.notice.agentSteer");
  if (notice.messageType === NoticeMessageType.WORKSPACES)
    return t("chatTranscript.notice.projectWorkspaces");
  if (notice.messageType === NoticeMessageType.IDLE_RESUME_REMINDER) {
    return t("chatTranscript.notice.idleResumeReminder");
  }
  if (notice.messageType === NoticeMessageType.COMPACTION_PRESERVED_USER_MESSAGE) {
    return t("chatTranscript.notice.preservedUserMessage");
  }
  return structuredNoticeText(notice, t, false, formatPath);
}

function structuredNoticeText(
  notice: TranscriptNotice,
  t: Translate,
  expanded: boolean,
  formatPath: (path: string) => string,
): string {
  const reasonText = reasonNoticeText(notice, t, expanded);
  if (reasonText !== undefined) return reasonText;
  const worktreeText = worktreeNoticeText(notice, t, expanded, formatPath);
  if (worktreeText !== undefined) return worktreeText;
  if (notice.messageType === NoticeMessageType.SESSION_REBIND && notice.diagnostic?.detail === undefined) {
    return t("chatTranscript.notice.sessionRebind");
  }
  const sourcePath = notice.sourcePath == null ? null : formatPath(notice.sourcePath);
  return diagnosticNoticeText(notice, expanded, sourcePath);
}

function diagnosticNoticeText(
  notice: TranscriptNotice,
  expanded: boolean,
  sourcePath: string | null,
): string {
  return expanded
    ? (firstPresent(
        notice.diagnostic?.detail,
        notice.legacyText,
        notice.condensedText,
        notice.compactLabel,
        sourcePath,
        noticeReasonLabel(notice),
      ) ?? noticeReasonLabel(notice))
    : (firstPresent(
        notice.condensedText,
        notice.legacyText,
        notice.compactLabel,
        sourcePath,
        notice.diagnostic?.detail,
        noticeReasonLabel(notice),
      ) ?? noticeReasonLabel(notice));
}

type NoticeTextRenderer = (notice: TranscriptNotice, t: Translate, expanded: boolean) => string | undefined;

const noticeTextRenderers: Record<
  Exclude<NoticeReason, keyof typeof decisionNoticeKeys>,
  NoticeTextRenderer | undefined
> = {
  [NoticeReason.THINKING_UPDATE]: (notice, t) =>
    t("chatTranscript.notice.thinkingSet", { effort: notice.thinkingEffort }),
  [NoticeReason.CACHE_WARNING]: cacheWarningText,
  [NoticeReason.COMPACTION]: compactionText,
  [NoticeReason.PRESERVED_INSTRUCTIONS]: ({ preservedInstructions }, t, expanded) => {
    if (preservedInstructions === undefined) return undefined;
    return expanded
      ? preservedInstructions.body
      : t("chatTranscript.notice.preservedInstructions", { count: preservedInstructions.count });
  },
  [NoticeReason.TOOL_OUTPUT_REPAIR]: toolOutputRepairText,
  [NoticeReason.PROVIDER_MODEL_MISMATCH]: providerModelMismatchText,
  [NoticeReason.REASONING_OMISSION]: (_, t) => t("chatTranscript.notice.reasoningOmission"),
  [NoticeReason.CONNECTION_FALLBACK]: connectionFallbackText,
  [NoticeReason.CONNECTIONS_UNAVAILABLE]: (notice, t) =>
    notice.connectionsUnavailable === undefined
      ? undefined
      : connectionsUnavailableText(notice.connectionsUnavailable, t),
  [NoticeReason.PROVIDER_REFUSAL]: (notice, t) =>
    notice.providerRefusal === undefined
      ? undefined
      : providerRefusalText(notice.providerRefusal, t, notice.diagnostic?.detail),
  [NoticeReason.LEGACY_UNTYPED_NOTICE]: undefined,
  [NoticeReason.RUNTIME_DIAGNOSTIC]: undefined,
  [NoticeReason.UNSPECIFIED]: undefined,
};

function reasonNoticeText(notice: TranscriptNotice, t: Translate, expanded: boolean): string | undefined {
  return decisionNoticeReason(notice.reason)
    ? t(decisionNoticeKeys[notice.reason], { connection: notice.decisionConnectionId })
    : noticeTextRenderers[notice.reason]?.(notice, t, expanded);
}

function connectionFallbackText(notice: TranscriptNotice, t: Translate): string | undefined {
  const fallback = notice.connectionFallback;
  if (fallback === undefined) return undefined;
  const refusal = fallback.providerRefusal;
  const summary = t(
    refusal !== undefined && refusal.connectionId !== fallback.previousId
      ? "chatTranscript.notice.connectionReplacement"
      : "chatTranscript.notice.connectionFallback",
    { previous: fallback.previousId, current: fallback.currentId },
  );
  return refusal === undefined ? summary : `${summary} · ${providerRefusalText(refusal, t)}`;
}

function cacheWarningText(notice: TranscriptNotice, t: Translate): string | undefined {
  const warning = notice.cacheWarning;
  if (warning === undefined) return undefined;
  const reasonKey =
    warning.reason === "compaction"
      ? "chatTranscript.notice.cacheReasonCompaction"
      : warning.reason === "non_postfix"
        ? warning.scope === "reviewer"
          ? "chatTranscript.notice.cacheReasonReviewerNonPostfix"
          : "chatTranscript.notice.cacheReasonNonPostfix"
        : warning.reason === "reuse_dropped"
          ? warning.scope === "reviewer"
            ? "chatTranscript.notice.cacheReasonReviewerReuseDropped"
            : "chatTranscript.notice.cacheReasonReuseDropped"
          : "chatTranscript.notice.cacheReasonUnknown";
  const reasonText = t(reasonKey, { reason: warning.reason });
  if (warning.lostInputTokens === undefined) {
    return t("chatTranscript.notice.cacheMiss", { reason: reasonText });
  }
  return t("chatTranscript.notice.cacheMissWithTokens", {
    reason: reasonText,
    tokens: formatTokenDeltaThousands(warning.lostInputTokens),
  });
}

function compactionText(notice: TranscriptNotice, t: Translate, expanded: boolean): string | undefined {
  const compaction = notice.compaction;
  if (compaction === undefined) return undefined;
  if (expanded && compaction.detail !== undefined && compaction.detail.trim() !== "") {
    return compaction.detail;
  }
  return compaction.count === undefined
    ? t("chatTranscript.notice.compaction")
    : t("chatTranscript.notice.compactionCount", { ordinal: formatOrdinal(compaction.count) });
}

function toolOutputRepairText(notice: TranscriptNotice, t: Translate): string | undefined {
  const repair = notice.toolOutputRepair;
  if (repair === undefined) return undefined;
  const noun = t(repair.count === 1 ? "chatTranscript.notice.toolCall" : "chatTranscript.notice.toolCalls");
  switch (repair.kind) {
    case "fresh_resource":
      return t("chatTranscript.notice.repairFreshResource", { count: repair.count, noun });
    case "live_provider_rejection":
      return t("chatTranscript.notice.repairLiveProviderRejection", { count: repair.count, noun });
    default:
      throw new Error("Unsupported tool output repair kind.");
  }
}

function providerModelMismatchText(notice: TranscriptNotice, t: Translate): string | undefined {
  const mismatch = notice.providerModelMismatch;
  return mismatch === undefined
    ? undefined
    : t("chatTranscript.notice.providerModelMismatch", {
        requested: mismatch.requestedModel,
        served: mismatch.servedModel,
      });
}

function worktreeNoticeText(
  notice: TranscriptNotice,
  t: Translate,
  expanded: boolean,
  formatPath: (path: string) => string,
): string | undefined {
  const worktree = notice.worktree;
  if (worktree === undefined) return undefined;
  if (expanded && notice.diagnostic?.detail !== undefined && notice.diagnostic.detail.trim() !== "") {
    return notice.diagnostic.detail;
  }
  if (notice.messageType === NoticeMessageType.WORKTREE_MODE) {
    const name =
      firstPresent(worktree.branch, basename(worktree.worktreePath)) ?? t("chatTranscript.notice.worktree");
    return worktree.effectiveCwd.trim().length === 0
      ? t("chatTranscript.notice.worktreeEnter", { name })
      : t("chatTranscript.notice.worktreeEnterCwd", { cwd: formatPath(worktree.effectiveCwd), name });
  }
  if (notice.messageType === NoticeMessageType.WORKTREE_MODE_EXIT) {
    return worktree.effectiveCwd.trim().length === 0
      ? t("chatTranscript.notice.worktreeExit")
      : t("chatTranscript.notice.worktreeExitCwd", { cwd: formatPath(worktree.effectiveCwd) });
  }
  return undefined;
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
