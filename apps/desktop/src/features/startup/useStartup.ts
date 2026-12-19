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
import * as Option from "effect/Option";
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";

import {
  queryAtom,
  mutationPendingAtom,
  queryKeys,
  desktopSettingsOptions,
  type AppServices,
  type QuerySnapshot,
  type SettingsSnapshot,
} from "@/app-facade";
import { useAppServices, useStatusController, type StatusController } from "@/app-facade";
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

export type EndpointFactory = (services: AppServices, address: string) => AppServices;

export function useStartup(servicesForEndpoint: EndpointFactory) {
  const services = useAppServices();
  const client = useQueryClient();
  const { t } = useTranslation();
  const status = useStatusController();
  const [model] = useState(() => createStartupModel(services, client, { t, status }, servicesForEndpoint));
  const state = useAtomValue(model.state);
  const checking = useAtomValue(model.checking);
  const connecting = useAtomValue(model.connecting);
  const retry = useAtomSet(model.retry);
  if (state.kind === "ready") return { ...state, services: model.target() };
  return state.kind === "loading" ? state : { ...state, retry, checking, connecting, connect: model.connect };
}

function createStartupModel(
  services: AppServices,
  client: QueryClient,
  { t, status }: { t: TFunction; status: StatusController },
  servicesForEndpoint: EndpointFactory,
) {
  const { protocolVersion } = services;
  let target = services;
  const observer = new QueryObserver(client, {
    queryKey: queryKeys.readiness,
    queryFn: async () => {
      const readiness = await target.api.getReadiness();
      if (readiness.ready && readiness.protocolVersion === protocolVersion) {
        await services.nativeBridge.settings.completeStartup();
        client.setQueryData<SettingsSnapshot>(desktopSettingsOptions(services).queryKey, (current) => ({
          ...(current ?? services.initialSettings),
          activeAddress: target.endpoint,
          initialStartup: false,
        }));
      }
      return readiness;
    },
  });
  const request = queryAtom(observer);
  const setupNotice = "setup-incomplete";
  const check = async () => {
    const result = await observer.refetch();
    const outcome = projectStartup(result, protocolVersion, t);
    if (outcome.kind === "onboarding") {
      status.push({ id: setupNotice, tone: "info", title: t("startup.setupPending") });
    } else if (outcome.kind === "error") {
      status.push({ id: setupNotice, tone: "danger", title: t(outcome.titleKey) });
    } else {
      status.dismiss(setupNotice);
    }
  };
  const connecting = mutationPendingAtom(client, { mutationKey: queryKeys.readiness });
  const retry = Atom.fn(() =>
    Effect.promise(async () => {
      if (!observer.getCurrentResult().isFetching && !client.isMutating({ mutationKey: queryKeys.readiness }))
        await check();
    }),
  );
  const connect = async (address: string) => {
    if (target.endpoint !== address || target.storageNamespace === null) {
      status.dismiss(setupNotice);
      target = servicesForEndpoint(services, address);
    }
    await check();
  };
  const checking = Atom.make((get) => get(request).isFetching);
  const state = Atom.make((get): StartupState => {
    const result = get(request);
    const previous = get.self<StartupState>();
    if (result.isPending && Option.isSome(previous)) return previous.value;
    return projectStartup(result, protocolVersion, t);
  });
  return { state, checking, connecting, retry, connect, target: () => target } as const;
}

function projectStartup(
  readiness: QuerySnapshot<QueryObserverResult<ServerReadiness>>,
  protocolVersion: AppServices["protocolVersion"],
  t: TFunction,
): StartupState {
  if (readiness.isPending) {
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
  if (!readiness.data.ready) {
    if (readiness.data.causes[0]?.code === "onboarding_required") {
      return { kind: "onboarding" };
    }
    return blockedStartup(readiness.data, t);
  }
  return { kind: "ready", readiness: readiness.data };
}

function blockedStartup(readiness: ServerReadiness, t: TFunction): StartupState {
  const cause = readiness.causes[0];
  if (!cause) return startupError("startup.errorTitle", t("startup.readinessFailed"), "check");
  switch (cause.code) {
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
