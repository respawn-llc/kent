import { create } from "@app/server-api-contract";
import {
  GraphDraftSchema,
  GraphMetadataSchema,
  GraphSaveConfirmationSchema,
} from "@app/server-api-contract/gen/kent/api/workflow_definition/workflow_definition_pb";
import type { WorkflowGraphMetadata, WorkflowGraphSaveConfirmation } from "./models";
import type { WorkflowGraphDraft } from "./workflowGraphModels";
import {
  workflowAssigneeSelection,
  workflowCompletionMode,
  workflowContextMode,
  workflowContextSourceKind,
  workflowExecutionTargetMode,
  workflowNodeKind,
  workflowParameterPurpose,
  workflowThinkingSelection,
} from "./workflowProtoValues";

export function workflowGraphDraftPayload(graph: WorkflowGraphDraft) {
  return create(GraphDraftSchema, {
    nodeGroups: graph.nodeGroups.map((group) => ({
      id: group.id,
      key: group.key,
      displayName: group.name ?? undefined,
    })),
    nodes: graph.nodes.map((node) => ({
      id: node.id,
      key: node.key,
      kind: workflowNodeKind.encode(node.kind),
      displayName: node.name,
      groupId: node.groupID ?? undefined,
      subagentRole: node.subagentRole === "" ? undefined : node.subagentRole,
      completionMode:
        node.completionMode === undefined || node.completionMode === ""
          ? undefined
          : workflowCompletionMode.encode(node.completionMode),
      scriptPath:
        node.scriptPath === undefined || node.scriptPath === null || node.scriptPath.trim().length === 0
          ? undefined
          : node.scriptPath,
      joinInputProviders: node.joinInputProviders.map((provider) => ({
        inputName: provider.inputName,
        providerEdgeId: provider.providerEdgeID,
      })),
    })),
    transitionGroups: graph.transitionGroups.map((group) => ({
      id: group.id,
      sourceNodeId: group.sourceNodeID,
      transitionId: group.transitionID,
      displayName: group.name,
      description: group.description,
    })),
    edges: graph.edges.map((edge) => {
      const contextSourceNodeKey =
        edge.contextSource.kind === "selected_node"
          ? trimWorkflowKey(edge.contextSource.nodeKey)
          : edge.contextSource.nodeKey;
      return {
        id: edge.id,
        transitionGroupId: edge.transitionGroupID,
        key: edge.key,
        targetNodeId: edge.targetNodeID,
        assigneeSelection: workflowAssigneeSelection.encode(edge.assigneeSelection),
        thinkingSelection: workflowThinkingSelection.encode(edge.thinkingSelection),
        requiresApproval: edge.requiresApproval,
        contextMode: workflowContextMode.encode(edge.contextMode),
        contextSource: {
          kind: workflowContextSourceKind.encode(edge.contextSource.kind),
          nodeKey: contextSourceNodeKey === "" ? undefined : contextSourceNodeKey,
        },
        promptTemplate: edge.promptTemplate,
        parameters: edge.parameters.map((parameter) => ({
          key: parameter.key,
          description: parameter.description,
          purpose: workflowParameterPurpose.encode(parameter.purpose),
        })),
      };
    }),
  });
}

// Match Go's strings.TrimSpace boundaries; JavaScript trim omits U+0085.
const workflowKeyWhitespace = new Set([
  0x0009, 0x000a, 0x000b, 0x000c, 0x000d, 0x0020, 0x0085, 0x00a0, 0x1680, 0x2000, 0x2001, 0x2002, 0x2003,
  0x2004, 0x2005, 0x2006, 0x2007, 0x2008, 0x2009, 0x200a, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000,
]);

function trimWorkflowKey(value: string): string {
  let start = 0;
  let end = value.length;
  while (start < end && isWorkflowKeyWhitespace(value.codePointAt(start) ?? -1)) {
    start += 1;
  }
  while (end > start && isWorkflowKeyWhitespace(value.codePointAt(end - 1) ?? -1)) {
    end -= 1;
  }
  return value.slice(start, end);
}

function isWorkflowKeyWhitespace(codePoint: number): boolean {
  return workflowKeyWhitespace.has(codePoint);
}

export function workflowGraphMetadataPayload(metadata: WorkflowGraphMetadata | undefined) {
  return metadata === undefined
    ? undefined
    : create(GraphMetadataSchema, {
        name: metadata.name,
        description: metadata.description,
        executionTargetPolicy: {
          mode: workflowExecutionTargetMode.encode(metadata.executionTargetPolicy.mode),
          customRef: metadata.executionTargetPolicy.customRef ?? undefined,
        },
      });
}

export function workflowGraphSaveConfirmationPayload(
  confirmation: WorkflowGraphSaveConfirmation | undefined,
) {
  return confirmation === undefined
    ? undefined
    : create(GraphSaveConfirmationSchema, {
        expectedRemovedNodeGroupCount: BigInt(confirmation.expectedRemovedNodeGroupCount),
        expectedRemovedNodeCount: BigInt(confirmation.expectedRemovedNodeCount),
        expectedRemovedTransitionGroupCount: BigInt(confirmation.expectedRemovedTransitionGroupCount),
        expectedRemovedEdgeCount: BigInt(confirmation.expectedRemovedEdgeCount),
        expectedNodeTaskReferenceCount: BigInt(confirmation.expectedNodeTaskReferenceCount),
        expectedEdgeTaskReferenceCount: BigInt(confirmation.expectedEdgeTaskReferenceCount),
      });
}
