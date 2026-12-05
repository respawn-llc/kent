import { createContext, useCallback, useContext, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import type { TFunction } from "i18next";

import { errorMessage } from "@/api";
import type { SessionLinkSubmission } from "@/ui/markdown";
import { useAppServices } from "./useAppServices";
import { useStatusController } from "./useStatusController";

type SessionLinkAction = (submission: SessionLinkSubmission) => Promise<void>;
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
    async (submission) => {
      if (action !== null) {
        await action(submission);
        return;
      }
      if (submission.kind === "malformed") {
        showInvalidSessionLink(status, t);
        return;
      }
      try {
        await nativeBridge.window.requestMainNavigation({
          kind: "sessionLink",
          url: submission.value,
          source: "chat",
        });
      } catch (error) {
        status.push({
          id: `main-window-navigation-error-${crypto.randomUUID()}`,
          tone: "danger",
          title: t("states.error"),
          body: errorMessage(error),
        });
      }
    },
    [action, nativeBridge.window, status, t],
  );
}

export function showInvalidSessionLink(status: ReturnType<typeof useStatusController>, t: TFunction): void {
  status.push({
    id: `session-link-invalid-${crypto.randomUUID()}`,
    tone: "danger",
    title: t("states.error"),
    body: t("app.sessionLink.invalid"),
  });
}
