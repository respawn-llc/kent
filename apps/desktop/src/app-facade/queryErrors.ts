import { CancelledError } from "@tanstack/react-query";
import type { TFunction } from "i18next";
import {
  InvalidResponseError,
  RequestTransportError,
  RpcError,
  isProjectMissingError,
  isTaskMissingError,
} from "@/api";

export function requestFailureMessage(
  error: unknown,
  t: TFunction,
  fallback: string,
  {
    surface = "compact",
    replyDeadline,
  }: Readonly<{
    surface?: "compact" | "full";
    replyDeadline?: string | undefined;
  }> = {},
): string {
  if (error instanceof InvalidResponseError) {
    return invalidResponseMessage(error, t, surface);
  }
  if (error instanceof RequestTransportError) {
    return transportFailureMessage(error, t, replyDeadline);
  }
  if (isProjectMissingError(error)) return t("app.requestFailure.projectMissing");
  if (isTaskMissingError(error)) return t("app.requestFailure.taskMissing");
  if (error instanceof RpcError) {
    if (error.code === "workflow_not_found") return t("app.requestFailure.workflowMissing");
    if (error.code === "auth_required") return t("app.requestFailure.authRequired");
  }
  return fallback;
}

function invalidResponseMessage(
  error: InvalidResponseError,
  t: TFunction,
  surface: "compact" | "full",
): string {
  const explanation = t(
    error.reason === "wrong_operation"
      ? "app.requestFailure.wrongOperationResponse"
      : error.phase === "connection_setup"
        ? "app.requestFailure.invalidSetupResponse"
        : "app.requestFailure.invalidResponse",
  );
  const report = t(surface === "full" ? "app.requestFailure.reportFull" : "app.requestFailure.reportShort");
  return `${explanation} ${report}`;
}

function transportFailureMessage(error: RequestTransportError, t: TFunction, replyDeadline?: string): string {
  if (error.kind === "reply_deadline" && replyDeadline !== undefined) return replyDeadline;
  return t(`app.requestFailure.${error.kind}`);
}

export async function awaitAllQueryOperations(operations: readonly Promise<unknown>[]): Promise<void> {
  const results = await Promise.allSettled(operations);
  const errors: unknown[] = [];
  for (const result of results) {
    if (result.status === "rejected") {
      const reason: unknown = result.reason;
      errors.push(reason);
    }
  }
  if (errors.length === 0) {
    return;
  }
  if (errors.length === 1) {
    throw errors[0];
  }
  throw new AggregateError(errors, "Multiple query operations failed");
}

export function reportNonCancelledError(error: unknown, report: (error: unknown) => void): void {
  if (error instanceof AggregateError) {
    for (const cause of error.errors) {
      reportNonCancelledError(cause, report);
    }
    return;
  }
  if (error instanceof CancelledError) {
    return;
  }
  report(error);
}
