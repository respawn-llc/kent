import { beforeEach, describe, expect, it, vi } from "bun:test";
import { QueryClient } from "@tanstack/react-query";
import { RegistryProvider, useAtomSuspense } from "@effect/atom-react";
import { act, renderHook, waitFor } from "@testing-library/react";
import { createElement, type ReactNode } from "react";

import type { WorkflowProjectEvent } from "@/api";
import { createTestServices, startupRoutes } from "@/test-support/app-services";
import { deferred } from "@/test-support/chat-runtime";
import { projectEventsFixture } from "@/test-support/project-events";
import { appI18n } from "@/i18n";
import { workflowEditorObservation } from "./workflowEditorObservation";
import { shouldNotifyWorkflowEditorRefresh, shouldRefreshWorkflowEditor } from "./workflowEditorEvents";

const fixture = {
  push: vi.fn<Parameters<typeof workflowEditorObservation>[0]["push"]>(),
};
const linkedWorkflowID = "11111111-1111-4111-8111-111111111111";

function workflowEvent(
  action: WorkflowProjectEvent["action"],
  workflowID = "workflow-1",
): WorkflowProjectEvent {
  return {
    action,
    occurredAtUnixMs: 1,
    primaryEntityID: workflowID,
    projectID: null,
    relatedIDs: [],
    resource: "workflow",
    workflowID,
  };
}

describe("Workflow Editor event effects", () => {
  beforeEach(() => {
    fixture.push.mockClear();
  });

  it("refreshes and notifies for a matching graph save only", () => {
    const event = workflowEvent("graph_saved");

    expect(shouldRefreshWorkflowEditor(event, "project-1", "workflow-1")).toBe(true);
    expect(shouldNotifyWorkflowEditorRefresh(event, "project-1", "workflow-1")).toBe(true);
    expect(shouldRefreshWorkflowEditor(event, "project-1", "workflow-2")).toBe(false);
  });

  it("refreshes a linked editor from one observation and reports a failed completion", async () => {
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    const openRefresh = deferred<undefined>();
    const invalidation = vi
      .spyOn(queryClient, "invalidateQueries")
      .mockImplementationOnce(async () => openRefresh.promise);
    const { api, transport } = createTestServices(startupRoutes);
    const events = projectEventsFixture(transport);
    const observation = workflowEditorObservation({
      api,
      client: queryClient,
      projectID: "project-1",
      workflowID: linkedWorkflowID,
      t: appI18n.t,
      push: fixture.push,
    });
    const view = renderHook(() => useAtomSuspense(observation).value, {
      wrapper: ({ children }: Readonly<{ children: ReactNode }>) =>
        createElement(RegistryProvider, { children }),
    });
    await waitFor(() => {
      expect(events.startCount).toBe(1);
    });
    act(() => {
      events.open();
    });
    await waitFor(() => {
      expect(invalidation).toHaveBeenCalledTimes(5);
    });
    expect(fixture.push).not.toHaveBeenCalled();
    invalidation.mockClear();

    act(() => {
      events.emit({ action: "graph_saved", resource: "workflow", projectID: null });
      events.emit({ action: "unlinked", resource: "workflow_link" });
    });
    expect(fixture.push).not.toHaveBeenCalled();
    await act(async () => {
      openRefresh.resolve(undefined);
      await openRefresh.promise;
    });
    await waitFor(() => {
      expect(invalidation).toHaveBeenCalledTimes(5);
      expect(fixture.push).toHaveBeenCalledTimes(1);
    });
    const invalidatedQueryKeys = invalidation.mock.calls.map((call) => {
      const [request] = call;
      if (request === undefined) {
        throw new Error("Workflow Editor invalidated a query without a request.");
      }
      return request.queryKey;
    });
    expect(invalidatedQueryKeys).toContainEqual(["project-workflow-links", "project-1"]);
    expect(invalidatedQueryKeys).toContainEqual(["board", "project-1", linkedWorkflowID]);
    expect(invalidatedQueryKeys).toContainEqual(["board-node-cards", "project-1", linkedWorkflowID]);
    expect(invalidatedQueryKeys).toContainEqual(["workflow-definition", linkedWorkflowID]);
    expect(invalidatedQueryKeys).toContainEqual(["workflow-validation", linkedWorkflowID, "execution"]);

    invalidation.mockClear();
    fixture.push.mockClear();
    act(() => {
      events.emit({
        action: "graph_saved",
        resource: "workflow",
        projectID: null,
        workflowID: "22222222-2222-4222-8222-222222222222",
      });
      events.emit({ action: "linked", resource: "workflow_link", projectID: "project-2" });
    });
    await act(async () => {
      await Promise.resolve();
    });
    expect(invalidation).not.toHaveBeenCalled();
    expect(fixture.push).not.toHaveBeenCalled();

    act(() => {
      events.emit({ action: "linked", resource: "workflow_link" });
    });
    await waitFor(() => {
      expect(invalidation).toHaveBeenCalledTimes(5);
      expect(fixture.push).toHaveBeenCalledTimes(1);
    });

    act(() => {
      events.completeWithGap();
    });
    await waitFor(() => {
      expect(view.result.current).toBeInstanceOf(Error);
      expect(events.activeCount).toBe(0);
    });
    expect(events.startCount).toBe(1);

    view.unmount();
    queryClient.clear();
  });

  it("refreshes a deleted Workflow without showing the normal update notice", () => {
    const event = workflowEvent("deleted");

    expect(shouldRefreshWorkflowEditor(event, "project-1", "workflow-1")).toBe(true);
    expect(shouldNotifyWorkflowEditorRefresh(event, "project-1", "workflow-1")).toBe(false);
  });
});
