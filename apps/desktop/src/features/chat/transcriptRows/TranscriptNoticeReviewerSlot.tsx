import type { ChatTranscriptCommittedRow } from "@/api";

import { TranscriptNoticeRow } from "./TranscriptNoticeRow";
import { TranscriptReviewerRow } from "./TranscriptReviewerRow";

export function TranscriptNoticeReviewerSlot({ row }: Readonly<{ row: ChatTranscriptCommittedRow }>) {
  if (row.row.case === "notice") return <TranscriptNoticeRow row={row} />;
  if (row.row.case === "reviewerFeedback" || row.row.case === "reviewerError") {
    return <TranscriptReviewerRow row={row} />;
  }
  return null;
}
