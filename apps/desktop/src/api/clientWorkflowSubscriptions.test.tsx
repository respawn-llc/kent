import { StreamFailureCode } from "@app/server-api-contract/gen/kent/api/shared/foundation_pb";
import { describe, expect, it, vi } from "bun:test";
import { create, ValidationError } from "@app/server-api-contract";
import * as pb from "@app/server-api-contract/gen/kent/api/workflow_definition/workflow_definition_pb";
import { StreamCompletionSchema } from "@app/server-api-contract/gen/kent/api/shared/foundation_pb";
import { RegistryProvider, useAtomSuspense } from "@effect/atom-react";
import { act, renderHook, waitFor } from "@testing-library/react";
import { createElement, type ReactNode } from "react";
import * as Effect from "effect/Effect";
import * as Stream from "effect/Stream";
import * as Atom from "effect/reactivity/Atom";
import { FakeRpcTransport, unexpectedProjectOverflow } from "@/test-support/api";
import type { ApiService } from "./apiService";
import { ApiClient } from "./client";
import type { WorkflowProjectEvent } from "./workflowProjectEvents";

const workflowID = "11111111-1111-4111-8111-111111111111";
const otherWorkflowID = "22222222-2222-4222-8222-222222222222";
const workflowScope = { workflowID, projectID: null };
const projectService = pb.ProjectSubscriptionService.method;
const event = create(pb.ProjectEventSchema, {
  action: pb.ProjectEventAction.WORKFLOW_PROJECT_EVENT_ACTION_QUESTION_WAITING,
  resource: pb.ProjectEventResource.WORKFLOW_PROJECT_EVENT_RESOURCE_TASK,
  occurredAt: { seconds: 0n, nanos: 1_000_000 },
  primaryEntityId: "00000000-0000-4000-8000-000000000001",
  projectId: "project-1",
  workflowId: workflowID,
  relatedIds: ["session-1", "ask-1"],
});
const projectedEvent: WorkflowProjectEvent = {
  action: "question_waiting",
  resource: "task",
  occurredAtUnixMs: 1,
  primaryEntityID: "00000000-0000-4000-8000-000000000001",
  projectID: "project-1",
  workflowID,
  relatedIDs: ["session-1", "ask-1"],
};

function transport() {
  return new FakeRpcTransport([
    {
      subscriptionDescriptor: projectService.subscribe,
      startResult: create(pb.ProjectSubscriptionStartResultSchema, {
        outcome: { case: "success", value: {} },
      }),
    },
  ]);
}

