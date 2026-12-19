import type { TFunction } from "i18next";
import type { ChatConnectionsUnavailable, ChatProviderRefusal } from "@/api";
import { formatDuration } from "@/app-facade";
import { appI18n } from "@/i18n";
import { openCodeMissingKey } from "@/shared/subscription-usage";

export function providerRefusalText(refusal: ChatProviderRefusal, t: TFunction): string {
  let diagnosis: string;
  if (refusal.reason === "missingKey") {
    diagnosis = openCodeMissingKey(t, refusal);
  } else if (refusal.reason === "goQuotaExhausted" && refusal.period !== null) {
    diagnosis = t("subscriptionUsage.openCode.goQuotaExhaustedWindow", {
      window: t(`subscriptionUsage.${refusal.period}`),
    });
  } else {
    diagnosis = t(`subscriptionUsage.openCode.${refusal.reason}`);
  }
  const parts = [
    t("subscriptionUsage.openCode.connectionDiagnosis", { connection: refusal.connectionID, diagnosis }),
  ];
  if (refusal.resetAt !== null) {
    parts.push(t("subscriptionUsage.openCode.resetAt", { time: new Date(refusal.resetAt).toLocaleString() }));
  } else if (refusal.reason === "goQuotaExhausted") {
    parts.push(t("subscriptionUsage.openCode.checkReset"));
  }
  if (refusal.retryAfterSeconds !== null) {
    parts.push(
      t("subscriptionUsage.openCode.retryAfter", {
        duration: formatDuration(refusal.retryAfterSeconds, appI18n.resolvedLanguage ?? "en"),
      }),
    );
  }
  return parts.join(" ");
}

export function connectionsUnavailableText(unavailable: ChatConnectionsUnavailable, t: TFunction): string {
  return [
    t("chatTranscript.notice.connectionsUnavailable"),
    ...unavailable.members.map((member) =>
      member.available_at === null
        ? t("chatTranscript.notice.connectionAlreadyAttempted", { id: member.id })
        : t("chatTranscript.notice.connectionAvailableAfter", {
            id: member.id,
            time: new Date(member.available_at).toLocaleString(),
          }),
    ),
    ...(unavailable.providerRefusals ?? []).map((refusal) => providerRefusalText(refusal, t)),
    ...unavailable.diagnostics,
  ].join("\n");
}
