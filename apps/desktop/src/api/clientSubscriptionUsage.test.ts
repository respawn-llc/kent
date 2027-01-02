import { expect, test } from "bun:test";
import { create } from "@app/server-api-contract";
import {
  AuthService,
  ConnectionProtocol,
  OpenCodeGoQuotaWindow,
  OpenCodeGoUsageFailureReason,
  SubscriptionWindowBucket,
  SubscriptionQuotaSource,
  SubscriptionFailureClassification,
  SubscriptionFactsSchema,
  type SubscriptionFacts,
  type StatusFacts,
} from "@app/server-api-contract/gen/kent/api/auth/auth_pb";
import { FakeRpcTransport, unexpectedProjectOverflow } from "@/test-support/api";
import { ApiClient } from "./client";

function client(
  method: NonNullable<StatusFacts["methodFacts"]["case"]>,
  partialFailure?: string,
  subscription?: SubscriptionFacts,
  {
    identityCase = "connectionId",
    supportsSubscriptionUsage = method === "oauth",
  }: {
    identityCase?: NonNullable<StatusFacts["connectionIdentity"]["case"]>;
    supportsSubscriptionUsage?: boolean;
  } = {},
) {
  return new ApiClient(
    new FakeRpcTransport([
      {
        descriptor: AuthService.method.getStatus,
        result: create(AuthService.method.getStatus.output, {
          outcome: {
            case: "success",
            value: {
              resolution: {
                resolution: {
                  case: "known",
                  value: {
                    connectionIdentity: { case: identityCase, value: "connection" },
                    supportsSubscriptionUsage,
                    provider: { kind: 1, identifier: "openai" },
                    methodFacts:
                      method === "apiKey"
                        ? { case: "apiKey", value: { environmentVariable: "KEY" } }
                        : method === "noAuth"
                          ? { case: "noAuth", value: {} }
                          : { case: "oauth", value: {} },
                  },
                },
                ...(partialFailure === undefined ? {} : { partialFailure: { cause: partialFailure } }),
              },
              subscription:
                subscription ??
                (partialFailure !== undefined || !supportsSubscriptionUsage
                  ? { applicable: false }
                  : {
                      applicable: true,
                      quotaSource: SubscriptionQuotaSource.CHATGPT,
                      windows: [
                        { bucket: SubscriptionWindowBucket.DEFAULT, durationSeconds: 18000, usedPercent: 25 },
                      ],
                    }),
            },
          },
        }),
      },
    ]),
    unexpectedProjectOverflow,
  );
}

test.each(["connectionId", "sessionConnectionId"] as const)(
  "reads a resolved Session's Connection from the %s identity",
  async (identityCase) => {
    const api = client("oauth", undefined, undefined, { identityCase });
    expect(await api.getSubscriptionBinding(crypto.randomUUID())).toEqual({
      connectionID: "connection",
      supported: true,
    });
  },
);

test("optional plan and reset remain absent at the descriptor boundary", async () => {
  expect(await client("oauth").getSubscriptionUsage("connection")).toMatchObject({
    plan: null,
    windows: [{ resetAt: null, limitName: null, meteredFeature: null, contributions: null }],
  });
});

test("provider-confirmed unsupported quota is omitted", async () => {
  const subscription = create(SubscriptionFactsSchema, {
    applicable: true,
    quotaSource: SubscriptionQuotaSource.GROK,
    failure: { cause: "unsupported" },
    failureClassification: SubscriptionFailureClassification.UNAVAILABLE_FOR_SIGN_IN_METHOD,
  });
  expect(await client("oauth", undefined, subscription).getSubscriptionUsage("connection")).toBeNull();
});

test("unresolvable Session bindings are omitted", async () => {
  const transport = new FakeRpcTransport([
    {
      descriptor: AuthService.method.getStatus,
      result: create(AuthService.method.getStatus.output, {
        outcome: {
          case: "success",
          value: {
            resolution: { resolution: { case: "unavailable", value: { cause: "removed connection" } } },
            subscription: { applicable: false },
          },
        },
      }),
    },
  ]);
  const api = new ApiClient(transport, unexpectedProjectOverflow);
  expect(await api.getSubscriptionBinding(crypto.randomUUID())).toBeNull();
});

test("supplied plan, reset and zero Grok contributions remain structured", async () => {
  const subscription = create(SubscriptionFactsSchema, {
    applicable: true,
    plan: "SuperGrok",
    quotaSource: SubscriptionQuotaSource.GROK,
    windows: [
      {
        bucket: SubscriptionWindowBucket.ADDITIONAL,
        durationSeconds: 7200,
        usedPercent: 30,
        resetAt: { seconds: 1900000000n, nanos: 0 },
        limitName: "premium",
        meteredFeature: "requests",
        grokContributions: { buildUsedPercent: 0, chatUsedPercent: 30 },
      },
    ],
  });
  expect(await client("oauth", undefined, subscription).getSubscriptionUsage("connection")).toEqual({
    plan: "SuperGrok",
    source: "grok",
    windows: [
      {
        bucket: "additional",
        durationSeconds: 7200,
        usedPercent: 30,
        resetAt: 1900000000000,
        limitName: "premium",
        meteredFeature: "requests",
        contributions: { build: 0, chat: 30 },
      },
    ],
  });
});

