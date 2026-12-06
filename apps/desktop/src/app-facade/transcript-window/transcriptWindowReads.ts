import type { EdgePageRequest, LatestPageRequest, TranscriptBoundary, TranscriptWindowInput } from "./types";

export type PendingPageRead = Readonly<{ request: EdgePageRequest; previous: TranscriptBoundary }>;

export function isOpeningInput(
  input: TranscriptWindowInput,
): input is Extract<TranscriptWindowInput, { kind: "opening-success" | "opening-failure" }> {
  return input.kind === "opening-success" || input.kind === "opening-failure";
}

export function defersRowsForLiveRead(
  page: PendingPageRead | null,
  latest: LatestPageRequest | null,
): boolean {
  return latest !== null || (page !== null && page.request.direction === "newer");
}
