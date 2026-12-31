import type { TFunction } from "i18next";

import { SelectorErrorKind, WorktreeError } from "@/api";
import { requestFailureMessage } from "@/app-facade";

export function worktreeListFailureMessage(
  error: unknown,
  t: TFunction,
  surface: "compact" | "full",
): string {
  return requestFailureMessage(error, t, t("chat.worktree.readFailed"), { surface });
}

export function worktreeErrorMessage(
  error: unknown,
  t: TFunction,
  surface: "compact" | "full" = "compact",
): string {
  if (!(error instanceof WorktreeError)) {
    return requestFailureMessage(error, t, t("chat.worktree.internalFailure"), { surface });
  }
  const detail = error.detail;
  switch (detail.kind) {
    case "internal":
      return t("chat.worktree.internalFailure");
    case "delete_partial":
      return partialDeletionMessage(detail.details, t);
    case "create":
      return t("chat.worktree.createFailed");
    case "setup_retained":
      return t("chat.worktree.setupFailed", { scriptPath: detail.details.scriptPath });
    case "selector":
      return selectorMessage(detail.details, t);
    case "blocked":
      return blockedMessage(detail.details, t);
    case "capacity":
      return t("chat.worktree.pendingCapacity");
    case "delete_precondition":
      return t("chat.worktree.deleteChanged");
  }
}

function partialDeletionMessage(
  details: Extract<WorktreeError["detail"], { kind: "delete_partial" }>["details"],
  t: TFunction,
): string {
  return [
    t("chat.worktree.deletePartial", { sessionCount: details.retargetedSessions.toString() }),
    ...(details.blocked === undefined ? [] : [blockedMessage(details.blocked, t)]),
  ].join("\n");
}

function blockedMessage(
  details: Extract<WorktreeError["detail"], { kind: "blocked" }>["details"],
  t: TFunction,
): string {
  const blockers = details.activeSessions;
  if (blockers === undefined) return t("chat.worktree.operationBlocked");
  return [
    t("chat.worktree.activeSessionsBlocked"),
    ...blockers.sessions.map((session) =>
      session.name === undefined ? session.sessionId : `${session.name} (${session.sessionId})`,
    ),
    ...(blockers.hasMore ? [t("chat.worktree.moreBlockingSessions")] : []),
  ].join("\n");
}

function selectorMessage(
  details: Extract<WorktreeError["detail"], { kind: "selector" }>["details"],
  t: TFunction,
): string {
  switch (details.kind) {
    case SelectorErrorKind.WORKTREE_SELECTOR_ERROR_KIND_NOT_FOUND:
      return t("chat.worktree.selectorNotFound", { target: details.input });
    case SelectorErrorKind.WORKTREE_SELECTOR_ERROR_KIND_AMBIGUOUS:
      return t("chat.worktree.selectorAmbiguous", {
        target: details.input,
        candidates: details.candidates.map((candidate) => candidate.selector).join(", "),
      });
    case SelectorErrorKind.WORKTREE_SELECTOR_ERROR_KIND_UNAVAILABLE:
      return t("chat.worktree.selectorUnavailable", { target: details.input });
    case SelectorErrorKind.WORKTREE_SELECTOR_ERROR_KIND_UNSPECIFIED:
      throw new Error("Worktree selector failure requires a valid reason");
  }
}
