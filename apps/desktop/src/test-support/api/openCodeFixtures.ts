import { create } from "@app/server-api-contract";
import {
  AuthMethod,
  AuthService,
  OpenCodeGoQuotaWindow,
  ProviderKind,
  SubscriptionQuotaSource,
} from "@app/server-api-contract/gen/kent/api/auth/auth_pb";
import * as T from "@app/server-api-contract/gen/kent/api/transcript/transcript_pb";
import type { FakeRoute } from "./index";

export function openCodeGoQuotaRoute(connectionId: string): FakeRoute {
  const descriptor = AuthService.method.getStatus;
  const nowSeconds = BigInt(Math.floor(Date.now() / 1000));
  const windows = [
    { window: OpenCodeGoQuotaWindow.FIVE_HOURS, usedPercent: 0, reset: 10000n },
    { window: OpenCodeGoQuotaWindow.WEEK, usedPercent: 30, reset: 234567n },
    { window: OpenCodeGoQuotaWindow.MONTH, usedPercent: 100, reset: 1734912n },
  ];
  return {
    descriptor,
    resultFactory: (request) =>
      create(descriptor.output, {
        outcome: {
          case: "success",
          value: {
            resolution: {
              resolution: {
                case: "known",
                value: {
                  connectionId,
                  method: AuthMethod.API_KEY,
                  methodFacts: { case: "apiKey", value: { environmentVariable: "FIXTURE_GO_KEY" } },
                  provider: { kind: ProviderKind.CONFIGURED_PROVIDER, identifier: "opencode" },
                  supportsSubscriptionUsage: true,
                },
              },
            },
            subscription:
              "skipSubscriptionUsage" in request && request.skipSubscriptionUsage === true
                ? { applicable: false }
                : {
                    applicable: true,
                    quotaSource: SubscriptionQuotaSource.OPENCODE_GO,
                    opencodeGoWindows: windows.map(({ window, usedPercent, reset }) => ({
                      window,
                      usedPercent,
                      resetAt: { seconds: nowSeconds + reset, nanos: 0 },
                    })),
                  },
          },
        },
      }),
  };
}

export function openCodeRefusalPageRoute(sessionId: string, connectionId: string): FakeRoute {
  const refusal = {
    connectionId,
    reason: T.ProviderRefusalReason.OPENCODE_GO_QUOTA_EXHAUSTED,
    window: OpenCodeGoQuotaWindow.FIVE_HOURS,
    retryAfter: { seconds: 120n, nanos: 0 },
  };
  const common = { visibility: T.EntryVisibility.ONGOING, integrity: T.RowIntegrity.VALID };
  const rows = [
    create(T.CommittedRowSchema, {
      ...common,
      locator: { eventSequence: 1n, rowOrdinal: 1 },
      row: {
        case: "reviewerError",
        value: {
          id: crypto.randomUUID(),
          stepId: crypto.randomUUID(),
          detail: "Reviewer generation failed",
          providerFailure: { case: "providerRefusal", value: refusal },
        },
      },
    }),
    create(T.CommittedRowSchema, {
      ...common,
      locator: { eventSequence: 2n, rowOrdinal: 1 },
      row: {
        case: "notice",
        value: {
          reason: T.NoticeReason.PROVIDER_REFUSAL,
          severity: T.NoticeSeverity.ERROR,
          providerRefusal: refusal,
        },
      },
    }),
  ];
  const descriptor = T.ReadService.method.getPage;
  return {
    descriptor,
    result: create(descriptor.output, {
      outcome: { case: "success", value: { transcript: { sessionId, entries: rows } } },
    }),
  };
}
