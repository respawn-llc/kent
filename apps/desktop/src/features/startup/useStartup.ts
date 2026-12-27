import { useState } from "react";
import {
  QueryObserver,
  useQueryClient,
  type QueryClient,
  type QueryObserverResult,
} from "@tanstack/react-query";
import { useAtomSet } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as Effect from "effect/Effect";
import * as Option from "effect/Option";
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";

import {
  queryAtom,
  mutationPendingAtom,
  queryKeys,
  requestFailureMessage,
  desktopSettingsOptions,
  type AppServices,
  type QuerySnapshot,
  type SettingsSnapshot,
} from "@/app-facade";
import { useAppServices, useStatusController, type StatusController } from "@/app-facade";
import type { ServerReadiness } from "@/api";
import { ProtocolMismatchError, RequestTransportError } from "@/api";

export type StartupState =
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

export type StartupViewModel = Readonly<{
  state: Atom.Atom<StartupState>;
  checking: Atom.Atom<boolean>;
  connecting: Atom.Atom<boolean>;
  retry: () => void;
  connect: (address: string) => Promise<void>;
  target: () => AppServices;
}>;
export type StartupStatus = StartupState["kind"];

export type EndpointFactory = (services: AppServices, address: string) => AppServices;

export function useStartup(servicesForEndpoint: EndpointFactory) {
  const services = useAppServices();
  const client = useQueryClient();
  const { t } = useTranslation();
  const status = useStatusController();
  const [model] = useState(() => createStartupModel(services, client, { t, status }, servicesForEndpoint));
  const retry = useAtomSet(model.retry);
  return { ...model, retry };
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
    const error = readiness.error;
    if (error instanceof ProtocolMismatchError) {
      return startupError(
        "startup.updateTitle",
        protocolMismatchBody(
          t("startup.clientProtocol", { protocol: error.clientProtocolVersion }),
          t("startup.serverProtocol", { protocol: error.requiredProtocolVersion }),
          t("startup.updateSameBuild"),
        ),
        "update",
      );
    }
    if (error instanceof RequestTransportError && error.kind === "connection_open") {
      return {
        kind: "server-missing",
        detail: requestFailureMessage(error, t, t("startup.readFailureHelp")),
      };
    }
    return startupError(
      "startup.readinessCheckFailed",
      requestFailureMessage(error, t, t("startup.readFailureHelp"), { surface: "full" }),
      "retry",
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
      return startupError("startup.activationTitle", t("startup.activationHelp"), "check");
    case "unauthenticated":
      return startupError("startup.authTitle", t("startup.authHelp"), "check");
    default:
      return startupError("startup.errorTitle", t("startup.readinessFailed"), "check");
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
