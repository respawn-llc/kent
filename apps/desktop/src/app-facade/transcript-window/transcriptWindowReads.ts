import type {
  ResidentSegments,
  TranscriptBoundary,
  TranscriptPageRequest,
  TranscriptWindowInput,
} from "./types";

export type PendingRead =
  | Readonly<{ kind: "page"; request: TranscriptPageRequest; previous: TranscriptBoundary }>
  | Readonly<{ kind: "jump-to-latest"; permit: symbol }>;

export function isOpeningInput(
  input: TranscriptWindowInput,
): input is Extract<TranscriptWindowInput, { kind: "opening-success" | "opening-failure" }> {
  return input.kind === "opening-success" || input.kind === "opening-failure";
}

export function defersRowsForLiveRead(pending: PendingRead | null): boolean {
  return (
    pending?.kind === "jump-to-latest" || (pending?.kind === "page" && pending.request.direction === "newer")
  );
}

export function retainLiveReadAfterInstall(
  pending: PendingRead | null,
  operation: "replace" | "insert",
  segments: ResidentSegments,
): PendingRead | null {
  if (pending?.kind !== "jump-to-latest" || operation !== "insert") return null;
  return segments.at(-1)?.hasMoreBelow === true ? pending : null;
}
