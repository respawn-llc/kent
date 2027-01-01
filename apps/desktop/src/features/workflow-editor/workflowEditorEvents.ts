import type { WorkflowProjectEvent } from "@/api";

export function shouldRefreshWorkflowEditor(
  event: WorkflowProjectEvent,
  projectID: string | null,
  workflowID: string,
): boolean {
  return (
    shouldRefreshWorkflowDefinition(event, workflowID) ||
    shouldRefreshWorkflowLink(event, projectID, workflowID)
  );
}

export function shouldNotifyWorkflowEditorRefresh(
  event: WorkflowProjectEvent,
  projectID: string | null,
  workflowID: string,
): boolean {
  if (shouldRefreshWorkflowDefinition(event, workflowID)) return event.action !== "deleted";
  if (shouldRefreshWorkflowLink(event, projectID, workflowID)) return event.action !== "unlinked";
  return false;
}

function shouldRefreshWorkflowDefinition(event: WorkflowProjectEvent, workflowID: string): boolean {
  return (
    event.resource === "workflow" &&
    event.projectID === null &&
    event.workflowID === workflowID &&
    workflowDefinitionActions.has(event.action)
  );
}

function shouldRefreshWorkflowLink(
  event: WorkflowProjectEvent,
  projectID: string | null,
  workflowID: string,
): boolean {
  return (
    event.resource === "workflow_link" &&
    projectID !== null &&
    event.projectID === projectID &&
    workflowLinkActions.has(event.action) &&
    event.workflowID === workflowID
  );
}

const workflowDefinitionActions = new Set(["updated", "deleted", "graph_saved"]);
const workflowLinkActions = new Set(["linked", "default_changed", "unlinked"]);
