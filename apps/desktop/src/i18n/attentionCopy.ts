import type { TFunction } from "i18next";

export function attentionTaskTitle(t: TFunction, shortID: string, title: string | undefined): string {
  return title === undefined ? shortID : t("app.attention.taskTitle", { shortID, title });
}

export function attentionWorkflowApproval(t: TFunction, source: string, targets: readonly string[]): string {
  const [target] = targets;
  if (target === undefined) return t("app.attention.transitionUnavailable", { source });
  return targets.length === 1
    ? t("app.attention.transitionApproval", { source, target })
    : t("app.attention.parallelApproval", { source, target, remaining: targets.length - 1 });
}

export function attentionFileApproval(t: TFunction, fileCount: number): string {
  return fileCount === 1 ? t("app.attention.fileApproval") : t("app.attention.filesApproval", { fileCount });
}

export function attentionTaskInterrupted(t: TFunction, shortID: string): string {
  return t("app.attention.taskInterrupted", { shortID });
}
