import { createContext, useCallback, useContext, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import type { TFunction } from "i18next";

import { errorMessage } from "@/api";
import { useAppServices } from "./useAppServices";
import { useStatusController } from "./useStatusController";

type SessionLinkAction = (url: string) => Promise<void>;
const SessionLinkActionContext = createContext<SessionLinkAction | null>(null);

export function SessionLinkActionProvider({
  action,
  children,
}: Readonly<{ action: SessionLinkAction; children: ReactNode }>) {
  return <SessionLinkActionContext.Provider value={action}>{children}</SessionLinkActionContext.Provider>;
}

export function useSessionLinkAction(): SessionLinkAction {
  const action = useContext(SessionLinkActionContext);
  const { nativeBridge } = useAppServices();
  const status = useStatusController();
  const { t } = useTranslation();
  return useCallback(
    async (url) => {
      if (action !== null) {
        await action(url);
        return;
      }
      try {
        await nativeBridge.window.requestMainNavigation({
          kind: "sessionLink",
          url,
        });
      } catch (error) {
        showNavigationError(status, t, errorMessage(error));
      }
    },
    [action, nativeBridge.window, status, t],
  );
}

export function showNavigationError(
  status: ReturnType<typeof useStatusController>,
  t: TFunction,
  body: string,
  id = `main-window-navigation-error-${crypto.randomUUID()}`,
) {
  status.push({
    id,
    tone: "danger",
    title: t("states.error"),
    body,
  });
}
