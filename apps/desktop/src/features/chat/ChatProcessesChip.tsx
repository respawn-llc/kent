import { useTranslation } from "react-i18next";
import type { ChatSessionTarget } from "@/api";
import { useOwnedSidebarRoots } from "@/app-facade";
import { InteractiveChip, useDelayedAppearance } from "@/ui";
import { ComposerIcon } from "./ComposerIcon";

export function ChatProcessesChip(props: Readonly<{ target: ChatSessionTarget; count: number }>) {
  return props.count > 0 ? <ActiveProcessesChip {...props} /> : null;
}

function ActiveProcessesChip({ target, count }: Readonly<{ target: ChatSessionTarget; count: number }>) {
  const { t } = useTranslation();
  const roots = useOwnedSidebarRoots();
  const visible = useDelayedAppearance(3000);
  if (!visible) return null;
  return (
    <InteractiveChip
      variant="ghost"
      size="default"
      className="chat-composer-chip shrink-0 whitespace-nowrap"
      title={t("processes.activeCount", { count })}
      onClick={(event) => {
        const origin = event.currentTarget;
        void roots
          .toggle({ kind: "processes", scope: { kind: "session", ...target } })
          ?.lifecycle.then((outcome) => {
            if (outcome === "closed" && origin.isConnected) origin.focus();
          });
      }}
    >
      <ComposerIcon kind="processes" />
      <span>{t("processes.activeCount", { count })}</span>
    </InteractiveChip>
  );
}
