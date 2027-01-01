import type { ChatProjectTarget, ChatSessionTarget } from "./chatTypes";
import type { StreamCompletion } from "@app/server-api-contract/gen/kent/api/shared/foundation_pb";

export type ProcessScope =
  (Readonly<{ kind: "project" }> & ChatProjectTarget) | (Readonly<{ kind: "session" }> & ChatSessionTarget);

export type DesktopProcess = Readonly<{
  id: string;
  state: string;
  command: string;
  workdir: string;
  startedAt: number;
  finishedAt: number | null;
  exitCode: number | null;
  recentOutput: string;
  running: boolean;
  killRequested: boolean;
}>;

export class ProcessObservationError extends Error {
  readonly _tag = "ProcessObservationError";
  readonly completion: StreamCompletion | null;

  constructor(message: string, options?: ErrorOptions & Readonly<{ completion?: StreamCompletion }>) {
    super(message, options);
    this.completion = options?.completion ?? null;
  }
}
