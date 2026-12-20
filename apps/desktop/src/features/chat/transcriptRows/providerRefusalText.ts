import type { TFunction } from "i18next";
import {
  type ConnectionsUnavailableValid,
  type ProviderRefusalFactsValid,
  ProviderRefusalReason,
  openCodeGoQuotaPeriod,
  timestampMillis,
} from "@/api";
import { formatDuration } from "@/app-facade";
import { appI18n } from "@/i18n";
import { openCodeMissingKey } from "@/shared/subscription-usage";

const refusalReasons = {
  [ProviderRefusalReason.OPENCODE_RATE_LIMITED]: "rateLimited",
  [ProviderRefusalReason.OPENCODE_GO_QUOTA_EXHAUSTED]: "goQuotaExhausted",
  [ProviderRefusalReason.OPENCODE_BILLING_REQUIRED]: "billingRequired",
  [ProviderRefusalReason.OPENCODE_CREDIT_LIMIT_EXCEEDED]: "creditLimitExceeded",
  [ProviderRefusalReason.OPENCODE_API_KEY_MISSING]: "missingKey",
  [ProviderRefusalReason.OPENCODE_API_KEY_REJECTED]: "rejectedKey",
  [ProviderRefusalReason.OPENCODE_GO_SUBSCRIPTION_UNAVAILABLE]: "subscriptionUnavailable",
  [ProviderRefusalReason.OPENCODE_ACCESS_DENIED]: "accessDenied",
} as const;

function refusalDiagnosis(refusal: ProviderRefusalFactsValid, t: TFunction): string {
  if (refusal.reason === ProviderRefusalReason.UNSPECIFIED)
    throw new Error("Missing provider refusal reason.");
  const reason = refusalReasons[refusal.reason];
  if (reason === "missingKey") {
    return openCodeMissingKey(t, {
      environmentVariable: refusal.apiKeyEnvironment?.environmentVariable ?? null,
      envFile: refusal.apiKeyEnvironment?.envFile ?? null,
    });
  }
  if ((reason === "goQuotaExhausted" || reason === "rateLimited") && refusal.window !== undefined) {
    return t(`subscriptionUsage.openCode.${reason}Window`, {
      window: t(`subscriptionUsage.${openCodeGoQuotaPeriod(refusal.window)}`),
    });
  }
  return t(`subscriptionUsage.openCode.${reason}`);
}

export function providerRefusalText(
  refusal: ProviderRefusalFactsValid,
  t: TFunction,
  detail?: string,
): string {
  const diagnosis = refusalDiagnosis(refusal, t);
  const parts = [
    t("subscriptionUsage.openCode.connectionDiagnosis", { connection: refusal.connectionId, diagnosis }),
  ];
  if (refusal.resetAt !== undefined) {
    parts.push(
      t("subscriptionUsage.openCode.resetAt", {
        time: new Date(timestampMillis(refusal.resetAt)).toLocaleString(),
      }),
    );
  } else if (refusal.reason === ProviderRefusalReason.OPENCODE_GO_QUOTA_EXHAUSTED) {
    parts.push(t("subscriptionUsage.openCode.checkReset"));
  }
  if (refusal.retryAfter !== undefined) {
    const seconds = Number(refusal.retryAfter.seconds) + refusal.retryAfter.nanos / 1e9;
    parts.push(
      t("subscriptionUsage.openCode.retryAfter", {
        duration: formatDuration(seconds, appI18n.resolvedLanguage ?? "en"),
      }),
    );
  }
  const text = parts.join(" ");
  return detail ? `${text}\n${detail}` : text;
}

export function connectionsUnavailableText(unavailable: ConnectionsUnavailableValid, t: TFunction): string {
  const refusals = unavailable.providerRefusals;
  const lastRefusal = refusals.at(-1);
  return [
    t("chatTranscript.notice.connectionsUnavailable"),
    ...(lastRefusal === undefined ? [] : [providerRefusalText(lastRefusal, t)]),
    ...unavailable.members.map((member) =>
      member.availableAt === undefined
        ? t("chatTranscript.notice.connectionAlreadyAttempted", { id: member.id })
        : t("chatTranscript.notice.connectionAvailableAfter", {
            id: member.id,
            time: new Date(timestampMillis(member.availableAt)).toLocaleString(),
          }),
    ),
    ...refusals.slice(0, -1).map((refusal) => providerRefusalText(refusal, t)),
    ...unavailable.diagnostics,
  ].join("\n");
}
