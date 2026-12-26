import { create } from "@app/server-api-contract";
import * as file from "@app/server-api-contract/gen/kent/api/workflow_definition/workflow_file_pb";
import { projectWorkflowLink, workflowValidationResults } from "./clientWorkflowProjection";

export function workflowFileOpen({ validationResults, ...facts }: file.FileOpenResponseValid) {
  return { ...facts, validation: workflowValidationResults(validationResults) };
}

export function workflowFileSaveInput(
  selection: file.FileSelection,
  edit: Omit<file.FileDraftEdit, "$typeName">,
  options: Pick<file.FileSaveRequest, "overwrite" | "confirmation">,
) {
  return create(file.FileSaveRequestSchema, { selection, edit, ...options });
}

export function workflowFileApply(value: file.FileApplyResponseValid) {
  return { apply: value.apply ? fileApply(value.apply) : null, source: value.source ?? null };
}

function fileApply({ validationResults, link, ...facts }: file.FileApplyResultValid) {
  return {
    ...facts,
    validation: workflowValidationResults(validationResults),
    link: link && projectWorkflowLink(link),
  };
}

export function workflowFileSave({ apply, validationResults, ...facts }: file.FileSaveResponseValid) {
  return {
    ...facts,
    apply: apply && fileApply(apply),
    validation: workflowValidationResults(validationResults),
  };
}

export function workflowFileCatalog({ entries, nextOffset }: file.FileCatalogResponseValid) {
  return {
    entries: entries.map(({ link, ...entry }) => ({ ...entry, link: link && projectWorkflowLink(link) })),
    nextOffset,
  };
}

export function workflowFileDeleteInput(
  impact: file.FileDeleteImpact,
  source: file.FileDeletePreviewResponse["source"],
  replacementDefault?: string,
) {
  return create(file.FileDeleteRequestSchema, {
    confirmedImpact: impact,
    confirmedSourceKind: source?.kind,
    replacementDefault,
  });
}

export function workflowFileDelete({ preview, deleted, file }: file.FileDeleteResponseValid) {
  return {
    deleted,
    file,
    impact: preview?.impact,
    source: preview?.source,
    blockers: preview?.blockers ?? [],
  };
}
