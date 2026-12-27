import type { TFunction } from "i18next";

import { errorMessage, executionTargetChoiceFailure, isTaskContextSelectionRequiredError } from "@/api";
import {
  executionTargetBranchFailureMessage,
  type ExecutionTargetBranchFailure,
} from "@/shared/execution-target";

export function taskInitialBranchErrorMessage(failure: ExecutionTargetBranchFailure, t: TFunction): string {
  const message = executionTargetBranchFailureMessage(failure, t);
  return failure.diagnostic === undefined
    ? message
    : `${message}\n${t("executionTargetContinuation.defaultBranchResolution.diagnostic")}: ${failure.diagnostic}`;
}

export function taskActionErrorMessage(error: unknown, t: TFunction): string {
  if (isTaskContextSelectionRequiredError(error)) return t("task.contextSelectionRequired");
  const failure = executionTargetChoiceFailure(error);
  return failure?.kind === "branch" ? taskInitialBranchErrorMessage(failure, t) : errorMessage(error);
}
