import type { ReactNode } from "react";
import { useEffect } from "react";
import { useAtomValue } from "@effect/atom-react";
import { useTranslation } from "react-i18next";
import { useLocation, useNavigate } from "@tanstack/react-router";

import { ErrorState, LoadingState } from "@/ui";
import { ServerSetupGuide } from "./ServerSetupGuide";
import type { StartupViewModel } from "./useStartup";
import { ConnectionForm } from "@/shared/connection";

export type StartupGateProps = Readonly<{
  children: ReactNode;
  startup: StartupViewModel;
}>;

export function StartupGate({ children, startup }: StartupGateProps): ReactNode {
  const state = useAtomValue(startup.state);
  const location = useLocation();
  const navigate = useNavigate();
  const { t } = useTranslation();
  const startupTitleKey = state.kind === "error" ? state.titleKey : "";

  useEffect(() => {
    if (startupTitleKey !== "startup.updateTitle") {
      return;
    }
    if (location.pathname === "/") {
      return;
    }
    void navigate({ to: "/", search: {}, replace: true });
  }, [location.pathname, navigate, startupTitleKey]);

  let content: ReactNode;
  if (state.kind === "loading") {
    content = <LoadingState chromePadding reveal={false} />;
  } else if (state.kind === "server-missing") {
    content = (
      <StartupConnection>
        <ServerSetupGuide detail={state.detail} onCheckAgain={startup.retry} />
      </StartupConnection>
    );
  } else if (state.kind === "error") {
    content = (
      <StartupConnection>
        <ErrorState
          body={state.body}
          details={state.details}
          chromePadding
          onRetry={startup.retry}
          reveal={false}
          retryLabel={t("app.retry")}
          title={t(state.titleKey)}
        />
      </StartupConnection>
    );
  } else {
    content = children;
  }

  return content;
}

function StartupConnection({ children }: Readonly<{ children: ReactNode }>) {
  return (
    <div className="flex h-full min-h-0 flex-col overflow-auto">
      {children}
      <div className="mx-auto w-full max-w-xl p-[var(--space-5)]">
        <ConnectionForm startup />
      </div>
    </div>
  );
}
