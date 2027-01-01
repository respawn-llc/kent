import { MutationObserver, type QueryClient } from "@tanstack/react-query";
import * as Atom from "effect/reactivity/Atom";
import type { TFunction } from "i18next";
import {
  acceptSavedDesktopSettings,
  queryAction,
  queryKeys,
  requestSettingsRestart,
  requestFailureMessage,
  SettingsCommandError,
  type AppServices,
  type StatusController,
} from "@/app-facade";

export function createConnectionViewModel({
  services,
  client,
  connect,
  status,
  t,
}: Readonly<{
  services: AppServices;
  client: QueryClient;
  connect: ((address: string) => Promise<void>) | undefined;
  status: StatusController;
  t: TFunction;
}>) {
  const draft = Atom.make<string | null>(null);
  const action = queryAction(
    new MutationObserver(client, {
      ...(connect ? { mutationKey: queryKeys.readiness } : {}),
      mutationFn: async (address: string) =>
        services.nativeBridge.settings.connect(address, connect ? "mainStartup" : "restart"),
      retry: false,
      networkMode: "always",
      onSuccess: async (saved) => {
        const snapshot = acceptSavedDesktopSettings(client, saved);
        if (connect) await connect(saved.serverAddress);
        else if (snapshot !== undefined) requestSettingsRestart(snapshot, services, status, t);
      },
      onError: (error) => {
        if (error instanceof SettingsCommandError && error.failure.kind === "address") return;
        status.push({
          id: "connection-failed",
          tone: "danger",
          title: t("startup.addressSaveFailed"),
          body: requestFailureMessage(error, t, t("settings.checkStorage")),
        });
      },
    }),
  );
  return { draft, action };
}
