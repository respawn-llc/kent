import { useState } from "react";
import {
  QueryObserver,
  useQueryClient,
  type QueryClient,
  type QueryObserverResult,
} from "@tanstack/react-query";
import { useAtomSet, useAtomValue } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as Effect from "effect/Effect";
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";

import {
  queryAtom,
  queryKeys,
  desktopSettingsOptions,
  type AppServices,
  type QuerySnapshot,
  type SettingsSnapshot,
} from "@/app-facade";
import { useAppServices } from "@/app-facade";
import type { ServerReadiness } from "@/api";
import { ProtocolMismatchError, TransportError, errorMessage } from "@/api";

type StartupState =
  | Readonly<{ kind: "loading" }>
  | Readonly<{ kind: "ready"; readiness: ServerReadiness }>
  | Readonly<{ kind: "server-missing"; detail: string }>
  | Readonly<{ kind: "onboarding" }>
  | Readonly<{
      kind: "error";
      titleKey: string;
      body: string;
      details: string | null;
      action: "update" | "retry" | "check";
    }>;

export type StartupViewModel = ReturnType<typeof useStartup>;

export function useStartup() {
  const services = useAppServices();
  const client = useQueryClient();
  const { t } = useTranslation();
  const [model] = useState(() => createStartupModel(services, client, t));
  const state = useAtomValue(model.state);
  const retry = useAtomSet(model.retry);
  return state.kind === "loading" || state.kind === "ready" ? state : { ...state, retry };
}

function createStartupModel(services: AppServices, client: QueryClient, t: TFunction) {
  const { api, protocolVersion } = services;
  const observer = new QueryObserver(client, {
    queryKey: queryKeys.readiness,
    queryFn: async () => {
      const readiness = await api.getReadiness();
      if (readiness.ready && readiness.protocolVersion === protocolVersion) {
        await services.nativeBridge.settings.completeStartup();
        client.setQueryData<SettingsSnapshot>(desktopSettingsOptions(services).queryKey, (current) => ({
          ...(current ?? services.initialSettings),
          initialStartup: false,
        }));
      }
      return readiness;
    },
  });
  const request = queryAtom(observer);
  const retry = Atom.fn(() => Effect.promise(async () => observer.refetch()), { concurrent: true });
  const state = Atom.make((get) => projectStartup(get(request), protocolVersion, t));
  return { state, retry } as const;
}

function projectStartup(
  readiness: QuerySnapshot<QueryObserverResult<ServerReadiness>>,
  protocolVersion: AppServices["protocolVersion"],
  t: TFunction,
): StartupState {
  if (readiness.isPending || (readiness.isFetching && !readiness.data?.ready)) {
    return { kind: "loading" };
  }
  if (readiness.isError) {
    if (readiness.error instanceof ProtocolMismatchError) {
      return startupError(
        "startup.updateTitle",
        t("startup.updateSameBuild"),
        "update",
        errorMessage(readiness.error),
      );
    }
    if (readiness.error instanceof TransportError) {
      // The loopback Kent server is unreachable — the desktop is a thin client and the
      // server is a separate install, so guide first-run setup instead of erroring.
      return {
        kind: "server-missing",
        detail: errorMessage(readiness.error),
      };
    }
    // The server is reachable but the readiness handshake failed (bad config, a
    // persistence-root mismatch, or an RPC/contract error). Surface it as a startup
    // error with retry rather than the first-run setup guide, which would be misleading
    // when the fix is to start or connect to the correct server.
    return startupError(
      "startup.errorTitle",
      t("startup.readFailureHelp"),
      "retry",
      errorMessage(readiness.error),
    );
  }
  if (readiness.data.protocolVersion !== protocolVersion) {
    return startupError(
      "startup.updateTitle",
      protocolMismatchBody(
        t("startup.clientProtocol", { protocol: protocolVersion }),
        t("startup.serverProtocol", { protocol: readiness.data.protocolVersion }),
        t("startup.updateSameBuild"),
      ),
      "update",
    );
  }
  if (!readiness.data.ready) return blockedStartup(readiness.data, t);
  return { kind: "ready", readiness: readiness.data };
}

function blockedStartup(readiness: ServerReadiness, t: TFunction): StartupState {
  const cause = readiness.causes[0];
  if (!cause) return startupError("startup.errorTitle", t("startup.readinessFailed"), "check");
  switch (cause.code) {
    case "onboarding_required":
      return { kind: "onboarding" };
    case "activation_failed":
      return startupError(
        "startup.activationTitle",
        t("startup.activationHelp"),
        "check",
        cause.diagnosticID,
      );
    case "unauthenticated":
      return startupError("startup.authTitle", t("startup.authHelp"), "check");
    default:
      return startupError(
        "startup.errorTitle",
        [cause.summary, cause.nextAction].filter(Boolean).join(" ") || t("startup.readinessFailed"),
        "check",
        cause.diagnosticID,
      );
  }
}

function startupError(
  titleKey: string,
  body: string,
  action: "update" | "retry" | "check",
  details: string | null = null,
): StartupState {
  return { kind: "error", titleKey, body, action, details };
}

function protocolMismatchBody(
  clientProtocol: string,
  serverProtocol: string,
  updateInstruction: string,
): string {
  return [clientProtocol, serverProtocol, updateInstruction].join(" ");
}