test("unsupported credential failures are omitted while signed-out subscriptions remain inspectable", async () => {
  expect(await client("apiKey", "Missing key").getSubscriptionUsage("connection")).toBeNull();
  expect(await client("noAuth").getSubscriptionUsage("connection")).toBeNull();
  expect(
    await client("apiKey", "Missing key").getSubscriptionBinding("9a033091-f67a-4e1d-9a6a-05caec0c03b0"),
  ).toEqual({ connectionID: "connection", supported: false });
  await expect(client("oauth", "Signed out").getSubscriptionUsage("connection")).rejects.toMatchObject({
    kind: "auth",
  });
  await expect(
    client("oauth", "Signed out").getSubscriptionBinding("9a033091-f67a-4e1d-9a6a-05caec0c03b0"),
  ).rejects.toMatchObject({
    kind: "auth",
    binding: { connectionID: "connection", supported: true },
  });
});

test.each([
  {
    method: AuthService.method.getStatus,
    read: async (api: ApiClient) => api.getSubscriptionBinding("9a033091-f67a-4e1d-9a6a-05caec0c03b0"),
  },
  {
    method: AuthService.method.getStatus,
    read: async (api: ApiClient) => api.getSubscriptionUsage("connection"),
  },
  {
    method: AuthService.method.getConnections,
    read: async (api: ApiClient) => api.getSubscriptionConnections(),
  },
])("preserves supplied internal-failure diagnostics for Auth reads %#", async ({ method, read }) => {
  const cause = crypto.randomUUID();
  const transport = new FakeRpcTransport([
    {
      descriptor: method,
      result: create(method.output, {
        outcome: {
          case: "error",
          value: {
            code: "internal_failure",
            detail: { case: "internalFailure", value: { cause } },
          },
        },
      }),
    },
  ]);
  await expect(read(new ApiClient(transport, unexpectedProjectOverflow))).rejects.toMatchObject({
    code: "internal_failure",
    message: cause,
  });
});

test("OpenCode Go is available in chat for an API key and keeps three quota resets", async () => {
  const windows = [
    { window: OpenCodeGoQuotaWindow.FIVE_HOURS, usedPercent: 0, reset: 1797699600n },
    { window: OpenCodeGoQuotaWindow.WEEK, usedPercent: 30, reset: 1797811200n },
    { window: OpenCodeGoQuotaWindow.MONTH, usedPercent: 100, reset: 1798964039n },
  ];
  const quota = create(SubscriptionFactsSchema, {
    applicable: true,
    quotaSource: SubscriptionQuotaSource.OPENCODE_GO,
    opencodeGoWindows: windows.map(({ window, usedPercent, reset }) => ({
      window,
      usedPercent,
      resetAt: { seconds: reset, nanos: 0 },
    })),
  });
  const api = client("apiKey", undefined, quota, {
    identityCase: "sessionConnectionId",
    supportsSubscriptionUsage: true,
  });
  expect(await api.getSubscriptionBinding(crypto.randomUUID())).toEqual({
    connectionID: "connection",
    supported: true,
  });
  const actual = await api.getSubscriptionUsage("connection");
  expect(actual?.plan).toBeNull();
  expect(actual?.windows.map(({ usedPercent, resetAt }) => ({ usedPercent, resetAt }))).toEqual(
    windows.map(({ usedPercent, reset }) => ({ usedPercent, resetAt: Number(reset) * 1000 })),
  );
});

test("OpenCode Go connection remains inspectable with distinct quota failure diagnostics", async () => {
  const messages = new Set<string>();
  for (const reason of [
    OpenCodeGoUsageFailureReason.API_KEY_MISSING,
    OpenCodeGoUsageFailureReason.API_KEY_REJECTED,
    OpenCodeGoUsageFailureReason.SUBSCRIPTION_UNAVAILABLE,
    OpenCodeGoUsageFailureReason.TEMPORARILY_UNAVAILABLE,
  ]) {
    const failure = create(SubscriptionFactsSchema, {
      applicable: true,
      quotaSource: SubscriptionQuotaSource.OPENCODE_GO,
      opencodeGoFailure: {
        reason,
        ...(reason === OpenCodeGoUsageFailureReason.API_KEY_MISSING
          ? { apiKeyEnvironment: { environmentVariable: "FIXTURE_GO_KEY", envFile: "/server/example/.env" } }
          : {}),
      },
    });
    const api = client("apiKey", undefined, failure, { supportsSubscriptionUsage: true });
    expect(await api.getSubscriptionBinding(crypto.randomUUID())).toEqual({
      connectionID: "connection",
      supported: true,
    });
    const outcome = await api.getSubscriptionUsage("connection").catch((error: unknown) => error);
    expect(outcome).toBeInstanceOf(Error);
    if (outcome instanceof Error) {
      expect(outcome.message.length).toBeGreaterThan(0);
      messages.add(outcome.message);
    }
  }
  expect(messages.size).toBe(4);
});

test("OpenCode Console has no usage in chat, and Chrome uses the server catalog eligibility", async () => {
  const api = new ApiClient(
    new FakeRpcTransport([
      {
        descriptor: AuthService.method.getConnections,
        result: create(AuthService.method.getConnections.output, {
          outcome: {
            case: "success",
            value: {
              connections: [
                { id: "balance", protocol: ConnectionProtocol.OPENCODE_CONSOLE, environmentVariable: "KEY" },
                { id: "subscription", protocol: ConnectionProtocol.OPENCODE_GO, environmentVariable: "KEY" },
                { id: "personal", protocol: ConnectionProtocol.CHATGPT },
              ],
              subscriptionUsageConnectionIds: ["subscription", "personal"],
            },
          },
        }),
      },
    ]),
    unexpectedProjectOverflow,
  );
  expect(await api.getSubscriptionConnections()).toEqual([
    { id: "balance", supported: false },
    { id: "subscription", supported: true },
    { id: "personal", supported: true },
  ]);
  const console = client("apiKey");
  expect(await console.getSubscriptionBinding(crypto.randomUUID())).toEqual({
    connectionID: "connection",
    supported: false,
  });
  expect(await console.getSubscriptionUsage("connection")).toBeNull();
});
