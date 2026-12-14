import { useMemo } from "react";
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
import { Button, ControlTooltip, TextInput } from "@/ui";
import { createConnectionViewModel } from "./ConnectionViewModel";

export function ConnectionForm({
  startup,
  checking = false,
}: Readonly<{ startup?: (address: string) => Promise<void>; checking?: boolean }>) {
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
  return (
    <form
      className="grid min-w-0 gap-[var(--space-3)]"
      onSubmit={(event) => {
        event.preventDefault();
        if (!checking) action.submit(draft ?? snapshot.saved.serverAddress);
      }}
    >
      <TextInput
        label={t("settings.serverAddress")}
        labelHelp={t(connect ? "settings.help.connect" : "settings.help.connection")}
        className="font-mono"
        value={draft ?? snapshot.saved.serverAddress}
        error={
          action.error instanceof SettingsCommandError && action.error.failure.kind === "address"
            ? t("settings.invalidAddress")
            : undefined
        }
        onChange={(event) => {
          setDraft(event.target.value);
        }}
        action={
          startup ? (
            <Button
              type="submit"
              variant="secondary"
              disabled={checking || action.isPending}
              loading={action.isPending}
            >
              {t(connect ? "settings.connect" : "settings.saveConnection")}
            </Button>
          ) : (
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
    </form>
  );
}
