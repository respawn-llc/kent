import { create } from "@app/server-api-contract";
import type { ModeValidationResultValid } from "@app/server-api-contract/gen/kent/api/workflow_definition/workflow_definition_pb";
import * as file from "@app/server-api-contract/gen/kent/api/workflow_definition/workflow_file_pb";
import { projectWorkflowLink, workflowValidationResults } from "./clientWorkflowProjection";

function withValidation<T extends { validationResults: readonly ModeValidationResultValid[] }>({
  validationResults,
  ...facts
}: T) {
  return { ...facts, validation: workflowValidationResults(validationResults) };
}

export const workflowFileOpen = withValidation<file.FileOpenResponseValid>;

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

function fileApply({ link, ...facts }: file.FileApplyResultValid) {
  return { ...withValidation(facts), link: link && projectWorkflowLink(link) };
}

export function workflowFileSave({ apply, ...facts }: file.FileSaveResponseValid) {
  return { ...withValidation(facts), apply: apply && fileApply(apply) };
}

export function workflowFileDeleteInput(
  impact: file.FileDeleteImpact,
  source: file.FileDeletePreviewResponse["source"],
  replacementDefault?: string,
) {
  return create(file.FileDeleteRequestSchema, {
    confirmedImpact: impact,
    confirmedSource: source && { kind: source.kind, fingerprint: source.fingerprint },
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
