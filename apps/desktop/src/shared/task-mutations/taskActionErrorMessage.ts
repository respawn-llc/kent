import type { TFunction } from "i18next";

import {
  executionTargetChoiceFailure,
  isTaskContextSelectionRequiredError,
  type ExecutionTargetChoiceFailure,
} from "@/api";
import { requestFailureMessage } from "@/app-facade";

export function taskActionErrorMessage(error: unknown, t: TFunction): string {
  const choice = executionTargetChoiceFailure(error);
  if (choice !== null) return executionTargetFailureMessage(choice, t);
  return taskRequestMessage(error, t, t("app.requestFailure.generic"));
}

export function taskStartErrorMessage(error: unknown, t: TFunction): string {
  const choice = executionTargetChoiceFailure(error);
  if (choice !== null) {
    const cause = startExecutionTargetFailureMessage(choice, t);
    if (
      choice.kind === "branch" &&
      (choice.reason === "local_collision" || choice.reason === "remote_tracking_collision")
    ) {
      return t("executionTargetContinuation.startBranchSourceFromWorkflowSettings", {
        cause,
        settings: t("workflowEditor.workflowSettings"),
        target: t("workflowEditor.executionTargetPolicy"),
        ask: t("workflowEditor.executionTargetPolicy_ask_on_first_execution"),
        source: t("executionTargetContinuation.mode_none"),
      });
    }
    return cause;
  }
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
  if (failure.kind !== "branch") return executionTargetFailureMessage(failure, t);
  const cause = t(`executionTargetContinuation.startBranch.${failure.reason}`, { value: failure.value });
  return sourceWorkspaceAvailable && failure.reason !== "no_managed_target"
    ? t("executionTargetContinuation.startBranchSource", { cause })
    : cause;
}

export function executionTargetFailureMessage(failure: ExecutionTargetChoiceFailure, t: TFunction): string {
  if (failure.kind === "branch") {
    return t(`executionTargetContinuation.branch_${failure.reason}`, { value: failure.value });
  }
  if (failure.kind === "revision") {
    return t(`executionTargetContinuation.revision_${failure.reason}`, { value: failure.value });
  }
  return t(`executionTargetContinuation.defaultBranchResolution.${failure.reason}`);
}
