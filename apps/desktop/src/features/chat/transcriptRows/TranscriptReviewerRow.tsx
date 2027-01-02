import { useTranslation } from "react-i18next";
import { Gavel, TriangleAlert } from "lucide-react";

import { EntryVisibility, type ChatTranscriptCommittedRow } from "@/api";
import { StaticMarkdown } from "@/ui/markdown";

import { reviewerFeedbackCopyText } from "./transcriptReviewerPolicy";
import { connectionsUnavailableText, providerRefusalText } from "./providerRefusalText";
import { TranscriptFlatRow } from "./TranscriptFlatRow";

export function TranscriptReviewerRow({ row }: Readonly<{ row: ChatTranscriptCommittedRow }>) {
  const { t } = useTranslation();
  const branch = row.row;
  if (branch.case !== "reviewerFeedback" && branch.case !== "reviewerError") return null;
  if (row.visibility === EntryVisibility.HIDDEN) return null;

  if (branch.case === "reviewerFeedback") {
    const { suggestions, suggestionCount } = branch.value;
    return (
      <TranscriptFlatRow
        body={
          <div className="chat-transcript-reviewer-suggestions">
            {suggestions.map((suggestion, index) => (
              <div className="chat-transcript-reviewer-suggestion" key={`${String(index + 1)}-${suggestion}`}>
                <span className="chat-transcript-reviewer-number">{index + 1}.</span>
                <StaticMarkdown value={suggestion} />
              </div>
            ))}
          </div>
        }
        copyText={reviewerFeedbackCopyText(suggestions)}
        defaultExpanded={false}
        icon={<Gavel className="size-4 text-[var(--color-secondary)]" />}
        iconTone="neutral"
        summary={t("chatTranscript.reviewerSuggestions", { count: suggestionCount })}
      />
    );
  }
  const { providerFailure, detail } = branch.value;
  const text =
    providerFailure.case === "providerRefusal"
      ? providerRefusalText(providerFailure.value, t, detail)
      : providerFailure.case === "connectionsUnavailable"
        ? connectionsUnavailableText(providerFailure.value, t)
        : detail;
  const firstLine = text.split("\n", 1)[0]?.trim() ?? "";
  return (
    <TranscriptFlatRow
      body={<p className="chat-transcript-row-body">{text}</p>}
      copyText={text}
      defaultExpanded={false}
      icon={<TriangleAlert className="size-4" />}
      iconTone="warning"
      summary={t("chatTranscript.reviewerError", { detail: firstLine })}
    />
  );
}
