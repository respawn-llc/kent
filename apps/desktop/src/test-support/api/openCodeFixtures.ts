import { create } from "@app/server-api-contract";
import {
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
                  connectionIdentity: { case: "connectionId", value: connectionId },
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

export type OpenCodeRefusalFixtureVariant =
  "baseline" | "different-window" | "different-retry" | "different-reset" | "ordinary-throttle";

export function openCodeRefusalPageRoute(
  sessionId: string,
  goId: string,
  consoleId: string,
  variant: OpenCodeRefusalFixtureVariant,
): FakeRoute {
  const quota = create(T.ProviderRefusalFactsSchema, {
    connectionId: goId,
    reason: T.ProviderRefusalReason.OPENCODE_GO_QUOTA_EXHAUSTED,
    window: variant === "different-window" ? OpenCodeGoQuotaWindow.WEEK : OpenCodeGoQuotaWindow.FIVE_HOURS,
    retryAfter: { seconds: variant === "different-retry" ? 420n : 120n, nanos: 0 },
    resetAt: { seconds: variant === "different-reset" ? 1925010000n : 1893474000n, nanos: 0 },
  });
  const credit = create(T.ProviderRefusalFactsSchema, {
    connectionId: consoleId,
    reason:
      variant === "ordinary-throttle"
        ? T.ProviderRefusalReason.OPENCODE_RATE_LIMITED
        : T.ProviderRefusalReason.OPENCODE_CREDIT_LIMIT_EXCEEDED,
  });
  const exhausted = create(T.ConnectionsUnavailableSchema, {
    members: [
      { id: goId, availableAt: { seconds: 1893456300n, nanos: 0 } },
      { id: consoleId, availableAt: { seconds: 1893456360n, nanos: 0 } },
    ],
    providerRefusals: [quota, credit],
  });
  return openCodeFailurePageRoute(sessionId, [quota, credit, exhausted]);
}

export function openCodeOrdinaryThrottlingPageRoute(sessionId: string, connectionId: string): FakeRoute {
  const throttling = [OpenCodeGoQuotaWindow.WEEK, OpenCodeGoQuotaWindow.MONTH].map((window) =>
    create(T.ProviderRefusalFactsSchema, {
      connectionId,
      window,
      reason: T.ProviderRefusalReason.OPENCODE_RATE_LIMITED,
      retryAfter: { seconds: 2n, nanos: 0 },
      resetAt: { seconds: 1893474000n, nanos: 0 },
    }),
  );
  return openCodeFailurePageRoute(sessionId, throttling);
}

export function openCodeReviewerDetailPageRoute(
  sessionId: string,
  fixture: Readonly<{
    connectionId: string;
    stepId: string;
    errorId: string;
    detail: string;
    reason: "accessDenied" | "goQuotaExhausted";
  }>,
): FakeRoute {
  const row = create(T.CommittedRowSchema, {
    visibility: T.EntryVisibility.ONGOING_COLLAPSED,
    integrity: T.RowIntegrity.VALID,
    locator: { eventSequence: 1n, rowOrdinal: 1 },
    row: {
      case: "reviewerError",
      value: {
        id: fixture.errorId,
        stepId: fixture.stepId,
        detail: fixture.detail,
        providerFailure: {
          case: "providerRefusal",
          value: {
            connectionId: fixture.connectionId,
            reason:
              fixture.reason === "accessDenied"
                ? T.ProviderRefusalReason.OPENCODE_ACCESS_DENIED
                : T.ProviderRefusalReason.OPENCODE_GO_QUOTA_EXHAUSTED,
          },
        },
      },
    },
  });
  return openCodeTranscriptPageRoute(sessionId, [row]);
}

type CoolingConnectionFixture = Readonly<{ id: string; availableAtSeconds: number }>;

export function openCodeBillingFailurePageRoute(
  sessionId: string,
  goMembers: readonly (CoolingConnectionFixture & { window: "week" | "fiveHours" })[],
  consoleMember: CoolingConnectionFixture,
): FakeRoute {
  const unavailable = create(T.ConnectionsUnavailableSchema, {
    members: [...goMembers, consoleMember].map(({ id, availableAtSeconds }) => ({
      id,
      availableAt: { seconds: BigInt(availableAtSeconds), nanos: 0 },
    })),
    providerRefusals: [
      ...goMembers.map(({ id, window }) => ({
        connectionId: id,
        window: window === "week" ? OpenCodeGoQuotaWindow.WEEK : OpenCodeGoQuotaWindow.FIVE_HOURS,
        reason: T.ProviderRefusalReason.OPENCODE_GO_QUOTA_EXHAUSTED,
      })),
      {
        connectionId: consoleMember.id,
        reason: T.ProviderRefusalReason.OPENCODE_CREDIT_LIMIT_EXCEEDED,
      },
    ],
  });
  return openCodeFailurePageRoute(sessionId, [unavailable]);
}

function openCodeFailurePageRoute(
  sessionId: string,
  failures: readonly (T.ProviderRefusalFacts | T.ConnectionsUnavailable)[],
): FakeRoute {
  const rows = failures.flatMap((facts, index) => {
    const locator = { eventSequence: BigInt(index + 1), rowOrdinal: 1 };
    const providerFailure =
      facts.$typeName === "kent.api.transcript.ConnectionsUnavailable"
        ? ({ case: "connectionsUnavailable", value: facts } as const)
        : ({ case: "providerRefusal", value: facts } as const);
    const reviewer = create(T.CommittedRowSchema, {
      visibility: T.EntryVisibility.ONGOING_COLLAPSED,
      integrity: T.RowIntegrity.VALID,
      locator,
      row: {
        case: "reviewerError",
        value: {
          id: crypto.randomUUID(),
          stepId: crypto.randomUUID(),
          detail: "Reviewer generation failed",
          providerFailure,
        },
      },
    });
    const notice = create(T.CommittedRowSchema, {
      visibility: T.EntryVisibility.ONGOING,
      integrity: T.RowIntegrity.VALID,
      locator: { ...locator, rowOrdinal: 2 },
      row: {
        case: "notice",
        value: {
          severity: T.NoticeSeverity.ERROR,
          ...(providerFailure.case === "providerRefusal"
            ? {
                reason: T.NoticeReason.PROVIDER_REFUSAL,
                providerRefusal: providerFailure.value,
              }
            : {
                reason: T.NoticeReason.CONNECTIONS_UNAVAILABLE,
                connectionsUnavailable: providerFailure.value,
              }),
        },
      },
    });
    return [reviewer, notice];
  });
  return openCodeTranscriptPageRoute(sessionId, rows);
}

export function openCodeSwitchPageRoute(sessionId: string, previousId: string, currentId: string): FakeRoute {
  const causes = [
    undefined,
    T.ProviderRefusalReason.OPENCODE_GO_QUOTA_EXHAUSTED,
    T.ProviderRefusalReason.OPENCODE_CREDIT_LIMIT_EXCEEDED,
  ];
  const rows = causes.map((reason, index) =>
    create(T.CommittedRowSchema, {
      visibility: T.EntryVisibility.ONGOING,
      integrity: T.RowIntegrity.VALID,
      locator: { eventSequence: BigInt(index + 1), rowOrdinal: 1 },
      row: {
        case: "notice",
        value: {
          reason: T.NoticeReason.CONNECTION_FALLBACK,
          severity: T.NoticeSeverity.WARNING,
          connectionFallback: {
            previousId,
            currentId,
            ...(reason === undefined ? {} : { providerRefusal: { connectionId: previousId, reason } }),
          },
        },
      },
    }),
  );
  return openCodeTranscriptPageRoute(sessionId, rows);
}

function openCodeTranscriptPageRoute(sessionId: string, rows: T.CommittedRow[]): FakeRoute {
  const descriptor = T.ReadService.method.getPage;
  return {
    descriptor,
    result: create(descriptor.output, {
      outcome: { case: "success", value: { transcript: { sessionId, entries: rows } } },
    }),
  };
}
