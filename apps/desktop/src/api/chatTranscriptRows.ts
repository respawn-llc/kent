import { equals, toJson } from "@bufbuild/protobuf";
import * as T from "@app/server-api-contract/gen/kent/api/transcript/transcript_pb";
import type { ChatCommittedRow, ChatDiagnostic } from "./chatTranscriptTypes";
import { enumValue, safeNumber } from "./chatWire";
import { ContractError } from "./errors";

export function diagnostic(value: T.Diagnostic | undefined): ChatDiagnostic | null {
  return value === undefined ? null : { Code: value.code, Detail: value.detail };
}

export function assistantPhase(value: T.AssistantPhase): "commentary" | "final_answer" {
  return enumValue(value, {
    [T.AssistantPhase.COMMENTARY]: "commentary",
    [T.AssistantPhase.FINAL]: "final_answer",
  });
}

export function committedTranscriptRow(value: T.CommittedRowValid): ChatCommittedRow {
  if (!hasCommittedBranch(value)) throw new ContractError("Committed transcript row is missing.");
  const { row } = value;
  if (row.case === "user" || row.case === "assistant") validateCommittedTime(row.value.committedAt);
  // These int64s have no safe-integer upper bound in the wire contract.
  if (row.case === "tool") validateShellExitCode(row.value.presentation);
  if (row.case === "toolCall") transcriptToolStart(row.value);
  if (row.case === "notice" && row.value.background?.exitCode !== undefined) {
    safeNumber(row.value.background.exitCode);
  }
  return value;
}

function hasCommittedBranch(value: T.CommittedRowValid): value is ChatCommittedRow {
  return value.row.case !== undefined;
}

function validateCommittedTime(time: T.UserRow["committedAt"]): void {
  if (time === undefined) return;
  const { seconds, nanos } = time;
  // Timestamp represents calendar years 0001–9999; committed time has millisecond precision.
  if (
    seconds < -62_135_596_800n ||
    seconds > 253_402_300_799n ||
    nanos < 0 ||
    nanos >= 1_000_000_000 ||
    nanos % 1_000_000 !== 0
  )
    throw new ContractError("Transcript committed time is not a valid millisecond-precision timestamp.");
}

export function sameCommittedTranscriptRow(left: ChatCommittedRow, right: ChatCommittedRow): boolean {
  return equals(T.CommittedRowSchema, committedFacts(left), committedFacts(right));
}

export function committedTranscriptConflict(
  resident: ChatCommittedRow,
  incoming: ChatCommittedRow,
): ContractError {
  const error = new ContractError("Recurrent transcript locator carries an incompatible committed payload.");
  error.cause = {
    locator: toJson(T.CommittedRowLocatorSchema, incoming.locator),
    resident: toJson(T.CommittedRowSchema, resident),
    incoming: toJson(T.CommittedRowSchema, incoming),
  };
  return error;
}

function committedFacts(value: ChatCommittedRow): ChatCommittedRow {
  const { row } = value;
  // The live stream can correlate these rows to provisional items. Stored pages omit that correlation.
  if (row.case === "assistant") {
    return {
      ...value,
      row: { case: "assistant", value: { ...row.value, streamId: undefined, sourceState: undefined } },
    };
  }
  if (row.case === "reasoningTrace") {
    return {
      ...value,
      row: { case: "reasoningTrace", value: { ...row.value, provisionalIdentity: undefined } },
    };
  }
  return value;
}

export function transcriptToolStart(value: T.ToolStartValid): T.ToolStartValid {
  if (value.outputIndex !== undefined) safeNumber(value.outputIndex);
  validateShellExitCode(value.presentation);
  return value;
}

function validateShellExitCode(value: T.ToolRowValid["presentation"]): void {
  if (value?.shellExitCode !== undefined) safeNumber(value.shellExitCode);
}

export function assistantSourceState(value: T.AssistantSourceState): "streaming" | "complete" {
  return enumValue(value, {
    [T.AssistantSourceState.STREAMING]: "streaming",
    [T.AssistantSourceState.COMPLETE]: "complete",
  });
}
