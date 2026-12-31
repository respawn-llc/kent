import type { TFunction } from "i18next";

import {
  executionTargetChoiceFailure,
  isTaskContextSelectionRequiredError,
  type ExecutionTargetChoiceFailure,
} from "@/api";
import { requestFailureMessage } from "@/app-facade";

type TaskActionErrorPresentation = Readonly<{
  body: string;
  diagnostic?: string;
}>;

export function taskActionErrorPresentation(
  error: unknown,
  t: TFunction,
  action?: "start" | "resume" | "move",
): TaskActionErrorPresentation {
  const choice = executionTargetChoiceFailure(error);
  if (choice !== null) {
    const presentation = executionTargetFailurePresentation(choice, t, action === "start");
    if (
      action === "start" &&
      choice.kind === "branch" &&
      choice.diagnostic === undefined &&
      (choice.reason === "local_collision" || choice.reason === "remote_tracking_collision")
    ) {
      return {
        body: t("executionTargetContinuation.startBranchSourceFromWorkflowSettings", {
          cause: presentation.body,
          settings: t("workflowEditor.workflowSettings"),
          target: t("workflowEditor.executionTargetPolicy"),
          ask: t("workflowEditor.executionTargetPolicy_ask_on_first_execution"),
          source: t("executionTargetContinuation.mode_none"),
        }),
      };
    }
    return presentation;
  }
  return {
    body: isTaskContextSelectionRequiredError(error)
      ? t("task.contextSelectionRequired")
      : requestFailureMessage(
          error,
          t,
          action === "start"
            ? t("executionTargetContinuation.startRequestFailed")
            : t("app.requestFailure.generic"),
        ),
  };
}

export function executionTargetFailurePresentation(
  failure: ExecutionTargetChoiceFailure,
  t: TFunction,
  start = false,
  sourceWorkspaceAvailable = false,
): TaskActionErrorPresentation {
  if (failure.kind === "revision") {
    return { body: t(`executionTargetContinuation.revision_${failure.reason}`, { value: failure.value }) };
  }
  const diagnostic =
    failure.diagnostic === undefined
      ? {}
      : {
          diagnostic: `${t("executionTargetContinuation.defaultBranchResolution.diagnostic")}: ${failure.diagnostic}`,
        };
  if (failure.kind === "default_branch") {
    return {
      body: t(`executionTargetContinuation.defaultBranchResolution.${failure.reason}`),
      ...diagnostic,
    };
  }
  const cause =
    failure.diagnostic !== undefined
      ? t("executionTargetContinuation.branchCheckoutFailed", { value: failure.value })
      : start
        ? t(`executionTargetContinuation.startBranch.${failure.reason}`, { value: failure.value })
        : t(`executionTargetContinuation.branch_${failure.reason}`, { value: failure.value });
  return {
    body:
      start && sourceWorkspaceAvailable && failure.reason !== "no_managed_target"
        ? t("executionTargetContinuation.startBranchSource", { cause })
        : cause,
    ...diagnostic,
  };
}