describe("ApiClient workflow subscriptions", () => {
  it("adapts project events and dependency change pairs before feature code receives them", async () => {
    const rpc = transport();
    const client: ApiService = new ApiClient(rpc, unexpectedProjectOverflow);
    const events: WorkflowProjectEvent[] = [];
    observeProject(client, events);
    await waitFor(() => {
      expect(rpc.descriptorSubscriptions).toContain(projectService.subscribe);
    });
    await act(async () => {
      rpc.emitDescriptor(projectService.subscribe, projectService.event, event);
      rpc.emitDescriptor(
        projectService.subscribe,
        projectService.event,
        create(pb.ProjectEventSchema, {
          ...event,
          action: pb.ProjectEventAction.WORKFLOW_PROJECT_EVENT_ACTION_DEPENDENCIES_CHANGED,
          relatedIds: ["00000000-0000-4000-8000-000000000002"],
        }),
      );
    });
    await waitFor(() => {
      expect(events).toEqual([
        projectedEvent,
        {
          ...projectedEvent,
          action: "dependencies_changed",
          relatedIDs: ["00000000-0000-4000-8000-000000000002"],
        },
      ]);
    });
  });

  it("filters the broadcast by Project and by Workflow for each observation", async () => {
    const rpc = transport();
    const client = new ApiClient(rpc, unexpectedProjectOverflow);
    const workflowEvents: WorkflowProjectEvent[] = [];
    const projectEvents: WorkflowProjectEvent[] = [];
    observeProject(client, projectEvents);
    await waitFor(() => {
      expect(rpc.descriptorSubscriptions).toContain(projectService.subscribe);
    });
    client.subscribeWorkflow(workflowScope, eventCollector(workflowEvents));
    const workflowOnlyEvent = create(pb.ProjectEventSchema, {
      resource: pb.ProjectEventResource.WORKFLOW_PROJECT_EVENT_RESOURCE_WORKFLOW,
      action: pb.ProjectEventAction.WORKFLOW_PROJECT_EVENT_ACTION_GRAPH_SAVED,
      workflowId: workflowID,
      primaryEntityId: workflowID,
      occurredAt: event.occurredAt,
    });
    await act(async () => {
      rpc.emitDescriptor(projectService.subscribe, projectService.event, event);
      rpc.emitDescriptor(
        projectService.subscribe,
        projectService.event,
        create(pb.ProjectEventSchema, { ...event, projectId: "project-2" }),
      );
      rpc.emitDescriptor(projectService.subscribe, projectService.event, workflowOnlyEvent);
      rpc.emitDescriptor(
        projectService.subscribe,
        projectService.event,
        create(pb.ProjectEventSchema, { ...workflowOnlyEvent, workflowId: otherWorkflowID }),
      );
    });
    expect(workflowEvents).toMatchObject([{ resource: "workflow", action: "graph_saved", projectID: null }]);
    expect(projectEvents).toEqual([projectedEvent]);
  });

  it.each(["", " project-1", "project-1 "])(
    "rejects invalid Project scope %j before subscribing",
    async (id) => {
      const rpc = transport();
      const client = new ApiClient(rpc, unexpectedProjectOverflow);
      const errors: Error[] = [];
      observeProject(client, [], errors, id);
      await waitFor(() => {
        expect(errors).toHaveLength(1);
      });
      expect(rpc.descriptorSubscriptions).toEqual([]);
    },
  );

  it.each(["", "workflow-1", "11111111-1111-1111-8111-111111111111"])(
    "rejects invalid Workflow scope %j before subscribing",
    (id) => {
      const rpc = transport();
      const client = new ApiClient(rpc, unexpectedProjectOverflow);
      expect(() =>
        client.subscribeWorkflow({ ...workflowScope, workflowID: id }, eventCollector([])),
      ).toThrow(ValidationError);
      expect(rpc.descriptorSubscriptions).toEqual([]);
    },
  );

  it("adapts Label catalog and Task assignment events through typed scopes", async () => {
    const rpc = transport();
    const client = new ApiClient(rpc, unexpectedProjectOverflow);
    const events: WorkflowProjectEvent[] = [];
    observeProject(client, events);
    await waitFor(() => {
      expect(rpc.descriptorSubscriptions).toContain(projectService.subscribe);
    });
    rpc.emitDescriptor(
      projectService.subscribe,
      projectService.event,
      create(pb.ProjectEventSchema, {
        action: pb.ProjectEventAction.WORKFLOW_PROJECT_EVENT_ACTION_RENAMED,
        resource: pb.ProjectEventResource.WORKFLOW_PROJECT_EVENT_RESOURCE_LABEL,
        projectId: "project-1",
        primaryEntityId: "label-1",
        occurredAt: event.occurredAt,
      }),
    );
    rpc.emitDescriptor(
      projectService.subscribe,
      projectService.event,
      create(pb.ProjectEventSchema, {
        ...event,
        action: pb.ProjectEventAction.WORKFLOW_PROJECT_EVENT_ACTION_LABELS_CHANGED,
        relatedIds: [],
      }),
    );
    await waitFor(() => {
      expect(events).toHaveLength(2);
    });
    expect(events).toMatchObject([
      { action: "renamed", resource: "label", workflowID: null, relatedIDs: [] },
      { action: "labels_changed", resource: "task", workflowID, relatedIDs: [] },
    ]);
  });

  it("surfaces malformed binary events without delivering an event", () => {
    const rpc = transport();
    const client = new ApiClient(rpc, unexpectedProjectOverflow);
    const events: WorkflowProjectEvent[] = [];
    const errors: Error[] = [];
    client.subscribeWorkflow(workflowScope, eventCollector(events, errors));
    rpc.emitDescriptorBytes(projectService.subscribe, new Uint8Array([0xff]));
    expect(events).toEqual([]);
    expect(errors).toHaveLength(1);
  });

  it("rejects actions that do not belong to the event resource", () => {
    const rpc = transport();
    const client = new ApiClient(rpc, unexpectedProjectOverflow);
    const events: WorkflowProjectEvent[] = [];
    client.subscribeWorkflow(workflowScope, eventCollector(events));
    for (const action of [pb.ProjectEventAction.WORKFLOW_PROJECT_EVENT_ACTION_LINKED]) {
      expect(() => {
        rpc.emitDescriptor(
          projectService.subscribe,
          projectService.event,
          create(pb.ProjectEventSchema, { ...event, action }),
        );
      }).toThrow();
    }
    expect(events).toEqual([]);
  });

  it("surfaces a failed start and delivers successful start and completion outcomes", () => {
    const rpc = new FakeRpcTransport([
      {
        subscriptionDescriptor: projectService.subscribe,
        startResult: create(pb.ProjectSubscriptionStartResultSchema, {
          outcome: {
            case: "error",
            value: {
              code: "internal_failure",
              detail: { case: "internalFailure", value: { cause: "Subscription rejected" } },
            },
          },
        }),
      },
    ]);
    const errors: Error[] = [];
    new ApiClient(rpc, unexpectedProjectOverflow).subscribeWorkflow(
      workflowScope,
      eventCollector([], errors),
    );
    rpc.openDescriptor(projectService.subscribe);
    expect(errors).toHaveLength(1);

    const success = transport();
    const opened = vi.fn();
    const completed = vi.fn();
    const subscription = new ApiClient(success, unexpectedProjectOverflow).subscribeWorkflow(workflowScope, {
      ...eventCollector([]),
      onOpen: opened,
      onComplete: completed,
    });
    success.openDescriptor(projectService.subscribe);
    expect(opened).toHaveBeenCalledTimes(1);
    success.completeDescriptor(
      projectService.subscribe,
      projectService.complete,
      create(StreamCompletionSchema, { code: StreamFailureCode.INTERNAL_FAILURE, message: "stream stopped" }),
    );
    expect(completed.mock.calls[0]?.[0]).toBe(StreamFailureCode.INTERNAL_FAILURE);
    subscription.close();
    expect(success.descriptorSubscriptions).toEqual([]);
  });
});

function observeProject(
  client: ApiService,
  events: WorkflowProjectEvent[],
  errors: Error[] = [],
  projectID = "project-1",
) {
  const observation = Atom.make(
    Stream.runForEach(client.subscribeProject(projectID), (value) =>
      Effect.sync(() => {
        if (value.kind === "event") events.push(value.event);
        if (value.kind === "error") errors.push(value.error);
      }),
    ).pipe(Effect.as(null)),
    { initialValue: null },
  );
  return renderHook(() => useAtomSuspense(observation), {
    wrapper: ({ children }: { children: ReactNode }) => createElement(RegistryProvider, { children }),
  });
}

function eventCollector(events: WorkflowProjectEvent[], errors: Error[] = []) {
  return {
    onEvent(event: WorkflowProjectEvent) {
      events.push(event);
    },
    onComplete() {
      return;
    },
    onError(error: Error) {
      errors.push(error);
    },
  };
}
