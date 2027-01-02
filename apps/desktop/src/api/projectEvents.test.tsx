import { RegistryProvider, useAtomSuspense } from "@effect/atom-react";
import { act, render, waitFor } from "@testing-library/react";
import * as Effect from "effect/Effect";
import * as Stream from "effect/Stream";
import * as Atom from "effect/reactivity/Atom";
import { Component, type ReactElement } from "react";
import { expect, it, vi } from "bun:test";

import { createTestServices, startupRoutes } from "@/test-support/app-services";
import { create } from "@app/server-api-contract";
import {
  ProjectEventSchema,
  ProjectEventAction,
  ProjectEventResource,
  ProjectSubscriptionService,
} from "@app/server-api-contract/gen/kent/api/workflow_definition/workflow_definition_pb";
import {
  SessionCategory,
  SessionGroup,
} from "@app/server-api-contract/gen/kent/api/project/session_catalog_pb";
import type { ProjectObservation } from "./projectEvents";

it("opens a Project observation only while mounted and closes it on disposal", async () => {
  const { api, transport } = createTestServices(startupRoutes);
  const subscribe = vi.spyOn(transport, "subscribeDescriptor");
  const events = api.subscribeProject("project-1");
  expect(subscribe).not.toHaveBeenCalled();
  const observation = Atom.make(Stream.runForEach(events, () => Effect.void).pipe(Effect.as(null)), {
    initialValue: null,
  });
  function Reader() {
    useAtomSuspense(observation);
    return null;
  }
  const view = render(
    <RegistryProvider>
      <Reader />
    </RegistryProvider>,
  );
  await waitFor(() => {
    expect(subscribe).toHaveBeenCalledTimes(1);
  });
  const subscription = subscribe.mock.results[0];
  if (subscription?.type !== "return") throw new Error("Project observation did not subscribe.");
  const close = vi.spyOn(subscription.value, "close");
  await act(async () => {
    view.unmount();
  });
  await waitFor(() => {
    expect(close).toHaveBeenCalledTimes(1);
  });
});

it("delivers a catalog entry version exactly and keeps ordinary catalog updates unqualified", async () => {
  const { api, transport } = createTestServices(startupRoutes);
  const received: ProjectObservation[] = [];
  const observation = Atom.make(
    Stream.runForEach(api.subscribeProject("project-1"), (value) =>
      Effect.sync(() => {
        received.push(value);
      }),
    ).pipe(Effect.as(null)),
    { initialValue: null },
  );
  function Reader() {
    useAtomSuspense(observation);
    return null;
  }
  const method = ProjectSubscriptionService.method;
  const view = render(
    <RegistryProvider>
      <Reader />
    </RegistryProvider>,
  );
  await waitFor(() => {
    expect(transport.descriptorSubscriptionStarts).toHaveLength(1);
  });
  const publisherID = "11111111-1111-4111-8111-111111111111";
  const entries = 9007199254740993n;
  const base = {
    resource: ProjectEventResource.WORKFLOW_PROJECT_EVENT_RESOURCE_SESSION_CATALOG,
    action: ProjectEventAction.WORKFLOW_PROJECT_EVENT_ACTION_UPDATED,
    occurredAt: { seconds: 1n, nanos: 0 },
    primaryEntityId: "session-1",
    projectId: "project-1",
  };
  try {
    await act(async () => {
      transport.openDescriptor(method.subscribe);
      transport.emitDescriptor(
        method.subscribe,
        method.event,
        create(ProjectEventSchema, {
          ...base,
          sessionGroupEntry: {
            category: SessionCategory.SUBAGENT,
            group: SessionGroup.NEEDS_ATTENTION,
            entryVersion: { publisherId: publisherID, entries },
          },
        }),
      );
      transport.emitDescriptor(method.subscribe, method.event, create(ProjectEventSchema, base));
    });
    await waitFor(() => {
      expect(received).toHaveLength(3);
    });
    expect(received[0]).toEqual({ kind: "open" });
    expect(received[1]).toMatchObject({
      kind: "event",
      event: {
        resource: "session_catalog",
        projectID: "project-1",
        sessionGroupEntry: {
          group: "needs_attention",
          category: "subagent",
          entryVersion: { publisherID, entries },
        },
      },
    });
    expect(received[2]).toMatchObject({ kind: "event", event: { resource: "session_catalog" } });
    expect(received[2]).not.toHaveProperty("event.sessionGroupEntry");
  } finally {
    view.unmount();
  }
});

