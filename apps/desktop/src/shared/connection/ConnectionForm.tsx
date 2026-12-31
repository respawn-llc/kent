import { useEffect, useMemo } from "react";
import { useAtomValue, useAtomSet } from "@effect/atom-react";
import { useQueryClient } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { Save } from "lucide-react";
import {
  useAppServices,
  useDesktopSettings,
  useQueryAction,
  useStatusController,
  SettingsCommandError,
} from "@/app-facade";
import { Button, ControlTooltip, DisabledInteractionGuard, TextInput } from "@/ui";
import { createConnectionViewModel } from "./ConnectionViewModel";

export function ConnectionForm({
  startup,
  onBack,
}: Readonly<
  | { startup: (address: string) => Promise<void>; onBack: () => void }
  | { startup?: never; onBack?: never }
>) {
  const services = useAppServices();
  const client = useQueryClient();
  const status = useStatusController();
  const { t } = useTranslation();
  const snapshot = useDesktopSettings();
  const connect =
    startup && snapshot.initialStartup && services.nativeBridge.app.isMainWindow() ? startup : undefined;
  const model = useMemo(
    () => createConnectionViewModel({ services, client, connect, status, t }),
    [services, client, connect, status, t],
  );
  const draft = useAtomValue(model.draft);
  const setDraft = useAtomSet(model.draft);
  const action = useQueryAction(model.action);
  const addressError = action.error instanceof SettingsCommandError && action.error.failure.kind === "address";
  useEffect(() => {
    if (action.isSuccess) onBack?.();
  }, [action.isSuccess, onBack]);
  return (
    <form
      className="grid w-full min-w-0 gap-[var(--space-5)] text-left"
      onSubmit={(event) => {
        event.preventDefault();
        action.submit(draft ?? snapshot.saved.serverAddress);
      }}
    >
      <TextInput
        label={t("settings.serverAddress")}
        labelHelp={startup ? undefined : t("settings.help.connection")}
        hint={startup && !connect ? t("settings.help.connection") : undefined}
        autoFocus={Boolean(startup)}
        readOnly={action.isPending && Boolean(startup)}
        className={startup ? "font-mono text-sm" : "font-mono"}
        value={draft ?? snapshot.saved.serverAddress}
        error={addressError ? t("settings.invalidAddress") : undefined}
        onChange={(event) => {
          setDraft(event.target.value);
          if (action.isError) action.reset();
        }}
        action={
          startup ? undefined : (
            <ControlTooltip label={t("settings.saveConnection")} className="shrink-0">
              <Button
                type="submit"
                size="icon"
                variant="primary"
                aria-label={t("settings.saveConnection")}
                disabled={action.isPending}
                loading={action.isPending}
              >
                <Save size={16} strokeWidth={1.75} />
              </Button>
            </ControlTooltip>
          )
        }
      />
      {startup ? (
        <DisabledInteractionGuard
          className="flex flex-wrap justify-center gap-[var(--space-2)]"
          disabled={action.isPending}
          reason={t(connect ? "startup.connecting" : "startup.saving")}
        >
          <Button disabled={action.isPending} onClick={onBack}>
            {t("app.back")}
          </Button>
          <Button type="submit" variant="primary" disabled={action.isPending} loading={action.isPending}>
            {t(connect ? "settings.connect" : "settings.saveConnection")}
          </Button>
        </DisabledInteractionGuard>
      ) : null}
    </form>
  );
}
