import type * as pb from "@app/server-api-contract/gen/kent/api/workflow_definition/workflow_definition_pb";
import type {
  ProjectWorkflowLink,
  WorkflowDefinition,
  WorkflowDeleteImpact,
  WorkflowDerivedWiring,
  WorkflowGraphEntityReference,
  WorkflowGraphSaveBlocker,
  WorkflowGraphSaveImpact,
  WorkflowGraphSavePreview,
  WorkflowGraphValidationResults,
  WorkflowRecord,
  WorkflowValidation,
  WorkflowValidationError,
  WorkflowValidationErrorDetails,
} from "./models";
import type { WorkflowSelectorApplicability } from "./workflowSelectionModels";
import {
  workflowAssigneeSelection,
  workflowCompletionMode,
  workflowContextMode,
  workflowContextSourceKind,
  workflowExecutionTargetMode,
  workflowGraphEntityType,
  workflowNodeKind,
  workflowParameterPurpose,
  workflowSelectorReason,
  workflowThinkingSelection,
  workflowValidationMode,
} from "./workflowProtoValues";

export function workflowRecord(value: pb.WorkflowRecordValid): WorkflowRecord {
  const record: WorkflowRecord = {
    id: value.id,
    name: value.name,
    description: value.description,
    version: Number(value.version),
    executionTargetPolicy: {
      mode: workflowExecutionTargetMode.decode(value.executionTargetPolicy.mode),
      customRef: value.executionTargetPolicy.customRef ?? null,
    },
  };
  return value.projectLink === undefined
    ? record
    : {
        ...record,
        projectLink: {
          isDefault: value.projectLink.default,
          id: value.projectLink.id,
          sourcePath: value.projectLink.sourcePath,
        },
      };
}

export function projectWorkflowLink(value: pb.ProjectWorkflowLink): ProjectWorkflowLink {
  return { id: value.id, projectID: value.projectId, workflowID: value.workflowId, isDefault: value.default };
}

export function workflowDefinition(value: pb.WorkflowDefinitionValid): WorkflowDefinition {
  return {
    workflow: workflowRecord(value.workflow),
    nodeGroups: value.nodeGroups.map((group) => ({
      id: group.groupId,
      workflowID: group.workflowId,
      key: group.groupKey,
      name: group.displayName ?? null,
      sortOrder: group.sortOrder,
    })),
    nodes: value.nodes.map((node) => ({
      id: node.id,
      workflowID: node.workflowId,
      key: node.key,
      kind: workflowNodeKind.decode(node.kind),
      name: node.displayName,
      groupID: node.groupId ?? null,
      subagentRole: node.subagentRole ?? "",
      completionMode:
        node.completionMode === undefined ? "" : workflowCompletionMode.decode(node.completionMode),
      scriptPath: node.scriptPath ?? null,
      joinInputProviders: node.joinInputProviders.map((provider) => ({
        inputName: provider.inputName,
        providerEdgeID: provider.providerEdgeId,
      })),
    })),
    transitionGroups: value.transitionGroups.map((group) => ({
      id: group.id,
      workflowID: group.workflowId,
      sourceNodeID: group.sourceNodeId,
      transitionID: group.transitionId,
      name: group.displayName,
      description: group.description,
    })),
    edges: value.edges.map((edge) => {
      return {
        id: edge.id,
        workflowID: edge.workflowId,
        transitionGroupID: edge.transitionGroupId,
        key: edge.key,
        targetNodeID: edge.targetNodeId,
        assigneeSelection: workflowAssigneeSelection.decode(edge.assigneeSelection),
        thinkingSelection: workflowThinkingSelection.decode(edge.thinkingSelection),
        requiresApproval: edge.requiresApproval,
        contextMode: workflowContextMode.decode(edge.contextMode),
        contextSource: {
          kind: workflowContextSourceKind.decode(edge.contextSource.kind),
          nodeKey: edge.contextSource.nodeKey ?? "",
        },
        promptTemplate: edge.promptTemplate,
        parameters: edge.parameters.map((parameter) => ({
          key: parameter.key,
          description: parameter.description,
          purpose: workflowParameterPurpose.decode(parameter.purpose),
        })),
        inputBindings: edge.inputBindings.map((binding) => ({
          name: binding.name,
          source: binding.source,
          field: binding.field,
        })),
        outputRequirements: edge.outputRequirements.map((requirement) => ({
          fieldName: requirement.fieldName,
        })),
      };
    }),
    derivedWiring: workflowWiring(value.derivedWiring),
  };
}

export function workflowValidationError(value: pb.WorkflowValidationError): WorkflowValidationError {
  return {
    code: value.code,
    message: value.message,
    workflowID: value.workflowId ?? null,
    nodeID: value.nodeId ?? null,
    transitionGroupID: value.transitionGroupId ?? null,
    edgeID: value.edgeId ?? null,
    relatedIDs: value.relatedIds,
    blocksContext: value.blocksContext,
    details: workflowValidationDetails(value.details),
    ...(value.fileLocation && { fileLocation: workflowFileValidationLocation(value.fileLocation) }),
    ...(value.relatedFileLocations.length > 0 && {
      relatedFileLocations: value.relatedFileLocations.map(workflowFileValidationLocation),
    }),
    ...(value.providerFileLocation && {
      providerFileLocation: workflowFileValidationLocation(value.providerFileLocation),
    }),
  };
}

