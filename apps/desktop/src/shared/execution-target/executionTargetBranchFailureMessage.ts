import type { TFunction } from "i18next";

import type { ExecutionTargetChoiceFailure } from "@/api";

export type ExecutionTargetBranchFailure = Extract<ExecutionTargetChoiceFailure, { kind: "branch" }>;

export function executionTargetBranchFailureMessage(
  failure: ExecutionTargetBranchFailure,
  t: TFunction,
): string {
  return t(`executionTargetContinuation.branch_${failure.reason}`, { value: failure.value });
}
