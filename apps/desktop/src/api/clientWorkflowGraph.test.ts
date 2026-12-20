import { describe, expect, it } from "bun:test";
import { create, validate } from "@app/server-api-contract";
import {
  GraphSavePreviewRequestSchema,
  ValidationMode,
  WorkflowGraphService,
} from "@app/server-api-contract/gen/kent/api/workflow_definition/workflow_definition_pb";
import type { WorkflowGraphDraft } from "./workflowGraphModels";
import { workflowGraphDraftPayload } from "./clientWorkflowGraph";
import { workflowGraphDraft } from "./clientWorkflowGraph.testFixtures";

describe("Workflow graph draft payload", () => {
  it("trims selected Node references while preserving padded Node declarations", () => {
    const draft: WorkflowGraphDraft = {
      ...workflowGraphDraft,
      nodes: [
        ...workflowGraphDraft.nodes,
        {
          id: "10000000-0000-4000-8000-000000000099",
          key: " agent ",
          kind: "agent",
          name: "Agent",
          groupID: null,
          subagentRole: "coder",
          joinInputProviders: [],
        },
      ],
      edges: workflowGraphDraft.edges.map((edge) => ({
        ...edge,
        contextSource: { kind: "selected_node", nodeKey: " agent " },
      })),
    };

    const graph = workflowGraphDraftPayload(draft);
    const workflowId = "11111111-1111-4111-8111-111111111111";
    const request = create(WorkflowGraphService.method.validateDraft.input, {
      workflowId,
      graph,
      modes: [ValidationMode.WORKFLOW_VALIDATION_MODE_DRAFT],
    });
    const previewRequest = create(GraphSavePreviewRequestSchema, {
      workflowId,
      expectedVersion: 1n,
      graph,
    });

    expect(graph.nodes.find((node) => node.id === "10000000-0000-4000-8000-000000000099")?.key).toBe(
      " agent ",
    );
    expect(graph.edges[0]?.contextSource?.nodeKey).toBe("agent");
    expect(() => validate(WorkflowGraphService.method.validateDraft.input, request)).not.toThrow();
    expect(() => validate(GraphSavePreviewRequestSchema, previewRequest)).not.toThrow();
  });
});
