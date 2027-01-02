import { create, validate } from "@app/server-api-contract";
import {
  GetRequestSchema,
  ProjectEventSchema,
  ProjectSubscriptionService,
  type ProjectEvent,
} from "@app/server-api-contract/gen/kent/api/workflow_definition/workflow_definition_pb";
import {
  StreamCompletionSchema,
  type StreamCompletion,
  type StreamFailureCode,
} from "@app/server-api-contract/gen/kent/api/shared/foundation_pb";
import { timestampMillis } from "./clientTime";
import { required } from "./chatWire";
import { requireUnarySuccess, streamCompletionFailure } from "./protobufRpc";
import { workflowEventAction, workflowEventResource } from "./workflowProtoValues";
import { sessionGroupEntryFromGenerated } from "./clientCatalog";
import type { RpcTransport, DescriptorSubscriptionHandler } from "./transport";
import type { SessionGroupEntry } from "./models";

export type WorkflowProjectEventResource = ReturnType<typeof workflowEventResource.decode>;
export type WorkflowProjectEventAction = ReturnType<typeof workflowEventAction.decode>;

export type WorkflowProjectEvent = Readonly<{
  action: WorkflowProjectEventAction;
  occurredAtUnixMs: number;
  primaryEntityID: string;
  projectID: string | null;
  relatedIDs: readonly string[];
  resource: WorkflowProjectEventResource;
  workflowID: string | null;
  sessionGroupEntry?: SessionGroupEntry;
}>;

export type WorkflowProjectEventHandler = Readonly<{
  onOpen?(): void;
  onEvent(event: WorkflowProjectEvent): void;
  onComplete(code: StreamFailureCode | null, message: string | null): void;
  onError(error: Error): void;
}>;

export type WorkflowEventScope = Readonly<{ workflowID: string; projectID: string | null }>;

export function isValidProjectEventScope(projectID: string): boolean {
  return projectID.length > 0 && projectID === projectID.trim();
}

export function subscribeWorkflow(
  transport: RpcTransport,
  { workflowID, projectID }: WorkflowEventScope,
  handler: WorkflowProjectEventHandler,
) {
  validate(GetRequestSchema, create(GetRequestSchema, { workflowId: workflowID }));
  if (projectID !== null && !isValidProjectEventScope(projectID)) {
    throw new Error("Project ID must be nonempty and trimmed.");
  }
  return subscribeWorkflowEvents(transport, {
    ...handler,
    onEvent(event) {
      if (event.workflowID === workflowID && (event.projectID === null || event.projectID === projectID)) {
        handler.onEvent(event);
      }
    },
  });
}

export function subscribeWorkflowEvents(transport: RpcTransport, handler: WorkflowProjectEventHandler) {
  const method = ProjectSubscriptionService.method.subscribe;
  return transport.subscribeDescriptor({
    method,
    request: create(method.input),
    eventDescriptor: ProjectEventSchema,
    completionDescriptor: StreamCompletionSchema,
    onStart(result) {
      requireUnarySuccess(method, result);
    },
    handler: workflowEventHandler(handler),
  });
}

function workflowEventHandler(
  handler: WorkflowProjectEventHandler,
): DescriptorSubscriptionHandler<ProjectEvent, StreamCompletion> {
  return {
    ...(handler.onOpen === undefined ? {} : { onOpen: handler.onOpen }),
    onError: handler.onError,
    onComplete(completion) {
      handler.onComplete(completion.code ?? null, completion.message ?? null);
      return streamCompletionFailure(completion);
    },
    onEvent(event) {
      handler.onEvent({
        action: workflowEventAction.decode(event.action),
        resource: workflowEventResource.decode(event.resource),
        occurredAtUnixMs: timestampMillis(required(event.occurredAt)),
        primaryEntityID: event.primaryEntityId,
        projectID: event.projectId ?? null,
        workflowID: event.workflowId ?? null,
        relatedIDs: event.relatedIds,
        ...(event.sessionGroupEntry === undefined
          ? {}
          : { sessionGroupEntry: sessionGroupEntryFromGenerated(event.sessionGroupEntry) }),
      });
    },
  };
}
