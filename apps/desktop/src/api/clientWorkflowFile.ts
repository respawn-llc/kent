import { create } from "@app/server-api-contract";
import * as file from "@app/server-api-contract/gen/kent/api/workflow_definition/workflow_file_pb";
import { projectWorkflowLink, workflowRecord, workflowValidationError } from "./clientWorkflowProjection";
import { workflowValidationMode } from "./workflowProtoValues";

function withValidation<T extends { validationResults: readonly file.FileValidationResultValid[] }>({
  validationResults,
  ...facts
}: T) {
  return {
    ...facts,
    validation: Object.fromEntries(
      validationResults.map(({ mode, valid, errors }) => [
        workflowValidationMode.decode(mode),
        {
          valid,
          errors: errors.map(({ diagnostic, ...coordinates }) => ({
            ...workflowValidationError(diagnostic),
            ...coordinates,
          })),
        },
      ]),
    ),
  };
}

export function workflowProjectFileCatalog({ entries, nextOffset }: file.ProjectFileCatalogValid) {
  return {
    entries: entries.map(({ workflow, linkId, sourcePath }) => ({
      ...workflowRecord(workflow),
      linkId,
      sourcePath,
    })),
    nextOffset,
  };
}

export function workflowFileOpen({ candidateDiagnostic, ...facts }: file.FileOpenResponseValid) {
  return { ...withValidation(facts), candidateDiagnostic: candidateDiagnostic?.issue };
}

export function workflowFileApply(value: file.FileApplyResponseValid) {
  return { apply: value.apply ? fileApply(value.apply) : null, source: value.source ?? null };
}

function fileApply({ link, candidateDiagnostics, ...facts }: file.FileApplyResultValid) {
  return {
    ...withValidation(facts),
    link: link && projectWorkflowLink(link),
    candidateDiagnostics: candidateDiagnostics.map(({ issue }) => issue),
  };
}

export function workflowFileSave({ apply, candidateDiagnostic, ...facts }: file.FileSaveResponseValid) {
  return {
    ...withValidation(facts),
    apply: apply && fileApply(apply),
    candidateDiagnostic: candidateDiagnostic?.issue,
  };
}

export function workflowFileDeleteInput(
  { impact, source }: file.FileDeletePreviewResponseValid,
  replacementDefault?: string,
) {
  return create(file.FileDeleteRequestSchema, {
    confirmedImpact: impact,
    confirmedSource: source && { kind: source.kind, fingerprint: source.fingerprint },
    replacementDefault,
  });
}
