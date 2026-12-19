import type { TFunction } from "i18next";
import type { ChatConnectionsUnavailable, ChatProviderRefusal } from "@/api";
import { formatDuration } from "@/app-facade";
import { appI18n } from "@/i18n";
import { openCodeMissingKey } from "@/shared/subscription-usage";

export function providerRefusalText(refusal: ChatProviderRefusal, t: TFunction, detail?: string): string {
  let diagnosis: string;
  if (refusal.reason === "missingKey") {
    diagnosis = openCodeMissingKey(t, refusal);
  } else if (
    (refusal.reason === "goQuotaExhausted" || refusal.reason === "rateLimited") &&
    refusal.period !== null
  ) {
    diagnosis = t(`subscriptionUsage.openCode.${refusal.reason}Window`, {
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
  const text = parts.join(" ");
  return detail ? `${text}\n${detail}` : text;
}

export function connectionsUnavailableText(unavailable: ChatConnectionsUnavailable, t: TFunction): string {
  const refusals = unavailable.providerRefusals ?? [];
  const lastRefusal = refusals.at(-1);
  return [
    t("chatTranscript.notice.connectionsUnavailable"),
    ...(lastRefusal === undefined ? [] : [providerRefusalText(lastRefusal, t)]),
    ...unavailable.members.map((member) =>
      member.available_at === null
        ? t("chatTranscript.notice.connectionAlreadyAttempted", { id: member.id })
        : t("chatTranscript.notice.connectionAvailableAfter", {
            id: member.id,
            time: new Date(member.available_at).toLocaleString(),
          }),
    ),
    ...refusals.slice(0, -1).map((refusal) => providerRefusalText(refusal, t)),
    ...unavailable.diagnostics,
  ].join("\n");
}
