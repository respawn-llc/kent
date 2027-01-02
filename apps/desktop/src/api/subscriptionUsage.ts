export type SubscriptionConnection = Readonly<{ id: string; supported: boolean }>;
export type SubscriptionBinding = Readonly<{ connectionID: string; supported: boolean }>;
export type OpenCodeGoQuotaPeriod = "fiveHours" | "week" | "month";
export type SubscriptionWindow = Readonly<{
  bucket: "default" | "additional";
  usedPercent: number;
  resetAt: number | null;
  limitName: string | null;
  meteredFeature: string | null;
  contributions: Readonly<{ build: number | null; chat: number | null }> | null;
}> &
  Readonly<
    { durationSeconds: number; period?: never } | { period: OpenCodeGoQuotaPeriod; durationSeconds?: never }
  >;
export type SubscriptionUsage = Readonly<{
  plan: string | null;
  source: "chatgpt" | "grok" | "opencode-go" | null;
  windows: readonly SubscriptionWindow[];
}>;
export class SubscriptionReadError extends Error {
  readonly source: SubscriptionUsage["source"];
  readonly binding: SubscriptionBinding | null;
  readonly goFailure: Readonly<{
    reason: "missingKey" | "rejectedKey" | "subscriptionUnavailable" | "temporarilyUnavailable";
    environmentVariable: string | null;
    envFile: string | null;
  }> | null;
  constructor(
    message: string,
    readonly kind: "binding" | "auth" | "quota",
    facts: Readonly<{
      source?: SubscriptionUsage["source"];
      binding?: SubscriptionBinding | null;
      goFailure?: SubscriptionReadError["goFailure"];
    }> = {},
  ) {
    super(message);
    this.source = facts.source ?? null;
    this.binding = facts.binding ?? null;
    this.goFailure = facts.goFailure ?? null;
  }
}
