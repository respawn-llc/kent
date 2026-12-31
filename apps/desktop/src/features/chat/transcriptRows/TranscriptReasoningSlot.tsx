import { Brain } from "lucide-react";
import { useTranslation } from "react-i18next";

import { timestampMillis } from "@/api";
import type { TranscriptReasoningDisplayGroup } from "@/app-facade";
import { Shimmer, TranscriptDisclosure } from "@/ui";
import { StreamingMarkdown } from "@/ui/markdown";

import { TranscriptCopyAction } from "./TranscriptCopyAction";

export function TranscriptReasoningSlot({ item }: Readonly<{ item: TranscriptReasoningDisplayGroup }>) {
  const { t, i18n } = useTranslation();
  const first = item.members[0];
  const live = item.members.some((member) => member.state === "live");
  const duration = item.members.reduce<number | null>((total, member) => {
    if (member.state !== "committed" || member.value.duration === undefined) return total;
    return (total ?? 0) + timestampMillis(member.value.duration);
  }, null);
  const compactPreview = item.members.map(compactText).find((value) => value !== "") ?? compactText(first);
  const text = item.members
    .map((member) => (member.state === "committed" ? member.value.text : member.value.Text))
    .join("\n\n");
  const summary =
    duration !== null
      ? t("chatTranscript.thoughtDuration", {
          seconds: new Intl.NumberFormat(i18n.language, { maximumFractionDigits: 1 }).format(duration / 1000),
        })
      : compactPreview;
  return (
    <TranscriptDisclosure
      actions={
        !live ? (
          <TranscriptCopyAction
            copiedLabel={t("app.copied")}
            copyLabel={t("chatTranscript.copy")}
            failureLabel={t("chatTranscript.copyFailed")}
            value={text}
          />
        ) : undefined
      }
      body={
        <div className="text-[var(--color-muted)]">
          <StreamingMarkdown streaming={live} value={text} />
        </div>
      }
      collapseLabel={t("app.collapse")}
      defaultExpanded={false}
      expandLabel={t("app.expand")}
      icon={<Brain className="size-4" />}
      summary={
        <Shimmer loading={live} text={t("chatTranscript.thinking")}>
          {live ? null : summary}
        </Shimmer>
      }
    />
  );
}

function compactText(member: TranscriptReasoningDisplayGroup["members"][number]): string {
  return member.state === "committed" ? member.value.compactText : member.value.CompactText;
}
