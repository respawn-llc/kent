import { describe, expect, it } from "bun:test";
import type { WorkflowProjectEvent } from "@/api";
import { workflowProjectEventCanChangeTaskSearch } from "./workflowProjectEvents";

describe("Workflow Project event search effects", () => {
  it("refreshes Task Search for Task changes and Workflow deletion", () => {
    const event = {
      action: "updated",
      occurredAtUnixMs: 1,
      primaryEntityID: "00000000-0000-4000-8000-000000000001",
      projectID: "project-1",
      relatedIDs: [],
      resource: "task",
      workflowID: null,
    } satisfies WorkflowProjectEvent;
    expect(workflowProjectEventCanChangeTaskSearch(event)).toBe(true);
    expect(
      workflowProjectEventCanChangeTaskSearch({
        ...event,
        action: "deleted",
        primaryEntityID: "workflow-1",
        resource: "workflow",
      }),
    ).toBe(true);
    expect(
      workflowProjectEventCanChangeTaskSearch({
        ...event,
        primaryEntityID: "workflow-1",
        resource: "workflow",
      }),
    ).toBe(false);
  });
});
