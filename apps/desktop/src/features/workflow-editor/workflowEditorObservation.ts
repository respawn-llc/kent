import * as Effect from "effect/Effect";
import * as Cause from "effect/Cause";
import * as Queue from "effect/Queue";
import * as Stream from "effect/Stream";
import * as Atom from "effect/reactivity/Atom";
import type { QueryClient } from "@tanstack/react-query";
import type { TFunction } from "i18next";
import { errorMessage } from "@/api";
import { queryKeys, type AppServices, type StatusController } from "@/app-facade";
import { shouldNotifyWorkflowEditorRefresh, shouldRefreshWorkflowEditor } from "./workflowEditorEvents";

export function workflowEditorObservation({
  api,
  client,
  workflowID,
  projectID,
  t,
  push,
}: Readonly<{
  api: AppServices["api"];
  client: QueryClient;
  workflowID: string;
  projectID: string | null;
  t: TFunction;
  push: StatusController["push"];
}>) {
  const scope = { workflowID, projectID };
  const refresh = Effect.fn("WorkflowEditor.refresh")(function* (notify: boolean) {
    yield* Effect.tryPromise({
      try: async () => refreshWorkflowEditor(client, projectID, workflowID),
      catch: (cause) => new WorkflowEditorObservationFailure(cause),
    });
    if (notify) push({ id: "workflow-editor-updated", tone: "neutral", title: t("workflowEditor.updated") });
  });
  const stream = Stream.suspend(() => {
    let pendingNotice = false;
    return Stream.callback<undefined, Error>(
      (queue) =>
        Effect.acquireRelease(
          Effect.try({
            try: () =>
              api.subscribeWorkflow(scope, {
                onOpen: () => {
                  Queue.offerUnsafe(queue, undefined);
                },
                onEvent: (event) => {
                  if (shouldRefreshWorkflowEditor(event, projectID, workflowID)) {
                    pendingNotice ||= shouldNotifyWorkflowEditorRefresh(event, projectID, workflowID);
                    Queue.offerUnsafe(queue, undefined);
                  }
                },
                onError: (error) => {
                  Queue.failCauseUnsafe(queue, Cause.fail(error));
                },
                onComplete: (code) => {
                  if (code === null) Queue.failCauseUnsafe(queue, Cause.fail(Cause.Done()));
                },
              }),
            catch: (cause) => new WorkflowEditorObservationFailure(cause),
          }),
          (subscription) =>
            Effect.sync(() => {
              subscription.close();
            }),
        ).pipe(Effect.catch((error) => Queue.fail(queue, error))),
      { bufferSize: 1, strategy: "dropping" },
    ).pipe(
      Stream.mapEffect(() => {
        const notify = pendingNotice;
        pendingNotice = false;
        return refresh(notify);
      }),
    );
  });
  return Atom.make(
    stream.pipe(
      Stream.map((): Error | null => null),
      Stream.catch((error) => Stream.succeed(error)),
      Stream.prepend([null]),
    ),
    { initialValue: null },
  );
}

class WorkflowEditorObservationFailure extends Error {
  readonly _tag = "WorkflowEditorObservationFailure";
  constructor(cause: unknown) {
    super(errorMessage(cause), { cause });
  }
}

export async function refreshWorkflowEditor(
  client: QueryClient,
  projectID: string | null,
  workflowID: string,
) {
  await Promise.all([
    ...(projectID === null
      ? []
      : [
          client.invalidateQueries({ queryKey: queryKeys.projectWorkflowLinks(projectID) }),
          client.invalidateQueries({ queryKey: queryKeys.boardWorkflowRoot(projectID, workflowID) }),
          client.invalidateQueries({ queryKey: queryKeys.boardNodeCardsWorkflowRoot(projectID, workflowID) }),
        ]),
    client.invalidateQueries({ queryKey: queryKeys.workflowDefinition(workflowID) }),
    client.invalidateQueries({ queryKey: queryKeys.workflowValidation(workflowID, "execution") }),
  ]);
}
