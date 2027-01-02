import { create } from "@app/server-api-contract";
import { StreamCompletionSchema } from "@app/server-api-contract/gen/kent/api/shared/foundation_pb";
import * as Effect from "effect/Effect";
import * as Cause from "effect/Cause";
import * as Queue from "effect/Queue";
import * as Stream from "effect/Stream";
import {
  ControlService,
  ListSuccessSchema,
  ViewService,
  type BackgroundProcessValid,
} from "@app/server-api-contract/gen/kent/api/process/process_pb";

import { timestampMillis } from "./clientTime";
import { safeNumber } from "./chatWire";
import { requireUnarySuccess } from "./protobufRpc";
import { ProcessObservationError, type DesktopProcess, type ProcessScope } from "./processes";
import type { RpcTransport } from "./transport";

export function observeProcesses(
  transport: RpcTransport,
  target: ProcessScope,
): Stream.Stream<readonly DesktopProcess[], ProcessObservationError> {
  return Stream.callback<readonly DesktopProcess[], ProcessObservationError>(
    (queue) =>
      Effect.acquireRelease(
        Effect.try({
          try: () => {
            const method = ViewService.method.observe;
            return transport.subscribeDescriptor({
              method,
              request: create(method.input, {
                scope:
                  target.kind === "session"
                    ? { case: "sessionId", value: target.sessionID }
                    : { case: "projectId", value: target.projectID },
              }),
              attachment: target,
              eventDescriptor: ListSuccessSchema,
              completionDescriptor: StreamCompletionSchema,
              onStart: (result) => {
                requireUnarySuccess(method, result);
              },
              handler: {
                onEvent: (list) => {
                  if (!Queue.offerUnsafe(queue, list.processes.map(processFromGenerated))) {
                    Queue.failCauseUnsafe(
                      queue,
                      Cause.fail(new ProcessObservationError("Process observation buffer overflow.")),
                    );
                  }
                },
                onComplete: (completion) => {
                  if (completion.code === undefined) {
                    Queue.endUnsafe(queue);
                    return;
                  }
                  const error = new ProcessObservationError(
                    "Server reported a failure sending live process updates.",
                    { completion },
                  );
                  Queue.failCauseUnsafe(queue, Cause.fail(error));
                  return error;
                },
                onError: (error) => {
                  Queue.failCauseUnsafe(
                    queue,
                    Cause.fail(new ProcessObservationError(error.message, { cause: error })),
                  );
                },
              },
            });
          },
          catch: (cause) => new ProcessObservationError("Process observation failed.", { cause }),
        }),
        (subscription) =>
          Effect.sync(() => {
            subscription.close();
          }),
      ),
    { bufferSize: 1, strategy: "dropping" },
  );
}

export async function killProcess(transport: RpcTransport, processID: string): Promise<void> {
  const method = ControlService.method.kill;
  const request = create(method.input, { processId: processID.trim() });
  requireUnarySuccess(method, await transport.callDescriptor(method, request));
}

function processFromGenerated(process: BackgroundProcessValid): DesktopProcess {
  return {
    id: process.id,
    state: process.state,
    command: process.command,
    workdir: process.workdir,
    startedAt: timestampMillis(process.startedAt),
    finishedAt: process.finishedAt === undefined ? null : timestampMillis(process.finishedAt),
    exitCode: process.exitCode === undefined ? null : safeNumber(process.exitCode),
    recentOutput: process.recentOutput,
    running: process.running,
    killRequested: process.killRequested,
  };
}