it("retains 1,000 queued observations and reports each incoming overflow without ending production observation", async () => {
  const { api, transport, logger } = createTestServices(startupRoutes);
  const received: ProjectObservation[] = [];
  const subscribe = vi.spyOn(transport, "subscribeDescriptor");
  const observation = Atom.make(
    Stream.runForEach(api.subscribeProject("project-1"), (value) =>
      Effect.sync(() => {
        received.push(value);
      }),
    ).pipe(Effect.as(null)),
    { initialValue: null },
  );
  function Reader() {
    useAtomSuspense(observation);
    return null;
  }
  render(
    <RegistryProvider>
      <Reader />
    </RegistryProvider>,
  );
  await waitFor(() => {
    expect(subscribe).toHaveBeenCalledTimes(1);
  });
  await act(async () => {
    for (let index = 0; index < 1002; index++) {
      transport.emitDescriptor(
        ProjectSubscriptionService.method.subscribe,
        ProjectSubscriptionService.method.event,
        wireEvent(index),
      );
    }
  });
  expect(received.filter((value) => value.kind === "event")).toHaveLength(1000);
  expect(logger.entries()).toHaveLength(2);
  expect(logger.entries()[0]?.context).toMatchObject({
    projectID: "project-1",
    primaryEntityID: "00000000-0000-4000-8000-000000001000",
  });
  await act(async () => {
    transport.emitDescriptor(
      ProjectSubscriptionService.method.subscribe,
      ProjectSubscriptionService.method.event,
      wireEvent(1002),
    );
  });
  expect(received.at(-1)).toMatchObject({
    kind: "event",
    event: { primaryEntityID: "00000000-0000-4000-8000-000000001002" },
  });
});

function wireEvent(index: number) {
  return create(ProjectEventSchema, {
    resource: ProjectEventResource.WORKFLOW_PROJECT_EVENT_RESOURCE_TASK,
    action: ProjectEventAction.WORKFLOW_PROJECT_EVENT_ACTION_UPDATED,
    occurredAt: { seconds: 0n, nanos: 1_000_000 },
    primaryEntityId: `00000000-0000-4000-8000-${String(index).padStart(12, "0")}`,
    projectId: "project-1",
    workflowId: "11111111-1111-4111-8111-111111111111",
  });
}

it("surfaces debug overflow at the mounted React boundary and closes observation", async () => {
  globalThis.__KENT_TEST_ENV__.KENT_DEBUG = "true";
  const consoleError = vi.spyOn(console, "error").mockImplementation(() => undefined);
  try {
    const { api, transport, logger } = createTestServices(startupRoutes);
    const subscribe = vi.spyOn(transport, "subscribeDescriptor");
    const caught = vi.fn();
    const observation = Atom.make(
      Stream.runForEach(api.subscribeProject("project-1"), () => Effect.void).pipe(Effect.as(null)),
      { initialValue: null },
    );
    class Boundary extends Component<{ content: ReactElement }, { failed: boolean }> {
      override state = { failed: false };
      static getDerivedStateFromError() {
        return { failed: true };
      }
      override componentDidCatch(error: Error) {
        caught(error);
      }
      override render() {
        return this.state.failed ? null : this.props.content;
      }
    }
    function Reader() {
      useAtomSuspense(observation);
      return null;
    }
    render(
      <RegistryProvider>
        <Boundary content={<Reader />} />
      </RegistryProvider>,
    );
    await waitFor(() => {
      expect(subscribe).toHaveBeenCalledTimes(1);
    });
    const subscription = subscribe.mock.results[0];
    if (subscription?.type !== "return") throw new Error("Project observation did not subscribe.");
    const close = vi.spyOn(subscription.value, "close");
    await act(async () => {
      for (let index = 0; index < 1001; index++)
        transport.emitDescriptor(
          ProjectSubscriptionService.method.subscribe,
          ProjectSubscriptionService.method.event,
          wireEvent(index),
        );
    });
    await waitFor(() => {
      expect(caught).toHaveBeenCalledTimes(1);
    });
    expect(logger.entries()).toHaveLength(1);
    await waitFor(() => {
      expect(close).toHaveBeenCalledTimes(1);
    });
  } finally {
    consoleError.mockRestore();
  }
});
