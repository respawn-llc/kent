import type { TFunction } from "i18next";

import {
  errorMessage,
  executionTargetChoiceFailure,
  isTaskContextSelectionRequiredError,
  type ExecutionTargetChoiceFailure,
} from "@/api";
import { executionTargetBranchFailureMessage } from "@/shared/execution-target";

type TaskActionErrorPresentation = Readonly<{
  body: string;
  diagnostic?: string;
}>;
export function taskInitialBranchErrorPresentation(
  failure: ExecutionTargetChoiceFailure | null,
  t: TFunction,
): TaskActionErrorPresentation | null {
  if (failure?.kind !== "branch" || failure.diagnostic === undefined) return null;
  return {
    body: executionTargetBranchFailureMessage(failure, t),
    diagnostic: `${t("executionTargetContinuation.defaultBranchResolution.diagnostic")}: ${failure.diagnostic}`,
  };
}

export function taskActionErrorPresentation(error: unknown, t: TFunction): TaskActionErrorPresentation {
  const failure = executionTargetChoiceFailure(error);
  const branchPresentation = taskInitialBranchErrorPresentation(failure, t);
  if (branchPresentation !== null) return branchPresentation;
  return {
    body: isTaskContextSelectionRequiredError(error)
      ? t("task.contextSelectionRequired")
      : errorMessage(error),
  };
}
