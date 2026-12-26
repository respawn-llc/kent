import type { TFunction } from "i18next";

import {
  executionTargetChoiceFailure,
  isTaskContextSelectionRequiredError,
  type ExecutionTargetChoiceFailure,
} from "@/api";
import { requestFailureMessage } from "@/app-facade";

export function taskActionErrorMessage(error: unknown, t: TFunction): string {
  const choice = executionTargetChoiceFailure(error);
  if (choice?.kind === "branch") {
    return t(`executionTargetContinuation.branch_${choice.reason}`, { value: choice.value });
  }
  if (choice !== null) return executionResolutionFailureMessage(choice, t);
  return taskRequestMessage(error, t, t("app.requestFailure.generic"));
}

export function taskStartErrorMessage(error: unknown, t: TFunction): string {
  const choice = executionTargetChoiceFailure(error);
  if (choice !== null) return startExecutionTargetFailureMessage(choice, t);
  return taskRequestMessage(error, t, t("executionTargetContinuation.startRequestFailed"));
}

function taskRequestMessage(error: unknown, t: TFunction, fallback: string): string {
  if (isTaskContextSelectionRequiredError(error)) return t("task.contextSelectionRequired");
  return requestFailureMessage(error, t, fallback);
}

export function startExecutionTargetFailureMessage(
  failure: ExecutionTargetChoiceFailure,
  t: TFunction,
  sourceWorkspaceAvailable = false,
): string {
  if (failure.kind !== "branch") return executionResolutionFailureMessage(failure, t);
  const cause = t(`executionTargetContinuation.startBranch.${failure.reason}`, { value: failure.value });
  return sourceWorkspaceAvailable && failure.reason !== "no_managed_target"
    ? t("executionTargetContinuation.startBranchSource", { cause })
    : cause;
}

function executionResolutionFailureMessage(
  failure: Exclude<ExecutionTargetChoiceFailure, { kind: "branch" }>,
  t: TFunction,
): string {
  if (failure.kind === "revision") {
    return t(`executionTargetContinuation.revision_${failure.reason}`, { value: failure.value });
  }
  return t(`executionTargetContinuation.defaultBranchResolution.${failure.reason}`);
}