function workflowFileValidationLocation(value: pb.WorkflowValidationError_FileLocation) {
  return {
    group: value.group ?? null,
    node: value.node ?? null,
    transition: value.transition ?? null,
    branch: value.branch ?? null,
    parameterIndex: value.parameterIndex ?? null,
  };
}

function workflowValidationDetails(
  details: pb.WorkflowValidationErrorDetails | undefined,
): WorkflowValidationErrorDetails {
  if (details === undefined) {
    return {
      fieldName: "",
      inputName: "",
      placeholder: "",
      providerEdgeID: null,
      role: null,
      requiredTool: null,
    };
  }
  return {
    fieldName: details.fieldName,
    inputName: details.inputName,
    placeholder: details.placeholder,
    providerEdgeID: details.providerEdgeId ?? null,
    role: details.role ?? null,
    requiredTool: details.requiredTool ?? null,
  };
}
export function workflowValidation(value: pb.ValidateResponse): WorkflowValidation {
  return { valid: value.valid, errors: value.errors.map(workflowValidationError) };
}

function workflowApplicability(value: pb.SelectorApplicability): WorkflowSelectorApplicability {
  return {
    available: value.available,
    parameterVisible: value.parameterVisible,
    reason: workflowSelectorReason.decode(value.reason),
  };
}

export function workflowWiring(value: pb.DerivedWiringValid): WorkflowDerivedWiring {
  return {
    nodes: value.nodes.map((node) => ({
      nodeID: node.nodeId,
      possibleProvisionFields: node.possibleProvisionFields.map(workflowOutputField),
      joinOutputFields: node.joinOutputFields.map(workflowOutputField),
    })),
    transitionGroups: value.transitionGroups.map((group) => ({
      transitionGroupID: group.transitionGroupId,
      requiredProvisionFields: group.requiredProvisionFields.map(workflowOutputField),
    })),
    edges: value.edges.map((edge) => ({
      edgeID: edge.edgeId,
      inputBindings: edge.inputBindings.map((binding) => ({
        name: binding.name,
        source: binding.source,
        field: binding.field,
      })),
      requiredProvisionFields: edge.requiredProvisionFields.map(workflowOutputField),
      requiredProviderFields: edge.requiredProviderFields.map(workflowOutputField),
      assigneeSelectionApplicability: workflowApplicability(edge.assigneeSelectionApplicability),
      thinkingSelectionApplicability: workflowApplicability(edge.thinkingSelectionApplicability),
    })),
    diagnostics: value.diagnostics.map(workflowValidationError),
  };
}

function workflowOutputField(value: pb.OutputField) {
  return { name: value.name, description: value.description };
}

export function workflowValidationResults(
  values: readonly pb.ModeValidationResultValid[],
): WorkflowGraphValidationResults {
  const results: Partial<Record<"draft" | "task_creation" | "execution", WorkflowValidation>> = {};
  for (const value of values)
    results[workflowValidationMode.decode(value.mode)] = workflowValidation(value.result);
  return results;
}

function graphEntity(value: pb.GraphEntityReference): WorkflowGraphEntityReference {
  return { entityType: workflowGraphEntityType.decode(value.entityType), entityID: value.entityId };
}

function graphImpact(value: pb.GraphSaveImpact): WorkflowGraphSaveImpact {
  return {
    removedNodeGroupCount: Number(value.removedNodeGroupCount),
    removedNodeCount: Number(value.removedNodeCount),
    removedTransitionGroupCount: Number(value.removedTransitionGroupCount),
    removedEdgeCount: Number(value.removedEdgeCount),
    nodeTaskReferenceCount: Number(value.nodeTaskReferenceCount),
    edgeTaskReferenceCount: Number(value.edgeTaskReferenceCount),
  };
}

function graphBlocker(value: pb.GraphSaveBlocker): WorkflowGraphSaveBlocker {
  return {
    code: value.code,
    message: value.message,
    count: Number(value.count),
    affectedEntities: value.affectedEntities.map(graphEntity),
  };
}

export function workflowSavePreview(
  value: pb.GraphSavePreviewSuccessValid | pb.GraphSaveSuccessValid,
): WorkflowGraphSavePreview {
  return {
    impact: graphImpact(value.impact),
    blockers: value.blockers.map(graphBlocker),
    confirmationRequired: value.confirmationRequired,
  };
}

export function workflowDeleteImpact(value: pb.DeleteImpact): WorkflowDeleteImpact {
  return {
    workflowID: value.workflowId,
    version: Number(value.version),
    projectCount: Number(value.projectCount),
    linkCount: Number(value.linkCount),
    defaultReplacementProjectCount: Number(value.defaultReplacementProjectCount),
    taskCount: Number(value.taskCount),
    currentNodeCount: Number(value.currentNodeCount),
    pendingApprovalCount: Number(value.pendingApprovalCount),
    blockedTaskCount: Number(value.blockedTaskCount),
  };
}
