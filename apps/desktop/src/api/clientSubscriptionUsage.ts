import { create, type DescMethod, type MessageValidType } from "@app/server-api-contract";
import {
  AuthService,
  OpenCodeGoUsageFailureReason,
  SubscriptionQuotaSource,
  SubscriptionWindowBucket,
  SubscriptionFailureClassification,
  type StatusSchema,
  type GetStatusResult,
  type GetConnectionsResult,
  type SubscriptionFactsValid,
} from "@app/server-api-contract/gen/kent/api/auth/auth_pb";
import { protobufRpcError, requireUnarySuccess } from "./protobufRpc";
import type { RpcTransport } from "./transport";
import { timestampMillis } from "./clientTime";
import { RpcError } from "./errors";
import { SubscriptionReadError, type SubscriptionUsage, type SubscriptionBinding } from "./subscriptionUsage";
import { openCodeGoQuotaPeriod } from "./openCodeQuota";
import { enumValue } from "./chatWire";

export async function getSubscriptionConnections(transport: RpcTransport) {
  const method = AuthService.method.getConnections;
  const result = await transport.callDescriptor(method, create(method.input));
  throwAuthReadFailure(method, result.outcome);
  const catalog = requireUnarySuccess(method, result);
  const supported = new Set(catalog.subscriptionUsageConnectionIds);
  return catalog.connections.map((connection) => ({
    id: connection.id,
    supported: supported.has(connection.id),
  }));
}

async function status(
  transport: RpcTransport,
  target: { sessionId: string; skipSubscriptionUsage: true } | { provider: { connectionId: string } },
) {
  const method = AuthService.method.getStatus;
  const result = await transport.callDescriptor(method, create(method.input, target));
  throwAuthReadFailure(method, result.outcome);
  return requireUnarySuccess(method, result);
}

function throwAuthReadFailure(
  method: DescMethod,
  outcome: (GetStatusResult | GetConnectionsResult)["outcome"],
): void {
  if (outcome.case !== "error" || outcome.value.detail.case !== "internalFailure") return;
  const error = protobufRpcError(method, outcome.value);
  throw new RpcError({
    code: error.code,
    method: error.method,
    data: error.data,
    message: outcome.value.detail.value.cause ?? error.message,
  });
}

function binding(value: MessageValidType<typeof StatusSchema>): SubscriptionBinding | null {
  const { resolution, partialFailure } = value.resolution;
  if (resolution.case === "unavailable") return null;
  if (resolution.case !== "known" || resolution.value.connectionIdentity.case === undefined) {
    throw new SubscriptionReadError("Session connection is unavailable.", "binding");
  }
  const result = {
    connectionID: resolution.value.connectionIdentity.value,
    supported: resolution.value.supportsSubscriptionUsage,
  };
  // Unsupported credentials can also carry partial failures; omit them first.
  if (!result.supported) return result;
  if (partialFailure !== undefined && resolution.value.methodFacts.case === "oauth")
    throw new SubscriptionReadError(partialFailure.cause, "auth", { binding: result });
  return result;
}

export async function getSubscriptionBinding(transport: RpcTransport, sessionID: string) {
  return binding(await status(transport, { sessionId: sessionID, skipSubscriptionUsage: true }));
}

export async function getSubscriptionUsage(
  transport: RpcTransport,
  connectionID: string,
): Promise<SubscriptionUsage | null> {
  const value = await status(transport, { provider: { connectionId: connectionID } });
  const subscription = value.subscription;
  if (
    subscription.failureClassification === SubscriptionFailureClassification.UNAVAILABLE_FOR_SIGN_IN_METHOD ||
    binding(value)?.supported !== true
  )
    return null;
  if (subscription.quotaSource === SubscriptionQuotaSource.OPENCODE_GO) return openCodeGoUsage(subscription);
  const source =
    subscription.quotaSource === SubscriptionQuotaSource.CHATGPT
      ? "chatgpt"
      : subscription.quotaSource === SubscriptionQuotaSource.GROK
        ? "grok"
        : null;
  if (subscription.failure !== undefined)
    throw new SubscriptionReadError(subscription.failure.cause, "quota", {
      source,
    });
  if (!subscription.applicable) return null;
  return {
    plan: subscription.plan ?? null,
    source,
    windows: subscription.windows.map((window) => ({
      bucket: window.bucket === SubscriptionWindowBucket.ADDITIONAL ? "additional" : "default",
      durationSeconds: window.durationSeconds,
      usedPercent: window.usedPercent,
      resetAt: window.resetAt === undefined ? null : timestampMillis(window.resetAt),
      limitName: window.limitName ?? null,
      meteredFeature: window.meteredFeature ?? null,
      contributions:
        window.grokContributions === undefined
          ? null
          : {
              build: window.grokContributions.buildUsedPercent ?? null,
              chat: window.grokContributions.chatUsedPercent ?? null,
            },
    })),
  };
}

function openCodeGoUsage(subscription: SubscriptionFactsValid): SubscriptionUsage {
  const failure = subscription.opencodeGoFailure;
  if (failure !== undefined) {
    const reason = enumValue(failure.reason, {
      [OpenCodeGoUsageFailureReason.API_KEY_MISSING]: "missingKey",
      [OpenCodeGoUsageFailureReason.API_KEY_REJECTED]: "rejectedKey",
      [OpenCodeGoUsageFailureReason.SUBSCRIPTION_UNAVAILABLE]: "subscriptionUnavailable",
      [OpenCodeGoUsageFailureReason.TEMPORARILY_UNAVAILABLE]: "temporarilyUnavailable",
    } as const);
    throw new SubscriptionReadError(`OpenCode Go usage: ${reason}`, "quota", {
      source: "opencode-go",
      goFailure: {
        reason,
        environmentVariable: failure.apiKeyEnvironment?.environmentVariable ?? null,
        envFile: failure.apiKeyEnvironment?.envFile ?? null,
      },
    });
  }
  return {
    source: "opencode-go",
    plan: null,
    windows: subscription.opencodeGoWindows.map((window) => ({
      bucket: "default",
      period: openCodeGoQuotaPeriod(window.window),
      usedPercent: window.usedPercent,
      resetAt: timestampMillis(window.resetAt),
      limitName: null,
      meteredFeature: null,
      contributions: null,
    })),
  };
}
