import type { TFunction } from "i18next";

import { errorMessage, executionTargetChoiceFailure, isTaskContextSelectionRequiredError } from "@/api";

export function appendTaskActionDiagnostic(message: string, error: unknown, t: TFunction): string {
  const failure = executionTargetChoiceFailure(error);
  if (failure?.kind !== "branch" || failure.diagnostic === undefined) return message;
  return `${message}\n${t("executionTargetContinuation.defaultBranchResolution.diagnostic")}: ${failure.diagnostic}`;
}

export function taskActionErrorMessage(error: unknown, t: TFunction): string {
  const failure = executionTargetChoiceFailure(error);
  const message = isTaskContextSelectionRequiredError(error)
    ? t("task.contextSelectionRequired")
    : failure?.kind === "branch"
      ? t(`executionTargetContinuation.branch_${failure.reason}`, { value: failure.value })
      : errorMessage(error);
  return appendTaskActionDiagnostic(message, error, t);
}
