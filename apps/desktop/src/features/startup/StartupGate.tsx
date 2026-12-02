import type { ReactElement, ReactNode } from "react";
import { useEffect } from "react";
import { useTranslation } from "react-i18next";
import { useLocation, useNavigate } from "@tanstack/react-router";

import { ErrorState, LoadingState } from "@/ui";
import { ServerSetupGuide } from "./ServerSetupGuide";
import { useStartup, type StartupStatus } from "./useStartup";
import { ConnectionForm } from "@/shared/connection";

export type StartupGateProps = Readonly<{
  children: ReactNode;
  persistentChildren?: (startupStatus: StartupStatus) => ReactNode;
}>;

export function StartupGate({ children, persistentChildren }: StartupGateProps): ReactElement {
  const startup = useStartup();
  const location = useLocation();
  const navigate = useNavigate();
  const { t } = useTranslation();
  const startupTitleKey = startup.kind === "error" ? startup.titleKey : "";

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
  if (startup.kind === "loading") {
    content = <LoadingState chromePadding reveal={false} />;
  } else if (startup.kind === "server-missing") {
    content = (
      <StartupConnection>
        <ServerSetupGuide detail={startup.detail} onCheckAgain={startup.retry} />
      </StartupConnection>
    );
  } else if (startup.kind === "error") {
    content = (
      <StartupConnection>
        <ErrorState
          body={startup.body}
          details={startup.details}
          chromePadding
          onRetry={startup.retry}
          reveal={false}
          retryLabel={t("app.retry")}
          title={t(startup.titleKey)}
        />
      </StartupConnection>
    );
  } else {
    content = children;
  }

  return (
    <>
      {content}
      {persistentChildren?.(startup.kind)}
    </>
  );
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
