import type { TFunction } from "i18next";

import { errorMessage, executionTargetChoiceFailure, isTaskContextSelectionRequiredError } from "@/api";

export function appendTaskActionDiagnostic(message: string, error: unknown, t: TFunction): string {
  const failure = executionTargetChoiceFailure(error);
  if (failure?.kind !== "branch" || failure.diagnostic === undefined) return message;
  return `${message}\n${t("executionTargetContinuation.defaultBranchResolution.diagnostic")}: ${failure.diagnostic}`;
}

export function taskActionErrorMessage(error: unknown, t: TFunction): string {
  const message = isTaskContextSelectionRequiredError(error)
    ? t("task.contextSelectionRequired")
    : errorMessage(error);
  return appendTaskActionDiagnostic(message, error, t);
}
